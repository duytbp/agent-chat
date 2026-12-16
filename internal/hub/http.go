package hub

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/coder/websocket"
	p "github.com/duytbp/agent-chat/internal/protocol"
)

func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/health" {
		write(w, p.Response(200, map[string]bool{"ok": true}))
		return
	}
	if h.token != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+h.token)) != 1 {
		write(w, p.Error(401, "the hub refused the token"))
		return
	}
	if r.URL.Path == "/stream" {
		h.stream(w, r)
		return
	}
	var body []byte
	switch r.Method {
	case "GET":
	case "POST":
		var err error
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			write(w, p.Error(413, "invalid request body"))
			return
		}
	default:
		write(w, p.Error(405, "unsupported method"))
		return
	}
	reply, wait := h.dispatch(r.URL, body, nil)
	if wait != nil {
		reply = h.await(r.Context(), wait)
	}
	write(w, reply)
}

func write(w http.ResponseWriter, r p.Reply) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(r.Status)
	if r.Status != 204 {
		_, _ = w.Write(r.Data)
	}
}

type connection struct {
	machine string
	stop    context.CancelFunc
}

func (h *Hub) stream(w http.ResponseWriter, r *http.Request) {
	machine := r.URL.Query().Get("machine")
	if !p.Label(machine) {
		write(w, p.Error(400, "invalid machine"))
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(1 << 20)
	ctx, stop := context.WithCancel(r.Context())
	c := &connection{machine: machine, stop: stop}
	h.mu.Lock()
	h.streams[c] = true
	h.mu.Unlock()
	var workers sync.WaitGroup
	defer func() {
		stop()
		workers.Wait()
		h.mu.Lock()
		delete(h.streams, c)
		h.mu.Unlock()
	}()
	var mu sync.Mutex
	requests := map[int64]context.CancelFunc{}
	send := func(data []byte) {
		deadline, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if ws.Write(deadline, websocket.MessageText, data) != nil {
			stop()
		}
	}
	respond := func(id int64, req context.Context, reply p.Reply) {
		mu.Lock()
		cancel := requests[id]
		delete(requests, id)
		mu.Unlock()
		defer cancel()
		if req.Err() != nil {
			return
		}
		reply.ID = id
		data, err := json.Marshal(reply)
		if err != nil {
			stop()
			return
		}
		send(data)
	}
	touched := time.Now()
	for {
		deadline, cancel := context.WithTimeout(ctx, 45*time.Second)
		_, data, err := ws.Read(deadline)
		cancel()
		if err != nil {
			return
		}
		if string(data) == "ping" {
			if time.Since(touched) > 45*time.Second {
				touched = time.Now()
				h.mu.Lock()
				for id, s := range h.waiting {
					if s.stream == c {
						_, err = h.db.Exec("UPDATE sessions SET last_seen=? WHERE id=? AND ended_at IS NULL", touched.UnixMilli(), id)
						if err != nil {
							break
						}
					}
				}
				h.mu.Unlock()
				if err != nil {
					return
				}
			}
			send([]byte("pong"))
			continue
		}
		var f p.Frame
		if json.Unmarshal(data, &f) != nil || f.ID <= 0 {
			return
		}
		mu.Lock()
		prev := requests[f.ID]
		if f.Cancel {
			if prev != nil {
				prev()
			}
			mu.Unlock()
			continue
		}
		if prev != nil || len(requests) >= 2048 {
			mu.Unlock()
			return
		}
		req, done := context.WithCancel(ctx)
		requests[f.ID] = done
		mu.Unlock()
		u, err := url.ParseRequestURI(f.Path)
		if err != nil || u.IsAbs() {
			return
		}
		// Install a subscription before reading the next frame. Only its wait is asynchronous.
		reply, sub := h.dispatch(u, f.Body, c)
		if sub == nil {
			respond(f.ID, req, reply)
			continue
		}
		workers.Go(func() { respond(f.ID, req, h.await(req, sub)) })
	}
}
