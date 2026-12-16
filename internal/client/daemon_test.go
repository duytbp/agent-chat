package client

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/duytbp/agent-chat/internal/hub"
	p "github.com/duytbp/agent-chat/internal/protocol"
)

const (
	firstID  = "10000000-0000-4000-8000-000000000000"
	secondID = "20000000-0000-4000-8000-000000000000"
)

func sandbox(t *testing.T) Config {
	t.Helper()
	// Keep socket names below the Unix path length limit, including on macOS.
	dir, err := os.MkdirTemp("/tmp", "chat-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	for _, key := range []string{"CHAT_AS", "CHAT_MACHINE", "CHAT_HUB", "CHAT_TOKEN", "CHAT_DIRECT", "CHAT_ENABLE", "CODEX_HOME", "CLAUDE_CONFIG_DIR", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "CHAT_WAIT_SECONDS", "CHAT_RENEW_SECONDS"} {
		t.Setenv(key, "")
	}
	t.Setenv("HOME", dir)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	c.Machine = "box"
	c.Token = "test-token"
	return c
}

func eventually(t *testing.T, ok func() bool) {
	t.Helper()
	until := time.Now().Add(6 * time.Second)
	for time.Now().Before(until) {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("condition did not become true")
}

func testServer(t *testing.T, c *Config, addr string) *httptest.Server {
	t.Helper()
	h, err := hub.Open(filepath.Join(c.state, "test.sqlite"), c.Token)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	if addr != "" {
		srv.Listener.Close()
		srv.Listener, err = net.Listen("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
	}
	srv.Start()
	c.Hub = srv.URL
	stop := func() { srv.Close(); _ = h.Close() }
	t.Cleanup(stop)
	return srv
}

func startDaemon(t *testing.T, c Config) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := c.daemon(ctx); err != nil {
			t.Errorf("daemon: %v", err)
		}
	}()
	stop := func() { cancel(); <-done }
	t.Cleanup(stop)
	eventually(t, func() bool { return c.daemonStatus(ctx).Connected })
	return stop
}

