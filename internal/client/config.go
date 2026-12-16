// Package client provides the CLI, local session adapters and shared daemon.
package client

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	p "github.com/duytbp/agent-chat/internal/protocol"
)

type settings struct {
	DiscoverCodex  bool   `json:"discoverCodex,omitempty"`
	DiscoverClaude bool   `json:"discoverClaude,omitempty"`
	Hub            string `json:"hub"`
	Token          string `json:"token,omitempty"`
	Machine        string `json:"machine"`
}

type Config struct {
	settings
	dir, state, claude, codex, gemini, binary string
	wait                                      int
	renew                                     time.Duration
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func Load() (Config, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Config{}, err
	}
	c := Config{
		dir:    filepath.Join(env("XDG_CONFIG_HOME", filepath.Join(home, ".config")), "agent-chat"),
		state:  filepath.Join(env("XDG_STATE_HOME", filepath.Join(home, ".local/state")), "agent-chat"),
		claude: env("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude")),
		codex:  env("CODEX_HOME", filepath.Join(home, ".codex")),
		gemini: filepath.Join(home, ".gemini"),
		binary: filepath.Join(home, ".local/bin/chat"),
		wait:   50,
		renew:  22 * 24 * time.Hour,
	}
	if err = readJSON(filepath.Join(c.dir, "config.json"), &c.settings); err != nil && !errors.Is(err, os.ErrNotExist) {
		return c, fmt.Errorf("read client settings: %w", err)
	}
	host, _ := os.Hostname()
	c.Machine = env("CHAT_MACHINE", first(c.Machine, strings.Split(host, ".")[0]))
	defaultHub := strings.TrimRight(first(c.Hub, "http://127.0.0.1:8318"), "/")
	c.Hub = strings.TrimRight(env("CHAT_HUB", defaultHub), "/")
	if c.Hub != defaultHub {
		c.Token = ""
	}
	c.Token = env("CHAT_TOKEN", c.Token)
	if n, err := strconv.Atoi(os.Getenv("CHAT_WAIT_SECONDS")); err == nil && n >= 0 {
		c.wait = min(n, p.MaxWait)
	}
	if n, err := strconv.ParseFloat(os.Getenv("CHAT_RENEW_SECONDS"), 64); err == nil && n >= 0 {
		c.renew = time.Duration(n * float64(time.Second))
	}
	return c, c.validate()
}

func first(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}

func (s settings) validate() error {
	u, err := url.Parse(s.Hub)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("expected an HTTP or HTTPS hub URL")
	}
	if !p.Label(s.Machine) {
		return errors.New("machine must be a printable label of 1–64 characters")
	}
	return nil
}

// A CLI override must never silently reuse a different hub's connection.
func (c Config) profile() string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	var token *string
	if c.Token != "" {
		token = &c.Token
	}
	_ = enc.Encode([]any{c.Hub, c.Machine, token})
	return fmt.Sprintf("%x", sha256.Sum256(bytes.TrimSpace(buf.Bytes())))
}

func (c Config) socket() string { return filepath.Join(c.dir, "run", "chat.sock") }

func (c Config) codexSocket() string {
	return filepath.Join(c.codex, "app-server-control", "app-server-control.sock")
}

func (c Config) optedIn(me p.Identity) bool {
	if os.Getenv("CHAT_ENABLE") == "0" {
		return false
	}
	data, err := os.ReadFile(filepath.Join(c.dir, "listeners"))
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		part, _, _ := strings.Cut(line, "#")
		label := strings.TrimSpace(part)
		switch {
		case strings.HasPrefix(label, "@"):
			if len(label) > 1 && strings.HasPrefix(me.Session, strings.ToLower(label[1:])) {
				return true
			}
		case strings.HasSuffix(label, "*"):
			if strings.HasPrefix(me.Name, strings.TrimSuffix(label, "*")) {
				return true
			}
		case label == me.Name:
			return true
		}
	}
	return false
}

func readJSON(path string, out any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

// Replace a file atomically. Preserve a user's symlinks to managed settings.
func writeFile(path string, data []byte) error {
	if target, err := filepath.EvalSymlinks(path); err == nil {
		path = target
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".agent-chat-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, append(data, '\n'))
}

// Debug output is opt-in. Never include message bodies, tokens or hook input.
func (c Config) debug(format string, args ...any) {
	if os.Getenv("CHAT_DEBUG") == "" {
		return
	}
	if os.MkdirAll(c.state, 0700) != nil {
		return
	}
	f, err := os.OpenFile(filepath.Join(c.state, "debug.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s pid=%d %s\n", time.Now().UTC().Format(time.RFC3339Nano), os.Getpid(), fmt.Sprintf(format, args...))
}
