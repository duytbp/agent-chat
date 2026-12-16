package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/duytbp/agent-chat/internal/hub"
	"github.com/duytbp/agent-chat/internal/protocol"
)

// Re-enter the real CLI in a child so the test covers process supervision,
// hook stdin, stderr and exit status, including workers launched by the CLI.
func TestMain(m *testing.M) {
	if os.Getenv("AGENT_CHAT_TEST_PROCESS") == "1" {
		main()
		return
	}
	os.Exit(m.Run())
}

type fixture struct {
	t             *testing.T
	dir, exe, url string
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h, err := hub.Open(":memory:", "testing")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(func() { srv.Close(); _ = h.Close() })
	return fixture{t, t.TempDir(), exe, srv.URL}
}
func (f fixture) command(name string, args ...string) *exec.Cmd {
	ctx, cancel := context.WithTimeout(f.t.Context(), 15*time.Second)
	f.t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, f.exe, args...)
	cmd.Env = []string{"AGENT_CHAT_TEST_PROCESS=1", "GORACE=atexit_sleep_ms=0", "HOME=" + f.dir, "CHAT_HUB=" + f.url, "CHAT_TOKEN=testing", "CHAT_MACHINE=box", "CHAT_AS=" + name}
	return cmd
}
func (f fixture) run(name string, args ...string) string {
	f.t.Helper()
	output, err := f.command(name, args...).Output()
	if err != nil {
		f.t.Fatalf("%v: %v\n%s", args, err, output)
	}
	return string(output)
}

func TestTerminalRoundTrip(t *testing.T) {
	f := newFixture(t)
	receiver := f.command("reviewer", "poll")
	var out bytes.Buffer
	receiver.Stdout = &out
	if err := receiver.Start(); err != nil {
		t.Fatal(err)
	}
	defer receiver.Process.Kill()
	for deadline := time.Now().Add(5 * time.Second); ; {
		if strings.Contains(f.run("sender", "list"), "reviewer\tbox\tlistening") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("receiver never registered")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if sent := f.run("sender", "send", "reviewer", "ready"); !strings.Contains(sent, "sent #1") {
		t.Fatal(sent)
	}
	if err := receiver.Wait(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "\nready\n") {
		t.Fatal(out.String())
	}
	if r := f.run("sender", "receipt", "1"); !strings.Contains(r, "acknowledged") {
		t.Fatal(r)
	}
}

func TestClaudeResumeReceivesQueuedMail(t *testing.T) {
	f := newFixture(t)
	const id = "12345678-0000-4000-8000-000000000000"
	// Simulate a restored session that already received directory registration
	// from the daemon but whose wake hook has not started yet.
	data := fmt.Sprintf(`{"pid":%d,"sessionId":"%s","name":"review","kind":"interactive","entrypoint":"cli"}`, os.Getpid(), id)
	dir := filepath.Join(f.dir, ".claude", "sessions")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "test.json"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	input := fmt.Sprintf(`{"session_id":"%s","hook_event_name":"SessionStart"}`, id)
	sender := f.command("", "whoami")
	sender.Env = append(sender.Env, "CLAUDE_CODE_SESSION_ID="+id)
	if out, err := sender.Output(); err != nil || !strings.Contains(string(out), "review") {
		t.Fatalf("session lookup: %s %v", out, err)
	}
	payload, err := json.Marshal(protocol.Identity{Session: id, Name: "review", Machine: "box"})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), "POST", f.url+"/register", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer testing")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal(res.Status)
	}
	if s := f.run("sender", "send", "review", "queued before resume"); !strings.Contains(s, "not listening") {
		t.Fatal(s)
	}
	wake := f.command("", "poll", "--hook")
	wake.Stdin = strings.NewReader(input)
	output, err := wake.CombinedOutput()
	if err == nil || wake.ProcessState.ExitCode() != 2 || !strings.Contains(string(output), "queued before resume") {
		t.Fatalf("wake: %v %s", err, output)
	}
	for i := range 2 {
		show := f.command("", "show", "--hook")
		show.Stdin = strings.NewReader(input)
		text, err := show.Output()
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 && !json.Valid(text) || i == 1 && len(text) != 0 {
			t.Fatalf("display %d: %s", i, text)
		}
	}
}

func TestHelpAndVersion(t *testing.T) {
	f := newFixture(t)
	if f.run("", "--version") != protocol.Version+"\n" {
		t.Error("incorrect version")
	}
	if !strings.Contains(f.run("", "--help"), "chat daemon") {
		t.Error("missing daemon help")
	}
}
