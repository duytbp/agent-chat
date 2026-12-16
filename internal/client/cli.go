package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	p "github.com/duytbp/agent-chat/internal/protocol"
)

const Usage = `Usage:
  chat hub                          run the SQLite message hub
  chat daemon [status]              share one connection on this machine
  chat setup [--hub URL] [--machine NAME] [--token-stdin] [--chat PATH]
             [--claude] [--codex] [--codex-hooks] [--antigravity] [--antigravity-cli] [--no-hooks]
  chat list [--all]                 list recent sessions or all retained mailboxes
  chat whoami                       print this session's identity
  chat send TARGET [--re ID] TEXT   send to @id, name or machine/name (- reads stdin)
  chat poll                         wait for mail in this session
  chat join                         register this Antigravity App conversation
  chat receipt ID                   check pickup and acknowledgement
  chat verify                       test delivery between two temporary mailboxes
  chat doctor                       inspect the hub and local integrations

Outside an agent session, set CHAT_AS to a name for this terminal.`

var errIdentity = errors.New("not in an agent session; set CHAT_AS=<label>")

func (c Config) send(ctx context.Context, args []string) (int, error) {
	req := p.Request{Identity: c.self()}
	if !req.Valid() {
		return 2, errIdentity
	}
	var words []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--re" {
			i++
			if i >= len(args) {
				return 2, errors.New("--re takes a message ID")
			}
			n, err := strconv.ParseInt(args[i], 10, 64)
			if err != nil || n < 1 {
				return 2, errors.New("--re takes a message ID")
			}
			req.Re = &n
		} else {
			words = append(words, args[i])
		}
	}
	if len(words) < 2 {
		return 2, errors.New("usage: chat send TARGET [--re ID] TEXT")
	}
	req.To = words[0]
	req.Body = strings.Join(words[1:], " ")
	if req.Body == "-" {
		data, err := io.ReadAll(io.LimitReader(os.Stdin, p.MaxBody*4+1))
		if err != nil {
			return 1, err
		}
		req.Body = strings.TrimRight(string(data), "\n\r")
	}
	if strings.TrimSpace(req.Body) == "" {
		return 2, errors.New("the message is empty")
	}
	var sent p.Sent
	if _, err := c.call(ctx, "/send", req, &sent, 10*time.Second); err != nil {
		return 1, err
	}
	fmt.Printf("sent #%d to %s [@%s] on %s", sent.ID, sent.To.Name, p.Short(sent.To.Session), sent.To.Machine)
	if !sent.Listening {
		fmt.Printf(" (not listening right now, last seen %s; it gets the message when it next listens)", sent.LastSeen)
	}
	fmt.Println()
	return 0, nil
}

func (c Config) list(ctx context.Context, all bool) error {
	var list p.Agents
	if _, err := c.call(ctx, "/agents", nil, &list, 5*time.Second); err != nil {
		return err
	}
	me := c.self()
	for _, a := range list.Agents {
		seen, _ := time.Parse(time.RFC3339Nano, a.LastSeen)
		active, _ := time.Parse(time.RFC3339Nano, a.LastActive)
		if !all && me.Session != a.Session && (!a.Listening && time.Since(seen) > 2*time.Minute || !active.IsZero() && time.Since(active) > 15*time.Minute) {
			continue
		}
		if me.Session == a.Session {
			a.Name += " (you)"
		}
		state := "listening"
		if !a.Listening {
			state = "not listening, last seen " + a.LastSeen
		}
		if all && a.LastActive != "" {
			state += ", last active " + a.LastActive
		}
		fmt.Printf("@%s\t%s\t%s\t%s", p.Short(a.Session), a.Name, a.Machine, state)
		if a.Queued > 0 {
			fmt.Printf("\t%d queued", a.Queued)
		}
		if a.PendingAck > 0 {
			fmt.Printf("\t%d awaiting acknowledgement", a.PendingAck)
		}
		fmt.Println()
	}
	return nil
}

func (c Config) receipt(ctx context.Context, args []string) (int, error) {
	if len(args) != 1 {
		return 2, errors.New("usage: chat receipt ID")
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(args[0], "#"), 10, 64)
	if err != nil || id <= 0 {
		return 2, errors.New("chat receipt requires a message ID")
	}
	var r p.Receipt
	if _, err = c.call(ctx, fmt.Sprintf("/receipt?id=%d", id), nil, &r, 5*time.Second); err != nil {
		return 1, err
	}
	fmt.Printf("#%d %s · sent %s\n", r.ID, r.Status, r.Sent)
	if r.Delivered != nil {
		fmt.Println("fetched", *r.Delivered)
	}
	if r.Resolved != nil {
		fmt.Println(r.Status, *r.Resolved)
	}
	return 0, nil
}

func (c Config) daemonStatus(ctx context.Context) status {
	var info status
	_, _ = c.call(ctx, "/status", nil, &info, 1200*time.Millisecond)
	return info
}

