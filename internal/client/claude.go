package client

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	p "github.com/duytbp/agent-chat/internal/protocol"
)

type observed struct {
	pid       int
	name      string
	activity  int64
	refreshed time.Time
}

func (r registry) running() bool {
	if !alive(r.PID) {
		return false
	}
	// Ignore a stale registry file if the OS has since reused its PID.
	if r.ProcStart != "" {
		if started := processInfo(r.PID).started; started != "" && started != r.ProcStart {
			return false
		}
	}
	return true
}

func (r registry) activity() int64 {
	if r.Status != "idle" {
		return 0
	}
	return max(r.UpdatedAt, r.StartedAt)
}

func (r registry) interactive() bool {
	return r.Entrypoint == "cli" && (r.Kind == "interactive" || r.Kind == "bg") && p.SessionID.MatchString(r.SessionID) && r.running()
}

// Claude may first publish a generated name and restore the user's name
// after SessionStart. A resume can also miss the hook entirely. Registration
// repairs the directory without consuming mail or claiming a wake is possible.
func (c Config) syncClaude(ctx context.Context, previous map[string]observed) map[string]observed {
	next := make(map[string]observed)
	dir := filepath.Join(c.claude, "sessions")
	files, _ := os.ReadDir(dir)
	for _, file := range files {
		if ctx.Err() != nil || !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		var reg registry
		if readJSON(filepath.Join(dir, file.Name()), &reg) != nil || !reg.interactive() {
			continue
		}
		id := reg.SessionID
		me := p.Identity{Session: id, Machine: c.Machine, Name: first(reg.Name, "session "+p.Short(id))}
		if !me.Valid() || !c.optedIn(me) {
			continue
		}
		old := previous[id]
		if old.name == me.Name && old.pid == reg.PID && old.activity == reg.activity() && time.Since(old.refreshed) < 45*time.Second {
			next[id] = old
			continue
		}
		// A live registry entry can briefly outlast SessionEnd. Skip that PID
		// without blocking a new process that resumes the same conversation ID.
		if c.ended(id, reg.PID) {
			continue
		}
		_, err := c.call(ctx, "/register", p.Request{Identity: me, ActiveAt: reg.activity()}, nil, 2*time.Second)
		if err == nil {
			next[id] = observed{pid: reg.PID, name: me.Name, activity: reg.activity(), refreshed: time.Now()}
		}
	}
	return next
}

func (c Config) ended(id string, pid int) bool {
	var owner observedOwner
	if readJSON(filepath.Join(c.state, "ended-"+id), &owner) != nil {
		return false
	}
	return owner.PID == pid && owner.Start == processInfo(pid).started
}

type observedOwner struct {
	PID   int
	Start string
}

func (c Config) watchClaude(ctx context.Context) {
	var seen map[string]observed
	for ctx.Err() == nil {
		seen = c.syncClaude(ctx, seen)
		pause(ctx, 2*time.Second)
	}
}
