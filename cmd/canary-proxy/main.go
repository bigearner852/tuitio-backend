// Command canary-proxy serves as a weighted reverse proxy for stable and
// canary Tuitio API deployments.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/tetedu/tuitio-backend/internal/canary"
)

func main() {
	cfg, port, err := canary.ParseConfig(os.Getenv)
	if err != nil {
		slog.Default().Error("canary proxy config invalid", "error", err)
		os.Exit(1)
	}
	handler, err := canary.New(cfg)
	if err != nil {
		slog.Default().Error("canary proxy config invalid", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{
		Addr:              net.JoinHostPort("", port),
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		slog.Default().Info("canary proxy listening", "port", port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Default().Error("canary proxy listen failed", "error", err)
			stop()
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Default().Error("canary proxy shutdown", "error", err)
		os.Exit(1)
	}
}
