// Package hub owns the session directory, durable mailbox and active subscriptions.
package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	p "github.com/duytbp/agent-chat/internal/protocol"
)

type Hub struct {
	db    *sql.DB
	token string
	// Registration, mailbox updates and waiter installation must be ordered.
	// Waiting for a message and writing responses never hold this mutex.
	mu      sync.Mutex
	waiting map[string]*waiter
	active  map[string]time.Time
	streams map[*connection]bool
	linger  time.Duration
}

type waiter struct {
	session string
	stream  *connection
	ready   chan struct{}
	wait    time.Duration
}

func Open(path, token string) (*Hub, error) {
	db, err := openDB(path)
	if err != nil {
		return nil, err
	}
	return &Hub{db: db, token: token, waiting: make(map[string]*waiter), active: make(map[string]time.Time), streams: make(map[*connection]bool), linger: time.Second}, nil
}

func (h *Hub) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.streams {
		c.stop()
	}
	for id := range h.waiting {
		h.wake(id)
	}
	return h.db.Close()
}

func (h *Hub) wake(id string) {
	if w := h.waiting[id]; w != nil {
		select {
		case <-w.ready:
		default:
			close(w.ready)
		}
	}
}

func (h *Hub) end(s session, reason string) (int64, error) {
	n, notify, err := closeMailbox(h.db, s, reason)
	if err != nil {
		return 0, err
	}
	delete(h.active, s.Session)
	h.wake(s.Session)
	delete(h.waiting, s.Session)
	for _, id := range notify {
		h.wake(id)
	}
	return n, nil
}

func (h *Hub) expire() error {
	now := time.Now()
	list, err := sessions(h.db, "ended_at IS NULL AND last_seen<=?", now.Add(-15*time.Minute).UnixMilli())
	if err != nil {
		return err
	}
	for _, s := range list {
		if h.waiting[s.Session] != nil {
			continue
		}
		reason := "that session became stale"
		if now.Sub(time.UnixMilli(s.last)) >= 7*24*time.Hour {
			reason = "that session has not been seen for 7 days"
		} else if s.queued+s.pending > 0 {
			continue
		}
		if _, err = h.end(s, reason); err != nil {
			return err
		}
	}
	return nil
}

func (h *Hub) sweep() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.expire(); err != nil {
		return err
	}
	cutoff := time.Now().Add(-30 * 24 * time.Hour)
	if _, err := h.db.Exec("DELETE FROM messages WHERE acked_at<?", iso(cutoff)); err != nil {
		return err
	}
	_, err := h.db.Exec(`DELETE FROM sessions WHERE ended_at<? AND NOT EXISTS
 (SELECT 1 FROM messages WHERE from_session=sessions.id OR to_session=sessions.id)`, cutoff.UnixMilli())
	return err
}

