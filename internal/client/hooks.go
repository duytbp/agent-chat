package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	p "github.com/duytbp/agent-chat/internal/protocol"
)

type hook struct {
	Session                                                   string `json:"session_id"`
	Agent                                                     string `json:"agent_id"`
	Event                                                     string `json:"hook_event_name"`
	ConversationID                                            string
	FullyIdle                                                 bool
	RootConversationID, ArtifactDirectoryPath, TranscriptPath string
}

func (c Config) hook(ctx context.Context, cmd string, args []string) (int, error) {
	var h hook
	err := json.NewDecoder(io.LimitReader(os.Stdin, 8<<20)).Decode(&h)
	if cmd == "agy-poll" || cmd == "agy-idle" {
		if err != nil {
			h = hook{}
		}
		return 0, c.agyHook(ctx, h, cmd, args)
	}
	if err != nil || h.Agent != "" || !p.SessionID.MatchString(h.Session) {
		return 0, nil
	}
	switch cmd {
	case "show":
		return 0, c.show(h.Session)
	case "bye":
		if reg, ok := c.lookup(h.Session); ok && reg.interactive() {
			_ = writeJSON(filepath.Join(c.state, "ended-"+h.Session), observedOwner{reg.PID, processInfo(reg.PID).started})
		}
		return 0, c.bye(ctx, h.Session)
	case "poll", "codex-listen":
	default:
		return 0, nil
	}
	if os.Getenv("CHAT_ENABLE") == "0" {
		return 0, nil
	}
	kind := "claude"
	if cmd == "codex-listen" {
		kind = "codex"
	}
	me := c.identity(kind, h.Session)
	if kind == "claude" {
		reg, ok := c.lookup(h.Session)
		for tries := 0; !ok && h.Event == "SessionStart" && tries < 30; tries++ {
			if !pause(ctx, time.Second) {
				return 0, nil
			}
			reg, ok = c.lookup(h.Session)
		}
		if !ok || !reg.interactive() {
			return 0, nil
		}
		if h.Event == "SessionStart" {
			_ = os.Remove(filepath.Join(c.state, "ended-"+h.Session))
		}
		me.Name = first(reg.Name, me.Name)
	}
	if !c.optedIn(me) {
		return 0, nil
	}
	if os.Getenv("CHAT_SUPERVISOR_PID") != "" {
		return c.listen(ctx, me, kind)
	}
	if kind == "codex" && os.Getenv("CHAT_DIRECT") != "1" {
		var result struct{ OK bool }
		_, err := c.call(ctx, "/codex", registration{Session: h.Session, Home: c.codex}, &result, time.Second)
		if err == nil && result.OK {
			return 0, nil
		}
	}
	if holder(c.sessionLock(h.Session)) != 0 {
		return 0, nil
	}
	input, err := json.Marshal(hook{Session: h.Session})
	if err != nil {
		return 1, err
	}
	return supervise(ctx, []string{cmd, "--hook"}, input)
}

// Keep the original hook attached to the harness. Only a successful worker
// handoff may exit with Claude's special wake status.
func supervise(ctx context.Context, args []string, input []byte) (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return 1, err
	}
	delay := 250 * time.Millisecond
	for ctx.Err() == nil {
		started := time.Now()
		cmd := exec.CommandContext(ctx, exe, args...)
		cmd.Env = append(os.Environ(), "CHAT_SUPERVISOR_PID="+strconv.Itoa(os.Getpid()))
		cmd.Stdin = bytes.NewReader(input)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
		cmd.WaitDelay = 2 * time.Second
		err := cmd.Run()
		if err == nil || ctx.Err() != nil {
			return 0, nil
		}
		var exit *exec.ExitError
		if args[0] == "poll" && errors.As(err, &exit) && exit.ExitCode() == 2 {
			return 2, nil
		}
		if time.Since(started) > 30*time.Second {
			delay = 250 * time.Millisecond
		}
		pause(ctx, delay)
		delay = min(5*time.Second, 2*delay)
	}
	return 0, nil
}

func watchParent(ctx context.Context, cancel context.CancelFunc, pid int) {
	for os.Getppid() == pid {
		if !pause(ctx, time.Second) {
			return
		}
	}
	cancel()
}
