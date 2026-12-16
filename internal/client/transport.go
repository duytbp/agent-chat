package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	p "github.com/duytbp/agent-chat/internal/protocol"
)

func unixClient(path string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		},
	}}
}

func (c Config) request(ctx context.Context, path string, body any, local bool) (*http.Response, error) {
	method := "GET"
	var data []byte
	if body != nil {
		method = "POST"
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		data = b
	}
	base := c.Hub
	client := http.DefaultClient
	if local {
		base = "http://localhost"
		client = unixClient(c.socket())
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if local {
		req.Header.Set("X-Chat-Profile", c.profile())
	} else if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return client.Do(req)
}

// Only retry a send if it definitely never reached the daemon.
func (c Config) call(ctx context.Context, path string, body, out any, timeout time.Duration) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	localOnly := path == "/status" || path == "/codex"
	var res *http.Response
	var err error
	if localOnly || os.Getenv("CHAT_DIRECT") != "1" {
		res, err = c.request(ctx, path, body, true)
		var op *net.OpError
		if err != nil && (localOnly || path == "/send" && (!errors.As(err, &op) || op.Op != "dial")) {
			return 0, err
		}
		if res != nil && res.Header.Get("X-Chat-Direct") == "1" && !localOnly {
			res.Body.Close()
			res = nil
		}
	}
	if res == nil {
		res, err = c.request(ctx, path, body, false)
		if err != nil {
			return 0, fmt.Errorf("the hub at %s is unreachable: %w", c.Hub, err)
		}
	}
	defer res.Body.Close()
	code := res.StatusCode
	if code == 204 {
		return code, nil
	}
	dec := json.NewDecoder(io.LimitReader(res.Body, 16<<20))
	if code != 200 {
		var info struct{ Error string }
		_ = dec.Decode(&info)
		return code, errors.New(first(info.Error, res.Status))
	}
	if out != nil {
		return code, dec.Decode(out)
	}
	return code, nil
}

func writeReply(w http.ResponseWriter, reply p.Reply) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(reply.Status)
	if reply.Status != 204 {
		_, _ = w.Write(reply.Data)
	}
}

func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
