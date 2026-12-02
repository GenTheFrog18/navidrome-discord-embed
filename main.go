package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

var version = "dev"

func run(args []string, lookup func(string) (string, bool), out, diagnostics io.Writer) int {
	if len(args) != 0 {
		if len(args) != 1 {
			fmt.Fprintln(diagnostics, "Invalid arguments. See --help.")
			return 2
		}
		switch args[0] {
		case "--help", "-h":
			fmt.Fprintln(out, "Navidrome Discord Embed\nUsage: musicembed [--help | --version | --check-config]\nSet NAVIDROME_URL and PUBLIC_URL to run the service.")
			return 0
		case "--version":
			fmt.Fprintln(out, "musicembed", version)
			return 0
		case "--check-config":
		default:
			fmt.Fprintln(diagnostics, "Invalid argument. See --help.")
			return 2
		}
	}
	c, err := readConfig(lookup)
	if err != nil {
		fmt.Fprintln(diagnostics, err)
		return 2
	}
	if c.browserImplicit && browserOriginNeedsWarning(c) {
		fmt.Fprintln(diagnostics, "warning: NAVIDROME_BROWSER_URL is unset while NAVIDROME_URL appears local or private; set NAVIDROME_BROWSER_URL to the public Navidrome base for external playback and redirects")
	}
	if len(args) != 0 {
		fmt.Fprintln(out, "Configuration valid.")
		return 0
	}
	logger := slog.New(slog.NewTextHandler(diagnostics, &slog.HandlerOptions{Level: c.level}))
	listener, err := net.Listen("tcp", c.listen)
	if err != nil {
		logger.Error("could not bind LISTEN_ADDR")
		return 1
	}
	defer listener.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	service := newService(c, logger)
	defer service.client.CloseIdleConnections()
	server := service.httpServer(ctx)
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	logger.Info("listening", "version", version)
	select {
	case err := <-done:
		if !errors.Is(err, http.ErrServerClosed) {
			logger.Error("listener failed")
			return 1
		}
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if server.Shutdown(shutdown) != nil {
			_ = server.Close()
			logger.Error("shutdown deadline exceeded")
			return 1
		}
	}
	return 0
}

func main() { os.Exit(run(os.Args[1:], os.LookupEnv, os.Stdout, os.Stderr)) }
