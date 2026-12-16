package client

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	p "github.com/duytbp/agent-chat/internal/protocol"
)

const renewed = "agent-chat: the listener restarted after 22 days. No message came; nothing to do."

func (c Config) ackFile(id string) string { return filepath.Join(c.state, "session-"+id+".ack") }

func (c Config) ackIDs(id string) []int64 {
	data, _ := os.ReadFile(c.ackFile(id))
	var ids []int64
	for value := range strings.SplitSeq(string(data), ",") {
		n, err := strconv.ParseInt(value, 10, 64)
		if err == nil && n > 0 {
			ids = append(ids, n)
		}
	}
	return ids
}

func (c Config) saveIDs(id string, messages []p.Message) error {
	ids := make([]string, len(messages))
	for i, m := range messages {
		ids[i] = strconv.FormatInt(m.ID, 10)
	}
	return writeFile(c.ackFile(id), []byte(strings.Join(ids, ",")))
}

func (c Config) bye(ctx context.Context, id string) error {
	req := p.Request{Session: id, Ack: c.ackIDs(id)}
	if _, err := c.call(ctx, "/bye", req, nil, 2500*time.Millisecond); err != nil {
		return err
	}
	return c.saveIDs(id, nil)
}

func (c Config) poll(ctx context.Context, me p.Identity, wait int, start bool, idle time.Duration) (p.Batch, int, error) {
	ids := c.ackIDs(me.Session)
	acks := make([]string, len(ids))
	for i, id := range ids {
		acks[i] = strconv.FormatInt(id, 10)
	}
	q := url.Values{"session": {me.Session}, "name": {me.Name}, "machine": {me.Machine}, "ack": {strings.Join(acks, ",")}, "wait": {strconv.Itoa(wait)}}
	if start {
		q.Set("start", "1")
	}
	if idle > 0 {
		q.Set("idleMs", strconv.FormatInt(idle.Milliseconds(), 10))
	}
	var batch p.Batch
	status, err := c.call(ctx, "/poll?"+q.Encode(), nil, &batch, time.Duration(wait+20)*time.Second)
	if err == nil && len(ids) > 0 {
		err = c.saveIDs(me.Session, nil)
	}
	return batch, status, err
}

// Persist the successful prefix after each handoff. If a later handoff fails,
// the next poll acknowledges only what the destination already accepted.
func (c Config) deliver(ctx context.Context, me p.Identity, messages []p.Message, active func() bool, send func(context.Context, string, p.Message) bool) (int, error) {
	for i, m := range messages {
		if !active() || ctx.Err() != nil || !send(ctx, me.Session, m) {
			return i, nil
		}
		if err := c.saveIDs(me.Session, messages[:i+1]); err != nil {
			return i, err
		}
	}
	return len(messages), nil
}

func (c Config) current(ctx context.Context, me *p.Identity) bool {
	reg, ok := c.lookup(me.Session)
	if !ok && pause(ctx, 300*time.Millisecond) {
		reg, ok = c.lookup(me.Session)
	}
	if ok {
		me.Name = first(reg.Name, me.Name)
	}
	return ok
}

func (c Config) listen(ctx context.Context, me p.Identity, kind string) (int, error) {
	guard, err := acquire(c.sessionLock(me.Session))
	if err != nil {
		if kind == "plain" {
			return 3, err
		}
		return 0, nil
	}
	defer guard.release()
	deadline := time.Now().Add(c.renew)
	marker := filepath.Join(c.state, "agy-app", me.Session)
	active := func() bool {
		return ctx.Err() == nil && guard.owned() && (kind != "agy" || age(marker) < 24*time.Hour && c.optedIn(me))
	}
	start := true
	delay := time.Second
	retryDelay := 5 * time.Second
	for active() {
		if kind == "claude" && !c.current(ctx, &me) {
			break
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if kind != "claude" {
				break
			}
			fmt.Fprintln(os.Stderr, renewed)
			return 2, nil
		}
		var idle time.Duration
		if kind == "agy" {
			idle = age(marker)
		}
		wait := min(c.wait, int(math.Ceil(remaining.Seconds())))
		batch, code, err := c.poll(ctx, me, wait, start || kind == "agy", idle)
		if !active() || code == 409 || code == 410 {
			break
		}
		if err != nil {
			if kind == "claude" || kind == "codex" {
				start = true
			}
			pause(ctx, delay)
			delay = min(5*time.Second, delay*2)
			continue
		}
		start = false
		delay = time.Second
		if len(batch.Messages) == 0 {
			continue
		}
		if kind == "codex" || kind == "agy" {
			send := c.deliverCodex
			if kind == "agy" {
				send = c.deliverNative
			}
			n, err := c.deliver(ctx, me, batch.Messages, active, send)
			if err != nil {
				return 1, err
			}
			if n < len(batch.Messages) {
				if kind == "codex" {
					c.debug("codex delivery failed @%s id=%d", p.Short(me.Session), batch.Messages[n].ID)
				}
				if kind == "agy" {
					break
				} // Let the next PreInvocation drain the inbox.
				pause(ctx, retryDelay)
				retryDelay = min(time.Minute, retryDelay*2)
			} else {
				retryDelay = 5 * time.Second
			}
			continue
		}
		if kind == "claude" {
			if !c.current(ctx, &me) {
				break
			}
			_ = c.saveDisplay(me.Session, batch.Messages)
			if _, err = fmt.Fprintln(os.Stderr, formatBatch(batch)); err != nil {
				return 1, err
			}
			// The original hook's exit status wakes this specific conversation.
			return 2, c.saveIDs(me.Session, batch.Messages)
		}
		if _, err = fmt.Fprintln(os.Stdout, formatBatch(batch)); err != nil {
			return 1, err
		}
		if err = c.saveIDs(me.Session, batch.Messages); err != nil {
			return 1, err
		}
		// A terminal poll exits after printing. It may never issue a next poll.
		c.register(ctx, me, true)
		return 0, nil
	}
	return 0, nil
}
