package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	p "github.com/duytbp/agent-chat/internal/protocol"
)

type link struct {
	out  chan p.Frame
	stop context.CancelFunc
}

type pending struct {
	frame    p.Frame
	result   chan p.Reply
	session  string
	activity time.Time
	lease    *time.Timer
}

// relay multiplexes independent requests over a single connection. Only
// subscription frames survive a disconnect. A send may already be committed.
type relay struct {
	mu       sync.Mutex
	current  *link
	next     int64
	opens    int
	requests map[int64]*pending
	watches  map[string]*pending
}

func newRelay() *relay {
	return &relay{requests: make(map[int64]*pending), watches: make(map[string]*pending)}
}

func (r *relay) enqueue(f p.Frame) {
	if r.current == nil {
		return
	}
	select {
	case r.current.out <- f:
	default:
		// Break a stalled connection rather than losing a cancellation silently.
		r.current.stop()
	}
}

func (r *relay) finish(id int64, reply p.Reply, cancel bool) {
	item := r.requests[id]
	if item == nil {
		return
	}
	delete(r.requests, id)
	if item.lease != nil {
		item.lease.Stop()
	}
	if r.watches[item.session] == item {
		delete(r.watches, item.session)
	}
	if cancel {
		r.enqueue(p.Frame{ID: id, Cancel: true})
	}
	item.result <- reply
}

func (r *relay) disconnected() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.current = nil
	for id, item := range r.requests {
		if item.session == "" {
			r.finish(id, p.Error(502, "lost hub response"), false)
		}
	}
}

func (r *relay) connected(l *link) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.current = l
	r.opens++
	for _, item := range r.requests {
		f := item.frame
		if !item.activity.IsZero() {
			u, _ := url.ParseRequestURI(f.Path)
			q := u.Query()
			q.Set("idleMs", strconv.FormatInt(time.Since(item.activity).Milliseconds(), 10))
			f.Path = "/poll?" + q.Encode()
		}
		r.enqueue(f)
	}
}

func (r *relay) run(ctx context.Context, c Config) {
	u, _ := url.Parse(c.Hub + "/stream")
	u.Scheme = "ws" + strings.TrimPrefix(u.Scheme, "http")
	u.RawQuery = url.Values{"machine": {c.Machine}}.Encode()
	opts := &websocket.DialOptions{HTTPHeader: make(http.Header)}
	if c.Token != "" {
		opts.HTTPHeader.Set("Authorization", "Bearer "+c.Token)
	}
	delay := 250 * time.Millisecond
	for ctx.Err() == nil {
		deadline, cancel := context.WithTimeout(ctx, 8*time.Second)
		ws, _, err := websocket.Dial(deadline, u.String(), opts)
		cancel()
		if err == nil {
			delay = 250 * time.Millisecond
			r.serveLink(ctx, ws)
		}
		if !pause(ctx, delay) {
			return
		}
		delay = min(delay*2, 5*time.Second)
	}
}

func (r *relay) serveLink(ctx context.Context, ws *websocket.Conn) {
	ctx, stop := context.WithCancel(ctx)
	defer ws.CloseNow()
	ws.SetReadLimit(16 << 20)
	l := &link{out: make(chan p.Frame, 2048), stop: stop}
	r.connected(l)
	defer r.disconnected()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer stop()
		beat := time.NewTicker(10 * time.Second)
		defer beat.Stop()
		for {
			var data []byte
			select {
			case <-ctx.Done():
				return
			case <-beat.C:
				data = []byte("ping")
			case f := <-l.out:
				b, err := json.Marshal(f)
				if err != nil {
					return
				}
				data = b
			}
			deadline, cancel := context.WithTimeout(ctx, 8*time.Second)
			err := ws.Write(deadline, websocket.MessageText, data)
			cancel()
			if err != nil {
				return
			}
		}
	}()
	defer func() { stop(); <-done }()
	for {
		deadline, cancel := context.WithTimeout(ctx, 30*time.Second)
		_, data, err := ws.Read(deadline)
		cancel()
		if err != nil {
			return
		}
		if string(data) == "pong" {
			continue
		}
		var reply p.Reply
		if json.Unmarshal(data, &reply) != nil || reply.Status < 200 || reply.Status > 599 {
			return
		}
		r.mu.Lock()
		r.finish(reply.ID, reply, false)
		r.mu.Unlock()
	}
}

// A hook renews its local wait to check that its owner is still alive.
// Keep the upstream subscription intact between two consecutive waits.
func (r *relay) begin(u *url.URL, body []byte) (*pending, time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	q := u.Query()
	session := ""
	timeout := 15 * time.Second
	var activity time.Time
	if wait, err := strconv.Atoi(q.Get("wait")); u.Path == "/poll" && err == nil && wait > 0 && wait <= p.MaxWait && p.SessionID.MatchString(q.Get("session")) {
		session = q.Get("session")
		timeout = time.Duration(wait) * time.Second
		if idle, err := strconv.Atoi(q.Get("idleMs")); err == nil && idle >= 0 && idle <= 86400000 {
			activity = time.Now().Add(-time.Duration(idle) * time.Millisecond)
		}
		if prev := r.watches[session]; prev != nil && prev.lease != nil {
			old, _ := url.ParseRequestURI(prev.frame.Path)
			if old.Query().Get("name") == q.Get("name") && (q.Get("ack") == "" || q.Get("ack") == old.Query().Get("ack")) {
				prev.lease.Stop()
				prev.lease = nil
				prev.activity = activity
				return prev, timeout
			}
		}
	}
	if r.current == nil {
		return nil, 0
	}
	r.next++
	item := &pending{
		frame:   p.Frame{ID: r.next, Path: u.RequestURI(), Body: body},
		session: session, activity: activity, result: make(chan p.Reply, 1),
	}
	r.requests[r.next] = item
	if session != "" {
		r.watches[session] = item
	}
	r.enqueue(item.frame)
	return item, timeout
}

func (r *relay) wait(ctx context.Context, item *pending, d time.Duration) p.Reply {
	id := item.frame.ID
	select {
	case reply := <-item.result:
		return reply
	case <-ctx.Done():
		r.mu.Lock()
		r.finish(id, p.Error(499, "cancelled"), true)
		r.mu.Unlock()
		return <-item.result
	case <-time.After(d):
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.requests[id] == nil {
		return <-item.result
	}
	if item.session == "" {
		r.finish(id, p.Error(504, "hub response timed out"), true)
		return <-item.result
	}
	if r.current == nil {
		r.finish(id, p.Error(503, "reconnecting"), false)
		return <-item.result
	}
	var lease *time.Timer
	lease = time.AfterFunc(time.Second, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if item.lease == lease {
			r.finish(id, p.Response(204, nil), true)
		}
	})
	item.lease = lease
	return p.Response(204, nil)
}
