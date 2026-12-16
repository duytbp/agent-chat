package client

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"time"

	p "github.com/duytbp/agent-chat/internal/protocol"
)

// A pool owns the lifetime of registered Codex threads or App conversations.
// Marker files contain no prompts or connection details.
type pool struct {
	ctx       context.Context
	config    Config
	kind, dir string
	mu        sync.Mutex
	active    map[string]context.CancelFunc
	missing   map[string]time.Time
	workers   sync.WaitGroup
}

func newPool(ctx context.Context, c Config, kind string) *pool {
	name := "codex-threads"
	if kind == "agy" {
		name = "agy-app"
	}
	return &pool{ctx: ctx, config: c, kind: kind, dir: filepath.Join(c.state, name), active: map[string]context.CancelFunc{}, missing: map[string]time.Time{}}
}
func (s *pool) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.active)
}

func (s *pool) register(id string) bool {
	if !p.SessionID.MatchString(id) || !s.config.optedIn(s.config.identity(s.kind, id)) {
		return false
	}
	if _, err := os.Stat(s.config.codexSocket()); err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil || writeFile(filepath.Join(s.dir, id), nil) != nil {
		return false
	}
	delete(s.missing, id)
	s.start(id)
	return true
}

func (s *pool) forget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.kind == "codex" && s.config.DiscoverCodex {
		_ = writeFile(filepath.Join(s.dir, "ended", id), nil)
	}
	s.remove(id)
}

func (s *pool) discover(t threadInfo) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !t.eligible(t.ID, time.Now()) || !p.SessionID.MatchString(t.ID) {
		return
	}
	tombstone := filepath.Join(s.dir, "ended", t.ID)
	if f, err := os.Stat(tombstone); err == nil {
		if t.UpdatedAt <= f.ModTime().Unix() {
			return
		}
		_ = os.Remove(tombstone)
	}
	if writeFile(filepath.Join(s.dir, t.ID), nil) == nil {
		s.start(t.ID)
	}
}

func (s *pool) remove(id string) {
	_ = os.Remove(filepath.Join(s.dir, id))
	delete(s.missing, id)
	if cancel := s.active[id]; cancel != nil {
		cancel()
	}
}

// Called with the pool locked. The per-session lock also excludes fallback hooks.
func (s *pool) start(id string) {
	if s.active[id] != nil || s.ctx.Err() != nil || holder(s.config.sessionLock(id)) != 0 {
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.active[id] = cancel
	s.workers.Go(func() {
		defer cancel()
		me := s.config.identity(s.kind, id)
		_, _ = s.config.listen(ctx, me, s.kind)
		s.mu.Lock()
		delete(s.active, id)
		s.mu.Unlock()
	})
}

func (s *pool) scan(ctx context.Context) {
	files, _ := os.ReadDir(s.dir)
	if len(files) == 0 && !(s.kind == "codex" && s.config.DiscoverCodex) {
		return
	}
	var loaded map[string]bool
	if s.kind == "codex" {
		known := make(map[string]bool)
		for _, file := range files {
			known[file.Name()] = true
		}
		var recent []threadInfo
		loaded, recent, _ = s.config.loaded(ctx, known)
		for _, info := range recent {
			s.discover(info)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range files {
		id := e.Name()
		if !p.SessionID.MatchString(id) || !e.Type().IsRegular() {
			continue
		}
		marker := filepath.Join(s.dir, id)
		if _, err := os.Stat(marker); err != nil {
			continue
		}
		if !s.config.optedIn(s.config.identity(s.kind, id)) || s.kind == "agy" && age(marker) >= 24*time.Hour {
			s.remove(id)
		} else if s.kind == "agy" || loaded[id] {
			delete(s.missing, id)
			s.start(id)
		} else {
			// Tolerate short app server restarts without reviving unloaded threads.
			if s.missing[id].IsZero() {
				s.missing[id] = time.Now()
			}
			gone := time.Since(s.missing[id])
			if cancel := s.active[id]; cancel != nil && gone > 30*time.Second {
				cancel()
			}
			if loaded != nil && gone > 2*time.Minute {
				s.remove(id)
			}
		}
	}
}

func (s *pool) run(ctx context.Context) {
	interval := 10 * time.Second
	if s.kind == "agy" {
		interval = time.Second
	}
	for ctx.Err() == nil {
		s.scan(ctx)
		if !pause(ctx, interval) {
			break
		}
	}
	// Serialize shutdown with any registration accepted just before cancellation.
	s.mu.Lock()
	for _, cancel := range s.active {
		cancel()
	}
	s.mu.Unlock()
	s.workers.Wait()
}
