package client

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	p "github.com/duytbp/agent-chat/internal/protocol"
)

type owner struct {
	pid               int
	started, terminal string
}

type armed struct{ Session, Generation string }

type pane struct {
	Address, State string
	Foreground     struct{ PID int }
	Status         struct{ App, State string }
}

var terminalName = regexp.MustCompile(`^t[a-z0-9]+$`)
var scripted = regexp.MustCompile(`^(-p|--print|--prompt|--input-format)(=|$)`)
var generationID = regexp.MustCompile(`^[a-zA-Z0-9]{26}$`)

func (c Config) native() bool { return os.Getenv("ANTIGRAVITY_LS_ADDRESS") != "" && c.api() != "" }

func (c Config) owner() (owner, bool) {
	terminal := os.Getenv("HC_TERMINAL_ID")
	if !terminalName.MatchString(terminal) {
		if !c.native() {
			return owner{}, false
		}
		terminal = "native"
	}
	pid := os.Getppid()
	for depth := 0; depth < 20 && pid > 1; depth++ {
		info := processInfo(pid)
		dir := fmt.Sprintf("/proc/%d/", pid)
		exe, _ := os.Readlink(dir + "exe")
		if info.tty != 0 && info.started != "" && filepath.Base(exe) == "agy" {
			data, err := os.ReadFile(dir + "cmdline")
			if err != nil {
				return owner{}, false
			}
			for arg := range strings.SplitSeq(string(data), "\x00") {
				if scripted.MatchString(arg) {
					return owner{}, false
				}
			}
			return owner{pid, info.started, terminal}, true
		}
		pid = info.parent
	}
	return owner{}, false
}

func (c Config) armedPath(o owner) string {
	return filepath.Join(c.state, fmt.Sprintf("agy-idle-%d-%s.json", o.pid, o.started))
}

func (c Config) arm(o owner, id string) {
	if _, err := exec.LookPath("hc"); err != nil && !c.native() {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	gen := rand.Text()
	if writeJSON(c.armedPath(o), armed{id, gen}) != nil {
		return
	}
	cmd := exec.Command(exe, "agy-wake", strconv.Itoa(o.pid), o.started, o.terminal, id, gen)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if cmd.Start() == nil {
		_ = cmd.Process.Release()
	}
}

func (o owner) idle(a pane) bool {
	return a.Address == o.terminal && a.State == "live" && a.Foreground.PID == o.pid && a.Status.App == "antigravity" && (a.Status.State == "idle" || a.Status.State == "done")
}

func hc(ctx context.Context, timeout time.Duration, out any, args ...string) bool {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	b, err := exec.CommandContext(ctx, "hc", args...).Output()
	return err == nil && json.Unmarshal(b, out) == nil
}

// Only a fixed shell comment reaches the terminal. The hook obtains actual
// message text through the inbox, even if the terminal changes foreground app.
func (o owner) wakePane(ctx context.Context, active func() bool) {
	const wake = "# Agent chat: handle the peer messages supplied by the inbox hook. If there are none, end this turn."
	for active() {
		var a pane
		if hc(ctx, 3*time.Second, &a, "get", o.terminal, "--json") && o.idle(a) && active() {
			args := []string{"send"}
			if a.Status.State == "idle" {
				args = append(args, "--if", "idle")
			}
			var result struct{ Started bool }
			if hc(ctx, 70*time.Second, &result, append(args, "--json", o.terminal, wake)...) && result.Started {
				return
			}
		}
		pause(ctx, 750*time.Millisecond)
	}
}

func (c Config) wake(ctx context.Context, args []string) error {
	if len(args) != 5 {
		return nil
	}
	pid, err := strconv.Atoi(args[0])
	if err != nil || pid < 2 {
		return nil
	}
	if _, err = strconv.ParseUint(args[1], 10, 64); err != nil {
		return nil
	}
	o := owner{pid, args[1], args[2]}
	id, gen := args[3], args[4]
	if !p.SessionID.MatchString(id) || (!generationID.MatchString(gen) && !p.SessionID.MatchString(gen)) || (o.terminal != "native" && !terminalName.MatchString(o.terminal)) {
		return nil
	}
	path := c.armedPath(o)
	me := c.identity("agy", id)
	active := func() bool {
		var a armed
		return ctx.Err() == nil && processInfo(pid).started == o.started && readJSON(path, &a) == nil && a == (armed{id, gen})
	}
	start := true
	for active() {
		batch, code, err := c.poll(ctx, me, c.wait, start, 0)
		if !active() || code == 409 || code == 410 {
			break
		}
		if err != nil {
			start = true
			pause(ctx, 5*time.Second)
			continue
		}
		start = false
		if len(batch.Messages) == 0 {
			continue
		}
		if c.native() {
			guard, err := acquire(c.sessionLock(id))
			if err != nil {
				pause(ctx, 250*time.Millisecond)
				continue
			}
			n, err := c.deliver(ctx, me, batch.Messages, active, c.deliverNative)
			guard.release()
			if err != nil {
				return err
			}
			if n > 0 {
				c.register(ctx, me, false)
				continue
			}
		}
		if o.terminal != "native" {
			o.wakePane(ctx, active)
			break
		}
		pause(ctx, 5*time.Second)
	}
	if processInfo(pid).started != o.started {
		_ = os.Remove(path)
		return c.bye(ctx, id)
	}
	return nil
}
