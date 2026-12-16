package client

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"time"

	p "github.com/duytbp/agent-chat/internal/protocol"
)

// Verify round-trip delivery through the local socket using two disposable
// addresses. Never infer a test recipient from the caller's agent environment.
func (c Config) verify(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	if os.Getenv("CHAT_DIRECT") == "1" || !c.daemonStatus(ctx).Connected {
		return fmt.Errorf("verification requires a connected daemon and CHAT_DIRECT unset")
	}
	nonce := rand.Text()
	sender := probe(c.Machine, "sender")
	receiver := probe(c.Machine, "receiver")
	for _, me := range []p.Identity{sender, receiver} {
		if _, err := c.call(ctx, "/register", p.Request{Identity: me}, nil, 2*time.Second); err != nil {
			return err
		}
		defer func() {
			cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer stop()
			_, _ = c.call(cleanup, "/bye", p.Request{Identity: me}, nil, 2*time.Second)
		}()
	}
	var sent p.Sent
	req := p.Request{Identity: sender, To: "@" + receiver.Session, Body: nonce}
	if _, err := c.call(ctx, "/send", req, &sent, 3*time.Second); err != nil {
		return err
	}
	batch, _, err := c.poll(ctx, receiver, 0, false, 0)
	if err != nil {
		return err
	}
	if len(batch.Messages) != 1 || batch.Messages[0].ID != sent.ID || batch.Messages[0].Body != nonce {
		return fmt.Errorf("unexpected pickup for message #%d", sent.ID)
	}
	ack := p.Request{Identity: receiver, Ack: []int64{sent.ID}, AckOnly: true}
	if _, err = c.call(ctx, "/register", ack, nil, 2*time.Second); err != nil {
		return err
	}
	var receipt p.Receipt
	if _, err = c.call(ctx, fmt.Sprintf("/receipt?id=%d", sent.ID), nil, &receipt, 2*time.Second); err != nil {
		return err
	}
	if receipt.Status != "acknowledged" || receipt.Delivered == nil || !c.daemonStatus(ctx).Connected {
		return fmt.Errorf("incomplete daemon round trip for message #%d", sent.ID)
	}
	return json.NewEncoder(os.Stdout).Encode(receipt)
}

func probe(machine, role string) p.Identity {
	var id [16]byte
	rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	session := fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:])
	return p.Identity{Session: session, Name: "verify-" + role + "-" + p.Short(session), Machine: machine}
}
