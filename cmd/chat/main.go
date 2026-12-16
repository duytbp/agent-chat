// Command chat sends peer messages, runs local adapters and hosts the hub.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/duytbp/agent-chat/internal/client"
	"github.com/duytbp/agent-chat/internal/hub"
	"github.com/duytbp/agent-chat/internal/protocol"
)

func serve(ctx context.Context) error {
	host := os.Getenv("CHAT_HOST")
	if host == "" {
		host = "127.0.0.1"
	}
	port := os.Getenv("CHAT_PORT")
	if port == "" {
		port = "8318"
	}
	token := os.Getenv("CHAT_TOKEN")
	if path := os.Getenv("CHAT_TOKEN_FILE"); token == "" && path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		token = strings.TrimSpace(string(data))
		if token == "" {
			return errors.New("empty token file")
		}
	}
	if token == "" && !net.ParseIP(host).IsLoopback() && host != "localhost" {
		return errors.New("set CHAT_TOKEN_FILE before listening outside loopback")
	}
	db := os.Getenv("CHAT_DB")
	if db == "" {
		data := os.Getenv("XDG_DATA_HOME")
		if data == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			data = filepath.Join(home, ".local/share")
		}
		db = filepath.Join(data, "agent-chat/hub.sqlite")
	}
	h, err := hub.Open(db, token)
	if err != nil {
		return err
	}
	defer h.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ln, err := net.Listen("tcp", net.JoinHostPort(host, port))
	if err != nil {
		return err
	}
	server := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, IdleTimeout: 90 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	go h.Maintain(ctx)
	go func() { <-ctx.Done(); _ = server.Close() }()
	fmt.Fprintln(os.Stderr, "Agent Chat hub listening on", ln.Addr())
	if err = server.Serve(ln); errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func run(ctx context.Context, args []string) (int, error) {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" {
		fmt.Println(client.Usage)
		return 0, nil
	}
	if args[0] == "version" || args[0] == "--version" {
		fmt.Println(protocol.Version)
		return 0, nil
	}
	if args[0] == "hub" {
		if len(args) > 1 {
			return 2, errors.New("usage: chat hub")
		}
		if err := serve(ctx); err != nil {
			return 1, err
		}
		return 0, nil
	}
	c, err := client.Load()
	if err != nil {
		return 1, err
	}
	return c.Run(ctx, args)
}
func main() {
	syscall.Umask(0077)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGHUP, os.Interrupt)
	code, err := run(ctx, os.Args[1:])
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "chat:", err)
	}
	os.Exit(code)
}
