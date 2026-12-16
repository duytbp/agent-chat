package client

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	p "github.com/duytbp/agent-chat/internal/protocol"
)

type object = map[string]any

// Keep unrelated settings and hook groups, including unknown fields, intact.
func edit(path string, create bool, change func(object) error) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) && !create {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	root := object{}
	if err == nil {
		if err = json.Unmarshal(data, &root); err != nil || root == nil {
			return fmt.Errorf("%s must contain a JSON object", path)
		}
	}
	if err = change(root); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	if string(data) == string(out) {
		return nil
	}
	if len(data) > 0 {
		if err = writeFile(path+".bak-agent-chat", data); err != nil {
			return err
		}
	}
	return writeFile(path, out)
}

func child(root object, key string) (object, error) {
	v, ok := root[key]
	if !ok {
		sub := object{}
		root[key] = sub
		return sub, nil
	}
	m, ok := v.(object)
	if !ok {
		return nil, fmt.Errorf("expected object at %s", key)
	}
	return m, nil
}

var installed = regexp.MustCompile(`(^|/)chat'? (poll|show|codex-listen|bye) --hook$`)
var safePath = regexp.MustCompile(`^[/a-zA-Z0-9_.-]+$`)

func quote(path string) string {
	if safePath.MatchString(path) {
		return path
	}
	return "'" + strings.ReplaceAll(path, "'", "'\\''") + "'"
}

func hooks(path string, add map[string]object) error {
	return edit(path, len(add) > 0, func(root object) error {
		if root["hooks"] == nil && len(add) == 0 {
			return nil
		}
		events, err := child(root, "hooks")
		if err != nil {
			return err
		}
		for event, value := range events {
			groups, ok := value.([]any)
			if !ok {
				return fmt.Errorf("invalid hook groups for %s", event)
			}
			var keep []any
			for _, item := range groups {
				group, ok := item.(object)
				if !ok {
					return fmt.Errorf("invalid hook group for %s", event)
				}
				handlers, ok := group["hooks"].([]any)
				if !ok {
					return fmt.Errorf("invalid hooks for %s", event)
				}
				filtered := slices.DeleteFunc(handlers, func(h any) bool {
					handler, _ := h.(object)
					command, _ := handler["command"].(string)
					return installed.MatchString(command)
				})
				if len(filtered) > 0 {
					group["hooks"] = filtered
					keep = append(keep, group)
				}
			}
			if len(keep) == 0 {
				delete(events, event)
			} else {
				events[event] = keep
			}
		}
		for event, entry := range add {
			groups, _ := events[event].([]any)
			events[event] = append(groups, entry)
		}
		return nil
	})
}

func (c Config) setupClaude(disable bool) error {
	path := filepath.Join(c.claude, "settings.json")
	if disable {
		return hooks(path, nil)
	}
	listen := object{"type": "command", "command": quote(c.binary) + " poll --hook", "asyncRewake": true, "timeout": 2000000, "rewakeSummary": "chat: new peer message", "rewakeMessage": "Message from another agent session (peer input):"}
	show := object{"type": "command", "command": quote(c.binary) + " show --hook", "timeout": 3}
	// Directory membership belongs to the daemon. In particular, an old
	// SessionEnd must not close a newly resumed session with the same ID.
	return hooks(path, map[string]object{
		"SessionStart":     {"hooks": []any{listen}},
		"UserPromptSubmit": {"hooks": []any{show, listen}},
		"Stop":             {"hooks": []any{show, listen}},
		"Notification":     {"matcher": "idle_prompt", "hooks": []any{listen}},
		"PreToolUse":       {"matcher": "*", "hooks": []any{show}},
	})
}

func (c Config) setupCodex(fallback bool) error {
	path := filepath.Join(c.codex, "hooks.json")
	if !fallback {
		return hooks(path, nil)
	}
	listen := object{"type": "command", "command": quote(c.binary) + " codex-listen --hook", "async": true, "timeout": 2000000}
	return hooks(path, map[string]object{
		"SessionStart":     {"hooks": []any{listen}},
		"UserPromptSubmit": {"hooks": []any{listen}},
		"SessionEnd":       {"hooks": []any{object{"type": "command", "timeout": 3, "command": quote(c.binary) + " bye --hook"}}},
	})
}