func (c Config) doctor(ctx context.Context) (int, error) {
	code := 0
	check := func(ok bool, label string) {
		state := "OK"
		if !ok {
			state = "WARN"
			code = 1
		}
		fmt.Printf("%s  %s\n", state, label)
	}
	fmt.Printf("Agent Chat %s on %s\n", p.Version, c.Machine)
	st := c.daemonStatus(ctx)
	check(st.Connected && st.Release == p.Version, fmt.Sprintf("daemon %s · %d subscriptions · %d Codex threads", st.Release, st.Subscriptions, st.Codex))
	var d p.Diagnostics
	if _, err := c.call(ctx, "/diagnostics", nil, &d, 5*time.Second); err != nil {
		return 1, err
	}
	check(d.Release == p.Version, "hub "+d.Release+" at "+c.Hub)
	for _, s := range d.Connections {
		fmt.Printf("  %s · %d subscriptions\n", s.Machine, s.Subscriptions)
	}
	fmt.Printf("Last 24h · %d sent · %d without pickup within 60s\n%d outstanding\n", d.Sent, d.Delayed, d.Outstanding)
	if !c.DiscoverClaude && !c.DiscoverCodex {
		if _, err := os.Stat(filepath.Join(c.claude, "sessions")); err == nil {
			check(false, "Claude discovery disabled. Enable with chat setup --claude.")
		}
	}
	if c.DiscoverClaude {
		_, err := os.Stat(filepath.Join(c.claude, "sessions"))
		check(err == nil, "Claude session registry")
	}
	if c.DiscoverCodex {
		_, err := os.Stat(c.codexSocket())
		if os.IsNotExist(err) && st.Codex == 0 {
			fmt.Println("INFO  Codex app server unavailable. Discovery waits for the socket.")
		} else {
			check(err == nil, "Codex app server socket")
		}
	}
	if _, err := os.Stat(filepath.Join(c.gemini, "config/sidecars/agent-chat/sidecar.json")); err == nil {
		check(age(filepath.Join(c.state, "agy-sidecar.heartbeat")) < 30*time.Second, "Antigravity App adapter heartbeat")
	}
	return code, nil
}

func (c Config) Run(ctx context.Context, args []string) (int, error) {
	cmd, args := args[0], args[1:]
	worker := os.Getenv("CHAT_SUPERVISOR_PID")
	if worker != "" || cmd == "codex-listen" {
		parent := os.Getppid()
		if worker != "" {
			n, err := strconv.Atoi(worker)
			if err != nil || n != parent {
				return 0, nil
			}
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		go watchParent(ctx, cancel, parent)
	}
	if slices.Contains(args, "--hook") && slices.Contains([]string{"poll", "codex-listen", "show", "bye", "agy-idle", "agy-poll"}, cmd) {
		code, err := c.hook(ctx, cmd, args)
		if err != nil && worker != "" && code != 2 {
			return 1, nil
		}
		return code, nil
	}
	var err error
	switch cmd {
	case "setup":
		return c.setup(ctx, args)
	case "whoami":
		me := c.self()
		if !me.Valid() {
			return 2, errIdentity
		}
		fmt.Printf("@%s %s on %s\n", me.Session, me.Name, me.Machine)
	case "list":
		err = c.list(ctx, slices.Contains(args, "--all"))
	case "send":
		return c.send(ctx, args)
	case "receipt":
		return c.receipt(ctx, args)
	case "verify":
		err = c.verify(ctx)
	case "doctor":
		return c.doctor(ctx)
	case "poll":
		me := c.self()
		if !me.Valid() {
			return 2, errIdentity
		}
		return c.listen(ctx, me, "plain")
	case "join":
		id := os.Getenv("ANTIGRAVITY_CONVERSATION_ID")
		if !p.SessionID.MatchString(id) || !c.optedIn(c.identity("agy", id)) {
			return 2, errors.New("run chat join in an enabled Antigravity App conversation")
		}
		err = writeFile(filepath.Join(c.state, "agy-app", id), nil)
	case "agy-sidecar":
		err = c.sidecar(ctx)
	case "agy-wake":
		if worker == "" {
			return supervise(ctx, append([]string{cmd}, args...), nil)
		}
		err = c.wake(ctx, args)
	case "daemon":
		if len(args) == 0 {
			err = c.daemon(ctx)
		} else if len(args) == 1 && args[0] == "status" {
			info := c.daemonStatus(ctx)
			err = json.NewEncoder(os.Stdout).Encode(info)
			if !info.Connected {
				return 1, err
			}
		} else {
			return 2, errors.New("usage: chat daemon [status]")
		}
	default:
		return 2, fmt.Errorf("unknown command %q (run chat --help)", cmd)
	}
	if err != nil {
		return 1, err
	}
	return 0, nil
}
