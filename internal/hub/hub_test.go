package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	p "github.com/duytbp/agent-chat/internal/protocol"
)

var (
	a = p.Identity{Session: "10000000-0000-4000-8000-000000000000", Name: "Alice", Machine: "laptop"}
	b = p.Identity{Session: "20000000-0000-4000-8000-000000000000", Name: "Bob", Machine: "server"}
)

func newHub(t *testing.T, path string) *Hub {
	t.Helper()
	h, err := Open(path, "token")
	if err != nil {
		t.Fatal(err)
	}
	h.linger = time.Millisecond
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func request(t *testing.T, h *Hub, path string, input any, code int, out any) {
	t.Helper()
	method := "GET"
	var body io.Reader
	if input != nil {
		method = "POST"
		data, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		body = bytes.NewReader(data)
	}
	req := httptest.NewRequest(method, path, body)
	req.Header.Set("Authorization", "Bearer token")
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	if res.Code != code {
		t.Fatalf("%s: got %d, want %d (%s)", path, res.Code, code, res.Body)
	}
	if out != nil {
		if err := json.Unmarshal(res.Body.Bytes(), out); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
	}
}

func poll(me p.Identity) string {
	return "/poll?" + url.Values{"name": {me.Name}, "machine": {me.Machine}, "session": {me.Session}, "wait": {"0"}}.Encode()
}

func post(t *testing.T, h *Hub, from p.Identity, to string) p.Sent {
	t.Helper()
	var sent p.Sent
	request(t, h, "/send", p.Request{Identity: from, To: to, Body: "hello"}, 200, &sent)
	return sent
}

func checkStatus(t *testing.T, h *Hub, id int64, status string) {
	t.Helper()
	var r p.Receipt
	request(t, h, "/receipt?id="+strconv.FormatInt(id, 10), nil, 200, &r)
	if r.Status != status {
		t.Fatalf("got %s, want %s", r.Status, status)
	}
}

func TestDurableDelivery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.sqlite")
	h := newHub(t, path)
	request(t, h, poll(b), nil, 204, nil)
	msg := post(t, h, a, "server/Bob")
	checkStatus(t, h, msg.ID, "queued")
	var batch p.Batch
	request(t, h, poll(b), nil, 200, &batch)
	if len(batch.Messages) != 1 || batch.Messages[0].ID != msg.ID || batch.Messages[0].Body != "hello" {
		t.Fatalf("wrong batch: %+v", batch)
	}
	checkStatus(t, h, msg.ID, "delivered")
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	h = newHub(t, path)
	request(t, h, poll(a)+"&ack=1", nil, 204, nil)
	request(t, h, poll(b), nil, 200, &batch)
	checkStatus(t, h, msg.ID, "delivered")
	request(t, h, poll(b)+"&ack=1", nil, 204, nil)
	checkStatus(t, h, msg.ID, "acknowledged")
}

func TestReturnAndResume(t *testing.T) {
	h := newHub(t, ":memory:")
	request(t, h, "/register", b, 200, nil)
	seen := post(t, h, a, b.Name)
	unread := post(t, h, a, "@20000000")
	request(t, h, "/bye", p.Request{Identity: b, Ack: []int64{seen.ID}}, 200, nil)
	checkStatus(t, h, seen.ID, "acknowledged")
	checkStatus(t, h, unread.ID, "returned")
	var notices p.Batch
	request(t, h, poll(a), nil, 200, &notices)
	if len(notices.Messages) != 1 || notices.Messages[0].From != nil || *notices.Messages[0].Re != unread.ID {
		t.Fatalf("expected a single return notice: %+v", notices)
	}
	request(t, h, poll(b), nil, 410, nil)
	request(t, h, poll(b)+"&start=1", nil, 204, nil)
}

func TestRouting(t *testing.T) {
	h := newHub(t, ":memory:")
	other := b
	other.Session = "20000000-0000-4000-8000-000000000001"
	other.Machine = "workstation"
	for _, who := range []p.Identity{b, other} {
		request(t, h, "/register", who, 200, nil)
	}
	for _, target := range []string{"Bob", "@20000000", "@2", "unknown"} {
		request(t, h, "/send", p.Request{Identity: a, To: target, Body: "hi"}, 404, nil)
	}
	if s := post(t, h, a, "workstation/Bob"); s.To.Session != other.Session {
		t.Fatalf("wrong target: %v", s)
	}
	request(t, h, "/send", p.Request{Identity: a, To: "Alice", Body: "hi"}, 400, nil)
	request(t, h, "/send", p.Request{Identity: a, To: "Bob", Body: strings.Repeat("x", p.MaxBody+1)}, 400, nil)
}

func TestBatchAndExpiry(t *testing.T) {
	h := newHub(t, ":memory:")
	request(t, h, "/register", b, 200, nil)
	for range p.MaxBatch + 1 {
		post(t, h, a, b.Name)
	}
	var batch p.Batch
	request(t, h, poll(b), nil, 200, &batch)
	if batch.More != 1 || len(batch.Messages) != p.MaxBatch {
		t.Fatalf("got %d and %d more", len(batch.Messages), batch.More)
	}
	age := func(d time.Duration) {
		if _, err := h.db.Exec("UPDATE sessions SET last_seen=?", time.Now().Add(-d).UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	age(16 * time.Minute)
	var agents p.Agents
	request(t, h, "/agents", nil, 200, &agents)
	if len(agents.Agents) != 1 || agents.Agents[0].Session != b.Session {
		t.Fatalf("wrong retained sessions: %+v", agents)
	}
	age(8 * 24 * time.Hour)
	if err := h.sweep(); err != nil {
		t.Fatal(err)
	}
	checkStatus(t, h, 1, "returned")
}

func TestAuthentication(t *testing.T) {
	h := newHub(t, ":memory:")
	for _, path := range []string{"/stream?machine=a", "/send", "/poll", "/receipt?id=1", "/agents", "/diagnostics", "/bye", "/register"} {
		r := httptest.NewRecorder()
		h.ServeHTTP(r, httptest.NewRequest(http.MethodGet, path, nil))
		if r.Code != 401 {
			t.Errorf("%s returned %d", path, r.Code)
		}
	}
}

func TestPollReplacementAndCancellation(t *testing.T) {
	h := newHub(t, ":memory:")
	u, _ := url.Parse(strings.Replace(poll(a), "wait=0", "wait=2", 1))
	_, first := h.dispatch(u, nil, nil)
	_, second := h.dispatch(u, nil, nil)
	if got := h.await(t.Context(), first); got.Status != 409 {
		t.Fatalf("unexpected replacement %v", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := h.await(ctx, second); got.Status != 204 {
		t.Fatal(got)
	}
	if len(h.waiting) != 0 {
		t.Fatal("leaked waiter")
	}
}

func TestInvalidRequests(t *testing.T) {
	h := newHub(t, ":memory:")
	for _, query := range []string{"wait=-1", "wait=121", "wait=x", "ack=-1", "ack=1,z"} {
		t.Run(query, func(t *testing.T) {
			path := strings.TrimSuffix(poll(a), "&wait=0")
			request(t, h, fmt.Sprintf("%s&%s", path, query), nil, 400, nil)
		})
	}
}