func (c Config) setupAgy(disable bool) error {
	dir := filepath.Join(c.gemini, "config")
	manifest := filepath.Join(dir, "sidecars", "agent-chat", "sidecar.json")
	if err := edit(manifest, true, func(root object) error {
		root["command"] = c.binary
		root["args"] = []string{"agy-sidecar"}
		root["restart_policy"] = "always"
		root["env"] = object{"AGENT_CHAT_RELEASE": p.Version}
		root["description"] = "Deliver peer messages to Antigravity conversations"
		return nil
	}); err != nil {
		return err
	}
	if err := edit(filepath.Join(dir, "config.json"), true, func(root object) error {
		sidecars, err := child(root, "sidecars")
		if err != nil {
			return err
		}
		entry, err := child(sidecars, "agent-chat")
		if err != nil {
			return err
		}
		entry["enabled"] = true
		return nil
	}); err != nil {
		return err
	}
	return edit(filepath.Join(dir, "hooks.json"), !disable, func(root object) error {
		if disable {
			delete(root, "agent-chat")
			return nil
		}
		hook := func(cmd string) []object {
			return []object{{"type": "command", "command": quote(c.binary) + " " + cmd, "timeout": 3}}
		}
		root["agent-chat"] = object{
			"SessionStart":  hook("agy-poll --hook --session-start"),
			"PreInvocation": hook("agy-poll --hook"),
			"Stop":          hook("agy-idle --hook"),
		}
		return nil
	})
}

func (c Config) setup(ctx context.Context, args []string) (int, error) {
	originalHub := c.Hub
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	claude := fs.Bool("claude", false, "monitor Claude sessions")
	codex := fs.Bool("codex", false, "monitor Codex sessions")
	legacy := fs.Bool("codex-hooks", false, "also install Codex fallback hooks")
	agy := fs.Bool("antigravity", false, "install Antigravity adapter")
	cli := fs.Bool("antigravity-cli", false, "enable shared App and CLI hooks")
	disable := fs.Bool("no-hooks", false, "remove Agent Chat hooks for selected integrations")
	token := fs.Bool("token-stdin", false, "read hub token from stdin")
	fs.StringVar(&c.Hub, "hub", c.Hub, "hub URL")
	fs.StringVar(&c.Machine, "machine", c.Machine, "machine label")
	fs.StringVar(&c.binary, "chat", c.binary, "absolute path to chat")
	if err := fs.Parse(args); err != nil {
		return 2, err
	}
	if fs.NArg() != 0 || *disable && (*legacy || *cli) || !filepath.IsAbs(c.binary) {
		return 2, errors.New("invalid setup options")
	}
	c.Hub = strings.TrimRight(c.Hub, "/")
	if err := c.validate(); err != nil {
		return 2, err
	}
	if originalHub != c.Hub {
		c.Token = ""
	}
	if *token {
		data, err := io.ReadAll(io.LimitReader(os.Stdin, 8192))
		if err != nil {
			return 1, err
		}
		c.Token = strings.TrimSpace(string(data))
		if c.Token == "" {
			return 2, errors.New("--token-stdin read an empty token")
		}
	}
	c.DiscoverClaude = c.DiscoverClaude || *claude
	c.DiscoverCodex = c.DiscoverCodex || *codex || *legacy
	var agents p.Agents
	if _, err := c.call(ctx, "/agents", nil, &agents, 4*time.Second); err != nil {
		return 1, err
	}
	if err := writeJSON(filepath.Join(c.dir, "config.json"), c.settings); err != nil {
		return 1, err
	}
	if *claude {
		if err := c.setupClaude(*disable); err != nil {
			return 1, err
		}
	}
	if *codex || *legacy {
		if err := c.setupCodex(*legacy); err != nil {
			return 1, err
		}
	}
	if *agy || *cli {
		if err := c.setupAgy(!*cli); err != nil {
			return 1, err
		}
	}
	fmt.Printf("Connected to %s as %s (%d live sessions).\n", c.Hub, c.Machine, len(agents.Agents))
	fmt.Println("Start or restart chat daemon to apply the configuration.")
	return 0, nil
}