func TestSharedConnectionAndRecovery(t *testing.T) {
	c := sandbox(t)
	srv := testServer(t, &c, "")
	ctx := t.Context()
	stop := startDaemon(t, c)
	f, err := os.Stat(c.socket())
	if err != nil || f.Mode().Perm() != 0600 {
		t.Fatalf("socket mode: %v, %v", f, err)
	}
	if err = c.daemon(ctx); err == nil {
		t.Fatal("second daemon acquired the socket")
	}
	wrong := c
	wrong.Token = "other"
	if code, _ := wrong.call(ctx, "/agents", nil, nil, time.Second); code != 401 {
		t.Fatal("configuration override ignored")
	}

	type pickup struct{ id, text string }
	got := make(chan pickup, 2)
	for _, id := range []string{firstID, secondID} {
		me := c.identity("agy", id)
		go func() {
			batch, _, err := c.poll(ctx, me, 40, true, 0)
			if err != nil || len(batch.Messages) != 1 {
				got <- pickup{id, "failed"}
				return
			}
			got <- pickup{id, batch.Messages[0].Body}
		}()
	}
	streams := func() bool {
		var d p.Diagnostics
		_, err := c.call(ctx, "/diagnostics", nil, &d, time.Second)
		return err == nil && len(d.Connections) == 1 && d.Connections[0].Subscriptions == 2
	}
	eventually(t, streams)
	// Close both HTTP and hijacked WebSocket connections, then reopen the
	// same SQLite database on the original address.
	addr := srv.Listener.Addr().String()
	srv.Close()
	if err := srv.Config.Handler.(*hub.Hub).Close(); err != nil {
		t.Fatal(err)
	}
	testServer(t, &c, addr)
	eventually(t, streams)
	if c.daemonStatus(ctx).Opens < 2 {
		t.Fatal("expected a new stream")
	}
	for _, id := range []string{secondID, firstID} {
		from := p.Identity{Session: "30000000-0000-4000-8000-000000000000", Name: "sender", Machine: "box"}
		_, err = c.call(ctx, "/send", p.Request{Identity: from, To: "@" + id, Body: id}, nil, time.Second)
		if err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		select {
		case msg := <-got:
			if msg.text != msg.id {
				t.Fatalf("wrong delivery: %+v", msg)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("subscription lost")
		}
	}
	stop()
	if _, err := c.call(ctx, "/agents", nil, nil, time.Second); err != nil {
		t.Fatalf("HTTP fallback: %v", err)
	}
}

func TestClaudeResumeRefreshesNameWithoutHook(t *testing.T) {
	c := sandbox(t)
	testServer(t, &c, "")
	ctx := t.Context()
	path := filepath.Join(c.claude, "sessions", "test.json")
	r := registry{PID: os.Getpid(), SessionID: firstID, Kind: "interactive", Entrypoint: "cli", Name: "generated"}
	if err := writeJSON(path, r); err != nil {
		t.Fatal(err)
	}
	seen := c.syncClaude(ctx, nil)
	r.Name = "restored"
	if err := writeJSON(path, r); err != nil {
		t.Fatal(err)
	}
	seen = c.syncClaude(ctx, seen)
	var list p.Agents
	_, err := c.call(ctx, "/agents", nil, &list, time.Second)
	if err != nil || len(list.Agents) != 1 || list.Agents[0].Name != "restored" || list.Agents[0].Listening {
		t.Fatalf("bad registration: %+v %v", list, err)
	}
	if err = c.bye(ctx, firstID); err != nil {
		t.Fatal(err)
	}
	// A new process presenting the same ID and name must register immediately.
	previous := seen[firstID]
	previous.pid++
	seen[firstID] = previous
	c.syncClaude(ctx, seen)
	_, err = c.call(ctx, "/agents", nil, &list, time.Second)
	if err != nil || len(list.Agents) != 1 {
		t.Fatal("resume did not restore directory entry")
	}
	r.Entrypoint = "sdk-cli"
	if err = writeJSON(path, r); err != nil {
		t.Fatal(err)
	}
	if len(c.syncClaude(ctx, nil)) != 0 {
		t.Fatal("registered a scripted session")
	}
}

func TestCodexDiscoversOnlyUserThreads(t *testing.T) {
	c := sandbox(t)
	c.DiscoverCodex = true
	testServer(t, &c, "")
	if err := os.MkdirAll(filepath.Dir(c.codexSocket()), 0700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", c.codexSocket())
	if err != nil {
		t.Fatal(err)
	}
	steered := make(chan string, 2)
	server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		for {
			var msg struct {
				ID     int
				Method string
				Params json.RawMessage
			}
			if wsjson.Read(r.Context(), ws, &msg) != nil {
				return
			}
			var result any = object{}
			switch msg.Method {
			case "initialized":
				continue
			case "thread/loaded/list":
				result = object{"data": []string{firstID, secondID}}
			case "thread/read":
				var params struct {
					ThreadID     string
					IncludeTurns bool
				}
				if json.Unmarshal(msg.Params, &params) != nil || params.IncludeTurns {
					t.Error("unexpected metadata request")
					return
				}
				source := "user"
				if params.ThreadID == secondID {
					source = "subagent"
				}
				result = object{"thread": object{"id": params.ThreadID, "threadSource": source, "canAcceptDirectInput": true, "status": object{"type": "active"}}}
			case "thread/turns/list":
				result = object{"data": []any{object{"id": "turn", "status": "inProgress"}}}
			case "turn/steer":
				steered <- string(msg.Params)
				result = object{"turnId": "turn"}
			}
			if wsjson.Write(r.Context(), ws, object{"id": msg.ID, "result": result}) != nil {
				return
			}
		}
	})}
	go server.Serve(ln)
	defer server.Close()
	startDaemon(t, c)
	ctx := t.Context()
	eventually(t, func() bool { info := c.daemonStatus(ctx); return info.Codex == 1 && info.Subscriptions == 1 })
	if _, err = os.Stat(c.sessionLock(secondID)); !os.IsNotExist(err) {
		t.Fatal("subagent registered")
	}
	req := p.Request{Identity: c.identity("agy", secondID), To: "@" + firstID, Body: "test message"}
	if _, err = c.call(ctx, "/send", req, nil, time.Second); err != nil {
		t.Fatal(err)
	}
	select {
	case prompt := <-steered:
		if !strings.Contains(prompt, "test message") || !strings.Contains(prompt, "expectedTurnId") {
			t.Fatal("invalid steer")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("no steer")
	}
	eventually(t, func() bool {
		var receipt p.Receipt
		_, err := c.call(ctx, "/receipt?id=1", nil, &receipt, time.Second)
		return err == nil && receipt.Status == "acknowledged"
	})
}

func TestDisconnectNeverReplaysSend(t *testing.T) {
	r := newRelay()
	r.connected(&link{out: make(chan p.Frame, 3), stop: func() {}})
	item, _ := r.begin(httptest.NewRequest("POST", "/send", nil).URL, []byte("{}"))
	r.disconnected()
	if res := <-item.result; res.Status != 502 {
		t.Fatal("expected uncertain send outcome")
	}
	next := &link{out: make(chan p.Frame, 3), stop: func() {}}
	r.connected(next)
	if len(next.out) != 0 {
		t.Fatal("replayed an ambiguous send")
	}
}

func TestVerifyCleansUpBothMailboxes(t *testing.T) {
	c := sandbox(t)
	testServer(t, &c, "")
	ctx := t.Context()
	if c.verify(ctx) == nil {
		t.Fatal("expected a missing-daemon error")
	}
	startDaemon(t, c)
	t.Setenv("CHAT_AS", "real-session")
	if err := c.verify(ctx); err != nil {
		t.Fatal(err)
	}
	var list p.Agents
	if _, err := c.call(ctx, "/agents", nil, &list, time.Second); err != nil || len(list.Agents) != 0 {
		t.Fatalf("leaked mailbox: %+v %v", list, err)
	}
}
