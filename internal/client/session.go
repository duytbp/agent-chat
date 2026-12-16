package client

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	p "github.com/duytbp/agent-chat/internal/protocol"
)

type registry struct {
	UpdatedAt, StartedAt              int64
	Status, ProcStart                 string
	PID                               int
	SessionID, Name, Kind, Entrypoint string
}

func alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func (c Config) lookup(id string) (registry, bool) {
	dir := filepath.Join(c.claude, "sessions")
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		var reg registry
		if readJSON(filepath.Join(dir, entry.Name()), &reg) == nil && reg.SessionID == id && reg.running() {
			return reg, true
		}
	}
	return registry{}, false
}

func (c Config) identity(kind, id string) p.Identity {
	name := kind + "-" + p.Short(id)
	if kind == "claude" {
		reg, _ := c.lookup(id)
		name = first(reg.Name, "session "+p.Short(id))
	}
	return p.Identity{Session: id, Machine: c.Machine, Name: name}
}

func (c Config) self() p.Identity {
	if label := os.Getenv("CHAT_AS"); label != "" {
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte("agent-chat:"+c.Machine+"/"+label)))
		id := strings.Join([]string{hash[:8], hash[8:12], hash[12:16], hash[16:20], hash[20:32]}, "-")
		return p.Identity{Session: id, Machine: c.Machine, Name: label}
	}
	for _, v := range []struct{ key, kind string }{
		{"CLAUDE_CODE_SESSION_ID", "claude"}, {"CODEX_THREAD_ID", "codex"}, {"ANTIGRAVITY_CONVERSATION_ID", "agy"},
	} {
		if id := os.Getenv(v.key); p.SessionID.MatchString(id) {
			return c.identity(v.kind, id)
		}
	}
	return p.Identity{}
}

// Kernel start time distinguishes a live process from a recycled PID on Linux.
type process struct {
	parent, tty int
	started     string
}

func processInfo(pid int) process {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return process{}
	}
	line := string(data)
	fields := strings.Fields(line[strings.LastIndex(line, ")")+1:])
	if len(fields) < 20 {
		return process{}
	}
	parent, _ := strconv.Atoi(fields[1])
	tty, _ := strconv.Atoi(fields[4])
	return process{parent, tty, fields[19]}
}

func holder(path string) int {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pidText, start, _ := strings.Cut(string(data), " ")
	pid, _ := strconv.Atoi(pidText)
	if !alive(pid) {
		return 0
	}
	if start != "" && start != processInfo(pid).started {
		return 0
	}
	return pid
}

type lock struct {
	path string
	file *os.File
}

func (l *lock) owned() bool {
	current, err := os.Stat(l.path)
	if err != nil {
		return false
	}
	held, err := l.file.Stat()
	return err == nil && os.SameFile(current, held)
}

func (l *lock) release() {
	if l.owned() {
		_ = os.Remove(l.path)
	}
	_ = l.file.Close()
}

// flock serializes contenders while the PID record supports older listeners.
func acquire(path string) (*lock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	l := &lock{path, f}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil || !l.owned() || holder(path) != 0 {
		f.Close()
		return nil, fmt.Errorf("already listening (pid %d)", holder(path))
	}
	pid := os.Getpid()
	if err = f.Truncate(0); err == nil {
		_, err = fmt.Fprintf(f, "%d %s", pid, processInfo(pid).started)
	}
	if err != nil {
		l.release()
		return nil, err
	}
	return l, nil
}

func (c Config) sessionLock(id string) string { return filepath.Join(c.state, "session-"+id+".lock") }

func age(path string) time.Duration {
	info, err := os.Stat(path)
	if err != nil {
		return 1<<63 - 1
	}
	return max(0, time.Since(info.ModTime()))
}
