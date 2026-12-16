package client

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	p "github.com/duytbp/agent-chat/internal/protocol"
)

var structureTag = regexp.MustCompile(`(?i)<(/?(?:agent-message|system-reminder))`)
var attribute = strings.NewReplacer("&", "&amp;", "\"", "&quot;", "<", "&lt;")

func printable(body string) string {
	return strings.Map(func(ch rune) rune {
		if ch != '\n' && ch != '\t' && unicode.IsControl(ch) {
			return -1
		}
		return ch
	}, body)
}

func sender(m p.Message) (string, string) {
	if m.From == nil {
		return "agent-chat", ""
	}
	name, machine := "session "+p.Short(*m.From), "?"
	if m.Name != nil {
		name = *m.Name
	}
	if m.Machine != nil {
		machine = *m.Machine
	}
	return name, machine
}

// Peer text must not be able to terminate its own envelope.
func formatMessage(m p.Message) string {
	name, machine := sender(m)
	var b strings.Builder
	fmt.Fprintf(&b, `<agent-message id="%d" from="%s"`, m.ID, attribute.Replace(name))
	if m.From != nil {
		fmt.Fprintf(&b, ` from-session="@%s" from-machine="%s"`, p.Short(*m.From), attribute.Replace(machine))
	}
	fmt.Fprintf(&b, ` sent="%s"`, attribute.Replace(m.Sent))
	if m.Re != nil {
		fmt.Fprintf(&b, ` re="%d"`, *m.Re)
	}
	body := structureTag.ReplaceAllString(printable(m.Body), "&lt;$1")
	fmt.Fprintf(&b, ">\n%s\n</agent-message>", body)
	if m.From != nil {
		fmt.Fprintf(&b, "\nReply: chat send @%s --re %d - <<'MSG'\n…\nMSG", p.Short(*m.From), m.ID)
	}
	return b.String()
}

func formatBatch(batch p.Batch) string {
	var blocks []string
	for _, m := range batch.Messages {
		blocks = append(blocks, formatMessage(m))
	}
	if batch.More > 0 {
		noun := "messages are"
		if batch.More == 1 {
			noun = "message is"
		}
		blocks = append(blocks, fmt.Sprintf("(%d more %s waiting; they come next.)", batch.More, noun))
	}
	return strings.Join(blocks, "\n\n")
}

// Claude's background wake only shows a summary. Save the body for one foreground hook.
func (c Config) saveDisplay(id string, messages []p.Message) error {
	var parts []string
	for _, m := range messages {
		name, machine := sender(m)
		if machine != "" {
			name += " on " + machine
		}
		parts = append(parts, fmt.Sprintf("Agent chat #%d from %s:\n%s", m.ID, name, printable(m.Body)))
	}
	path := filepath.Join(c.state, "display-"+id, strconv.FormatInt(messages[0].ID, 10))
	return writeFile(path, []byte(strings.Join(parts, "\n\n")))
}

func (c Config) show(id string) error {
	dir := filepath.Join(c.state, "display-"+id)
	if _, err := os.Stat(dir); err != nil {
		return nil
	}
	guard, err := acquire(filepath.Join(dir, "display.lock"))
	if err != nil {
		return nil
	}
	defer guard.release()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var numbers []int64
	for _, entry := range entries {
		if n, err := strconv.ParseInt(entry.Name(), 10, 64); err == nil && n > 0 {
			numbers = append(numbers, n)
		}
	}
	if len(numbers) == 0 {
		return nil
	}
	slices.Sort(numbers)
	var contents, paths []string
	for _, n := range numbers {
		path := filepath.Join(dir, strconv.FormatInt(n, 10))
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		contents = append(contents, string(data))
		paths = append(paths, path)
	}
	if err := json.NewEncoder(os.Stdout).Encode(map[string]string{"systemMessage": strings.Join(contents, "\n\n")}); err != nil {
		return err
	}
	for _, path := range paths {
		_ = os.Remove(path)
	}
	return nil
}
