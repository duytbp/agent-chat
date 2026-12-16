package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	p "github.com/duytbp/agent-chat/internal/protocol"
)

type status struct {
	Release       string `json:"release"`
	Connected     bool   `json:"connected"`
	Opens         int    `json:"opens"`
	Codex         int    `json:"codex"`
	Subscriptions int    `json:"subscriptions"`
	PID           int    `json:"pid"`
}

type registration struct{ Session, Home string }

type daemon struct {
	config Config
	relay  *relay
	codex  *pool
}

func (c Config) daemon(ctx context.Context) error {
	dir := filepath.Dir(c.socket())
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return err
	}
	guard, err := acquire(filepath.Join(dir, "daemon.lock"))
	if err != nil {
		return fmt.Errorf("daemon: %w", err)
	}
	defer guard.release()
	if info, err := os.Lstat(c.socket()); err == nil && info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("expected a socket at %s", c.socket())
	}
	if err = os.Remove(c.socket()); err != nil && !os.IsNotExist(err) {
		return err
	}
	ln, err := net.Listen("unix", c.socket())
	if err != nil {
		return err
	}
	defer ln.Close()
	if err = os.Chmod(c.socket(), 0600); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	d := &daemon{config: c, relay: newRelay(), codex: newPool(ctx, c, "codex")}
	server := &http.Server{Handler: d, ReadHeaderTimeout: 5 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	var wg sync.WaitGroup
	wg.Go(func() { d.relay.run(ctx, c) })
	wg.Go(func() { d.codex.run(ctx) })
	if c.DiscoverClaude {
		wg.Go(func() { c.watchClaude(ctx) })
	}
	wg.Go(func() { <-ctx.Done(); _ = server.Close() })
	err = server.Serve(ln)
	cancel()
	wg.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func fallback(w http.ResponseWriter) {
	w.Header().Set("X-Chat-Direct", "1")
	w.WriteHeader(http.StatusServiceUnavailable)
}

func (d *daemon) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Header.Get("X-Chat-Profile") != d.config.profile() {
		fallback(w)
		return
	}
	r := d.relay
	if req.URL.Path == "/status" {
		n := d.codex.count()
		r.mu.Lock()
		info := status{Release: p.Version, PID: os.Getpid(), Connected: r.current != nil, Opens: r.opens, Subscriptions: len(r.watches), Codex: n}
		r.mu.Unlock()
		writeReply(w, p.Response(200, info))
		return
	}
	var body []byte
	if req.Method == http.MethodPost {
		b, err := io.ReadAll(http.MaxBytesReader(w, req.Body, 1<<20))
		if err != nil || !json.Valid(b) {
			writeReply(w, p.Error(400, "invalid JSON"))
			return
		}
		body = b
	} else if req.Method != http.MethodGet {
		writeReply(w, p.Error(405, "unsupported method"))
		return
	}
	switch req.URL.Path {
	case "/codex":
		var reg registration
		ok := json.Unmarshal(body, &reg) == nil && reg.Home == d.config.codex && d.codex.register(reg.Session)
		writeReply(w, p.Response(200, map[string]bool{"ok": ok}))
		return
	case "/bye":
		var data p.Request
		if json.Unmarshal(body, &data) == nil && p.SessionID.MatchString(data.Session) {
			d.codex.forget(data.Session)
			r.mu.Lock()
			if old := r.watches[data.Session]; old != nil {
				r.finish(old.frame.ID, p.Error(410, "session ended"), true)
			}
			r.mu.Unlock()
		}
	case "/poll":
		// A restored listener may race the daemon's initial handshake.
		if req.URL.Query().Get("wait") != "0" {
			for range 20 {
				r.mu.Lock()
				opened := r.opens > 0
				r.mu.Unlock()
				if opened || !pause(req.Context(), 25*time.Millisecond) {
					break
				}
			}
		}
	}
	item, duration := r.begin(req.URL, body)
	if item == nil {
		fallback(w)
		return
	}
	writeReply(w, r.wait(req.Context(), item, duration))
}
