package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"relayer-listener-system/internal/api"
	"relayer-listener-system/internal/config"
	"relayer-listener-system/internal/listener"
	"relayer-listener-system/internal/relayer"
	"relayer-listener-system/internal/store"
)

func main() {
	// ── Logger ────────────────────────────────────────────────────────────────
	// Fix L-11: Handle logger initialization error
	log, err := zap.NewProduction()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to initialize logger: %v\n", err)
		os.Exit(1)
	}
	defer log.Sync()

	// ── Config ────────────────────────────────────────────────────────────────
	cfg := config.Load()

	// ── Store ─────────────────────────────────────────────────────────────────
	// Fix M-12: Uses PostgreSQL instead of SQLite
	st, err := store.New(cfg.DBDSN)
	if err != nil {
		log.Fatal("store init", zap.Error(err))
	}

	// ── Relayer service ───────────────────────────────────────────────────────
	relaySvc, err := relayer.New(
		cfg.RPCURL,
		cfg.RelayerPrivKey,
		cfg.RelayerContract,
		st,
		log,
	)
	if err != nil {
		log.Fatal("relayer init", zap.Error(err))
	}
	log.Info("relayer ready", zap.String("wallet", relaySvc.RelayerAddress().Hex()))

	// ── Listener service ──────────────────────────────────────────────────────
	listenerSvc, err := listener.New(listener.Config{
		RPCURL:           cfg.RPCURL,
		WSRPCURL:         cfg.WSRPCURL,
		ContractAddr:     cfg.RelayerContract,
		TokenAddr:        cfg.TokenAddress,
		StartBlock:       cfg.ListenerStartBlock,
		RequiredConfirms: cfg.ListenerConfirms,
		PollIntervalSec:  cfg.ListenerPollSec,
	}, st, log)
	if err != nil {
		log.Fatal("listener init", zap.Error(err))
	}

	// ── Context for graceful shutdown ─────────────────────────────────────────
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Fix L-12: Catch Listener panics and report to main thread
	listenerErr := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				listenerErr <- fmt.Errorf("listener panicked: %v", r)
			}
		}()
		log.Info("listener starting")
		listenerSvc.Run(ctx)
		log.Info("listener stopped")
	}()

	// ── HTTP server ───────────────────────────────────────────────────────────
	gin.SetMode(gin.ReleaseMode)
	engine := gin.New()
	engine.Use(gin.Recovery())
	engine.Use(requestLogger(log))

	handler := api.NewHandler(relaySvc, st, log)
	handler.RegisterRoutes(engine)

	srv := &http.Server{
		Addr:         ":" + cfg.ServerPort,
		Handler:      engine,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
	}

	go func() {
		log.Info("http server starting", zap.String("port", cfg.ServerPort))
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal("listen error", zap.Error(err))
		}
	}()

	// ── Wait for signal or listener crash ─────────────────────────────────────
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)

	select {
	case <-quit:
		log.Info("received shutdown signal")
	case err := <-listenerErr:
		// Fix L-12: Main thread is now aware of listener crashes
		log.Error("listener crashed — initiating shutdown", zap.Error(err))
	}

	log.Info("shutting down...")
	cancel() // stop listener

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutCancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		log.Error("server shutdown error", zap.Error(err))
	}
	log.Info("server stopped")
}

func requestLogger(log *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		log.Info("http",
			zap.String("method", c.Request.Method),
			zap.String("path", c.Request.URL.Path),
			zap.Int("status", c.Writer.Status()),
			zap.Duration("latency", time.Since(start)),
		)
	}
}
