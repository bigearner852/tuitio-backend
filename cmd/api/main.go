// Command api runs the Tuitio indexer and REST API in one process.
package main

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/tetedu/tuitio-backend/internal/activity"
	"github.com/tetedu/tuitio-backend/internal/api"
	"github.com/tetedu/tuitio-backend/internal/chain"
	"github.com/tetedu/tuitio-backend/internal/config"
	"github.com/tetedu/tuitio-backend/internal/indexer"
	"github.com/tetedu/tuitio-backend/internal/log"
	"github.com/tetedu/tuitio-backend/internal/metrics"
	"github.com/tetedu/tuitio-backend/internal/notify"
	"github.com/tetedu/tuitio-backend/internal/reconcile"
	"github.com/tetedu/tuitio-backend/internal/rpc"
	"github.com/tetedu/tuitio-backend/internal/store"
	"github.com/tetedu/tuitio-backend/internal/tlsutil"
	"github.com/tetedu/tuitio-backend/internal/webhook"
)

func main() {
	log.SetDefault(log.New(os.Getenv("LOG_FORMAT")))

	cfg, err := config.Load()
	if err != nil {
		slog.Default().Error("config load failed", "error", err)
		os.Exit(1)
	}
	log.LogConfig(context.Background(), cfg)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st, err := store.ConnectWithRetry(ctx, cfg.DatabaseURL,
		time.Duration(cfg.DBConnectMaxWaitSeconds)*time.Second,
		store.PoolConfig{
			MaxConns:            cfg.DBMaxConns,
			MaxConnLifetimeSecs: cfg.DBMaxConnLifetimeSeconds,
		})
	if err != nil {
		slog.Default().Error("store connect failed", "error", err)
		os.Exit(1)
	}
	defer st.Close()
	go monitorDatabasePool(ctx, st)

	rpcHTTP := &http.Client{Timeout: 30 * time.Second}
	if cfg.RPCTLSPins != "" {
		pins, err := tlsutil.ParsePins(cfg.RPCTLSPins)
		if err != nil {
			slog.Default().Error("invalid Stellar RPC TLS pins", "error", err)
			os.Exit(1)
		}
		rpcHTTP.Transport = pins.Transport(http.DefaultTransport.(*http.Transport))
	}
	client := rpc.New(cfg.RpcURL)
	client.SetHTTPClient(rpcHTTP)
	client.SetCredentials(cfg.RPCCredentials)
	ix := indexer.New(client, st,
		[]string{cfg.RegistryContract, cfg.EscrowContract},
		time.Duration(cfg.PollSeconds)*time.Second,
		cfg.StartLedger,
	)

	// Live-activity broker: the indexer publishes each recorded activity and the
	// SSE endpoint streams it. Buffer 256 events per subscriber so a brief
	// client stall never backs up the indexer.
	broker := activity.NewBroker(256)
	ix.SetBroker(broker)
	// Webhook dispatcher: queues signed deliveries for grant state changes and
	// retries failures with exponential backoff.
	webhooks := webhook.New(st, webhook.Options{
		MaxAttempts: cfg.WebhookMaxAttempts,
		BaseBackoff: time.Duration(cfg.WebhookBaseBackoffSecs) * time.Second,
		Poll:        time.Duration(cfg.WebhookPollSeconds) * time.Second,
	})
	ix.SetWebhookService(webhooks)
	// Simulation needs an existing account to name as the transaction source;
	// it neither signs nor submits, so any funded address works.
	reconcileSource := os.Getenv("RECONCILE_SOURCE")
	if reconcileSource == "" {
		reconcileSource = "GCPYAUYJNA3FQDJBEKCVHAD5TQYLNIZVNQHVVB4ZLK76B4K3EQPLBLEH"
	}
	reader := chain.NewReader(cfg.RpcURL, reconcileSource)
	reader.SetHTTPClient(rpcHTTP)
	reader.SetCredentials(cfg.RPCCredentials)
	esc := chain.NewEscrow(reader, cfg.EscrowContract)
	reg := chain.NewRegistry(reader, cfg.RegistryContract)

	// Run a reconciliation pass automatically when the indexer detects a skipped
	// history gap, and (optionally) on a periodic safety-net cadence. Passes
	// never overlap: concurrent triggers are coalesced.
	var repo reconcile.Repo = st
	super := reconcile.NewSupervisor(
		func(ctx context.Context) (reconcile.Report, error) {
			return reconcile.Run(ctx, esc, reg, repo)
		},
		func(ctx context.Context, repaired int) error {
			return st.RecordReconcile(ctx, repaired)
		},
	)
	ix.SetGapHandler(func(ctx context.Context) { super.Trigger(ctx) })
	if cfg.IndexerEnabled {
		super.StartPeriodic(ctx, time.Duration(cfg.ReconcileIntervalSeconds)*time.Second)
	} else {
		slog.Default().Info("indexer disabled")
	}

	reloadConfig := func() error {
		next, err := config.Load()
		if err != nil {
			return err
		}
		if next.DatabaseURL != cfg.DatabaseURL {
			opts := store.PoolConfig{MaxConns: next.DBMaxConns, MaxConnLifetimeSecs: next.DBMaxConnLifetimeSeconds}
			if err := st.ReloadDatabaseURL(ctx, next.DatabaseURL, opts); err != nil {
				return err
			}
		}
		if next.RPCTLSPins != cfg.RPCTLSPins {
			rpcHTTP.Transport = http.DefaultTransport.(*http.Transport)
			if next.RPCTLSPins != "" {
				pins, err := tlsutil.ParsePins(next.RPCTLSPins)
				if err != nil {
					return err
				}
				rpcHTTP.Transport = pins.Transport(http.DefaultTransport.(*http.Transport))
			}
		}
		cfg = next
		client.SetCredentials(cfg.RPCCredentials)
		reader.SetCredentials(cfg.RPCCredentials)
		log.SetLevel(log.ParseLevel(os.Getenv("LOG_LEVEL")))
		slog.Default().Info("runtime configuration reloaded",
			"rpc_credentials", len(cfg.RPCCredentials),
			"api_signing_keys", len(cfg.APISigningKeys))
		return nil
	}

	// Reload runtime configuration on SIGHUP. LOG_LEVEL and secret
	// environment values are re-read without restarting the process.
	go func() {
		sighup := make(chan os.Signal, 1)
		signal.Notify(sighup, syscall.SIGHUP)
		for range sighup {
			if err := reloadConfig(); err != nil {
				slog.Default().Error("runtime configuration reload failed", "error", err)
			}
		}
	}()

	if cfg.IndexerEnabled {
		go ix.Run(ctx)
	}
	go webhooks.Run(ctx)

	// Deliver queued subscription notifications to webhook subscribers. SSE
	// notifications are delivered by GET /api/subscriptions/stream.
	go notify.NewDispatcher(st).Run(ctx)

	apiServer := api.New(st).
		SetActivityBroker(broker).
		WithReadinessMaxStale(time.Duration(cfg.ReadinessMaxStaleSeconds) * time.Second)
	if cfg.AuthEnabled {
		apiServer = apiServer.WithAuth(api.AuthConfig{
			JWKSURL:  cfg.AuthJWKSURL,
			Issuer:   cfg.AuthIssuer,
			Audience: cfg.AuthAudience,
			APIKeys:  st,
		})
	} else {
		apiServer = apiServer.WithoutAuth()
	}
	slog.Default().Info("api authentication", "mode", cfg.AuthMode())

	srv := &http.Server{
		Addr: net.JoinHostPort(cfg.Host, cfg.Port),
		Handler: api.NewHandler(apiServer.
			SetGrantStateReader(esc).
			SetRPCClient(client).
			WithAccessLogSampleRate(cfg.AccessLogSampleRate),
			cfg.AllowedOrigins, cfg.CacheMaxAge),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	// Dropping SSE clients here (rather than waiting for the shutdown timeout
	// to kill their connections) lets them see a clean stream end.
	srv.RegisterOnShutdown(broker.Close)

	go func() {
		slog.Default().Info("api listening", "port", cfg.Port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Default().Error("api listen failed", "error", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		slog.Default().Error("api shutdown", "error", err)
	}
	os.Exit(0)
}

func monitorDatabasePool(ctx context.Context, st *store.Store) {
	record := func() {
		acquired, maximum := st.ConnectionPoolStats()
		metrics.RecordDatabasePoolStats(acquired, maximum)
	}
	record()

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			record()
		}
	}
}
