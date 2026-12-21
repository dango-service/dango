package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/dango-service/dango/internal/api"
	"github.com/dango-service/dango/internal/config"
	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/outbox"
	"github.com/dango-service/dango/internal/sync"
)

var version = "0.1.1"

func main() {
	cfg := config.Load()
	cfg.Version = version

	fmt.Printf("\n  🍡 dango daemon v%s (daikazoku)\n", version)
	fmt.Printf("  ──────────────────────────────────────────\n")
	fmt.Printf("  • Port:     %d\n", cfg.Port)
	fmt.Printf("  • Database: %s (SQLite WAL)\n", cfg.DBPath)
	fmt.Printf("  • Debug:    %t\n\n", cfg.Debug)

	databaseStarted := time.Now()
	db, err := database.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("Failed to initialize database: %v", err)
	}
	defer db.Close()
	log.Printf("startup: SQLite opened and migrations applied in %s", time.Since(databaseStarted).Round(time.Millisecond))

	// Initialize Tracker Dispatchers and Background Outbox Engine
	if cfg.SecretKey == config.DefaultSecretKey {
		log.Printf("WARN: DANGO_SECRET_KEY is not set; using default local encryption key. Set DANGO_SECRET_KEY to protect stored credentials.")
	}
	encKey := crypto.DeriveKey(cfg.SecretKey)
	multiDispatcher := sync.NewMultiDispatcher(db, encKey, &http.Client{Timeout: 30 * time.Second}, nil, nil, nil, nil)
	outboxRepo := outbox.NewRepository(db.SQLDB())
	if reg := multiDispatcher.Registry(); reg != nil {
		outboxRepo.SetTrackerResolver(reg.ResolveTrackerID, reg.TrackerAliases())
	}
	outboxEngine := outbox.NewEngine(outboxRepo, multiDispatcher)
	if paused, err := db.GetSetting(context.Background(), "sync_paused"); err != nil {
		outboxEngine.Pause()
		log.Printf("could not load persisted sync state; keeping outbox worker paused: %v", err)
	} else if strings.EqualFold(strings.TrimSpace(paused), "true") {
		outboxEngine.Pause()
		log.Printf("persisted sync pause is active; outbox worker will not dispatch events")
	}

	engineCtx, engineCancel := context.WithCancel(context.Background())
	defer engineCancel()

	serverStarted := time.Now()
	srv := api.NewServer(cfg, db)
	defer srv.Close()
	log.Printf("startup: mapping index and API initialized in %s", time.Since(serverStarted).Round(time.Millisecond))
	srv.SetConsoleWriter(os.Stderr)
	mappingCtx, cancelMapping := context.WithTimeout(engineCtx, 20*time.Second)
	if err := srv.PrepareReadingMappings(mappingCtx); err != nil {
		srv.Log("WARN", fmt.Sprintf("Reading mapping preparation failed: %v", err))
	}
	cancelMapping()
	srv.SetOutboxEngine(outboxEngine)
	srv.SetProviderRegistry(multiDispatcher.Registry())
	if srv.MappingsService() != nil {
		multiDispatcher.SetMappingsService(srv.MappingsService())
	}
	if srv.CatalogCache() != nil {
		multiDispatcher.SetCatalogCache(srv.CatalogCache())
	}
	// Install the loaded AniBridge index before the worker can pick up queued
	// anime events. Starting first could race and send valid items to review.
	outboxEngine.Start(engineCtx)
	srv.StartBackgroundTasks(engineCtx)
	log.Printf("dango outbox engine worker started.")
	log.SetOutput(io.MultiWriter(os.Stderr, srv.LogWriter()))

	httpServer := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Port),
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// Graceful shutdown handling
	shutdownCh := make(chan os.Signal, 1)
	signal.Notify(shutdownCh, os.Interrupt, syscall.SIGTERM)

	go func() {
		log.Printf("dango server listening on http://localhost:%d", cfg.Port)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("Server error: %v", err)
		}
	}()

	<-shutdownCh
	log.Println("Shutting down dango daemon gracefully...")

	engineCancel()
	srv.StopBackgroundTasks()
	log.Println("dango scheduled maintenance worker stopped.")
	outboxEngine.Stop()
	log.Println("dango outbox engine worker stopped.")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := httpServer.Shutdown(ctx); err != nil {
		log.Printf("Server shutdown error: %v", err)
	}
	log.Println("dango daemon stopped.")
}