func (h *Hub) Maintain(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		if err := h.sweep(); err != nil {
			log.Print("hub maintenance: ", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func failed(err error) p.Reply {
	log.Printf("hub: %v", err)
	return p.Error(500, "the hub failed; see its log")
}

func (h *Hub) get(u *url.URL) p.Reply {
	switch u.Path {
	case "/agents":
		if err := h.expire(); err != nil {
			return failed(err)
		}
		list, err := sessions(h.db, "ended_at IS NULL")
		if err != nil {
			return failed(err)
		}
		out := p.Agents{Agents: []p.Agent{}}
		for _, s := range list {
			a := p.Agent{Identity: s.Identity, LastSeen: iso(time.UnixMilli(s.last)), Listening: h.waiting[s.Session] != nil, Queued: s.queued, PendingAck: s.pending}
			if t, ok := h.active[s.Session]; ok {
				a.LastActive = iso(t)
			}
			out.Agents = append(out.Agents, a)
		}
		return p.Response(200, out)
	case "/receipt":
		id, err := strconv.ParseInt(u.Query().Get("id"), 10, 64)
		if err != nil || id < 1 {
			return p.Error(400, "invalid message ID")
		}
		r, err := receipt(h.db, id)
		if errors.Is(err, sql.ErrNoRows) {
			return p.Error(404, "message not found or no longer retained")
		}
		if err != nil {
			return failed(err)
		}
		return p.Response(200, r)
	case "/diagnostics":
		d, err := diagnostics(h.db)
		if err != nil {
			return failed(err)
		}
		for c := range h.streams {
			s := p.Stream{Machine: c.machine}
			for _, w := range h.waiting {
				if w.stream == c {
					s.Subscriptions++
				}
			}
			d.Connections = append(d.Connections, s)
		}
		return p.Response(200, d)
	}
	return p.Error(404, "not found")
}

func validIDs(ids []int64) bool {
	if len(ids) > 1024 {
		return false
	}
	for _, n := range ids {
		if n < 1 {
			return false
		}
	}
	return true
}

func (h *Hub) post(path string, body []byte, c *connection) p.Reply {
	var req p.Request
	if json.Unmarshal(body, &req) != nil || !p.SessionID.MatchString(req.Session) || !validIDs(req.Ack) {
		return p.Error(400, "invalid session or acknowledgements")
	}
	if path == "/bye" {
		if err := ack(h.db, req.Session, req.Ack); err != nil {
			return failed(err)
		}
		list, err := sessions(h.db, "id=? AND ended_at IS NULL", req.Session)
		if err != nil {
			return failed(err)
		}
		var n int64
		if len(list) > 0 {
			n, err = h.end(list[0], "that session ended")
			if err != nil {
				return failed(err)
			}
		}
		return p.Response(200, map[string]any{"ok": true, "bounced": n})
	}
	if !req.Valid() || c != nil && c.machine != req.Machine {
		return p.Error(400, "session, name and machine are required")
	}
	switch path {
	case "/register":
		if err := ack(h.db, req.Session, req.Ack); err != nil {
			return failed(err)
		}
		if !req.AckOnly {
			if _, err := seen(h.db, req.Identity, true); err != nil {
				return failed(err)
			}
			if req.ActiveAt > 0 && req.ActiveAt <= time.Now().UnixMilli() {
				h.active[req.Session] = time.UnixMilli(req.ActiveAt)
			} else {
				delete(h.active, req.Session)
			}
		}
		return p.Response(200, map[string]bool{"ok": true})
	case "/send":
		if req.To == "" || strings.TrimSpace(req.Body) == "" || utf8.RuneCountInString(req.Body) > p.MaxBody || req.Re != nil && *req.Re < 1 {
			return p.Error(400, "invalid recipient, message or reply ID")
		}
		if _, err := seen(h.db, req.Identity, false); err != nil {
			return failed(err)
		}
		if err := h.expire(); err != nil {
			return failed(err)
		}
		to, reason, err := resolve(h.db, req.To)
		if err != nil {
			return failed(err)
		}
		if reason != "" {
			return p.Error(404, reason)
		}
		if to.Session == req.Session {
			return p.Error(400, "that is this session")
		}
		result, err := h.db.Exec("INSERT INTO messages(from_session,to_session,re,body,sent_at) VALUES (?,?,?,?,?)", req.Session, to.Session, req.Re, req.Body, iso(time.Now()))
		if err != nil {
			return failed(err)
		}
		id, err := result.LastInsertId()
		if err != nil {
			return failed(err)
		}
		h.wake(to.Session)
		return p.Response(200, p.Sent{ID: id, To: to.Identity, Listening: h.waiting[to.Session] != nil, LastSeen: iso(time.UnixMilli(to.last))})
	}
	return p.Error(404, "not found")
}

func (h *Hub) dispatch(u *url.URL, body []byte, c *connection) (p.Reply, *waiter) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if body != nil {
		return h.post(u.Path, body, c), nil
	}
	if u.Path != "/poll" {
		return h.get(u), nil
	}
	q := u.Query()
	me := p.Identity{Session: q.Get("session"), Name: q.Get("name"), Machine: q.Get("machine")}
	if !me.Valid() || c != nil && c.machine != me.Machine {
		return p.Error(400, "session, name and machine are required"), nil
	}
	wait := 50
	if q.Has("wait") {
		n, err := strconv.Atoi(q.Get("wait"))
		if err != nil || n < 0 || n > p.MaxWait {
			return p.Error(400, "invalid wait"), nil
		}
		wait = n
	}
	var ids []int64
	if q.Get("ack") != "" {
		for str := range strings.SplitSeq(q.Get("ack"), ",") {
			n, err := strconv.ParseInt(str, 10, 64)
			if err != nil || n < 1 || len(ids) >= 1024 {
				return p.Error(400, "invalid acknowledgement"), nil
			}
			ids = append(ids, n)
		}
	}
	if err := ack(h.db, me.Session, ids); err != nil {
		return failed(err), nil
	}
	ended, err := seen(h.db, me, q.Get("start") == "1")
	if err != nil {
		return failed(err), nil
	}
	if ended {
		return p.Error(410, "this session has ended"), nil
	}
	if idle, _ := strconv.Atoi(q.Get("idleMs")); idle > 0 && idle <= 86400000 {
		h.active[me.Session] = time.Now().Add(-time.Duration(idle) * time.Millisecond)
	} else if q.Has("idleMs") {
		delete(h.active, me.Session)
	}
	h.wake(me.Session)
	delete(h.waiting, me.Session)
	batch, err := pickup(h.db, me.Session)
	if err != nil {
		return failed(err), nil
	}
	if len(batch.Messages) > 0 {
		return p.Response(200, batch), nil
	}
	if wait == 0 {
		return p.Response(204, nil), nil
	}
	w := &waiter{session: me.Session, ready: make(chan struct{}), stream: c, wait: time.Duration(wait) * time.Second}
	h.waiting[w.session] = w
	return p.Reply{}, w
}

func (h *Hub) await(ctx context.Context, w *waiter) p.Reply {
	var timeout <-chan time.Time
	if w.stream == nil {
		timeout = time.After(w.wait)
	}
	select {
	case <-ctx.Done():
	case <-timeout:
	case <-w.ready:
		// Briefly batch a burst of messages for a single wake.
		select {
		case <-ctx.Done():
		case <-time.After(h.linger):
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.waiting[w.session] != w {
		if h.waiting[w.session] == nil {
			return p.Error(410, "this session has ended")
		}
		return p.Error(409, "a newer poll from this session took over")
	}
	delete(h.waiting, w.session)
	if ctx.Err() != nil {
		return p.Response(204, nil)
	}
	batch, err := pickup(h.db, w.session)
	if err != nil {
		return failed(err)
	}
	if len(batch.Messages) == 0 {
		return p.Response(204, nil)
	}
	return p.Response(200, batch)
}
