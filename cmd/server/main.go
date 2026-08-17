// Command server is the HL7 ingestion receiver.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/joho/godotenv"

	"github.com/martinkinghello/hl7-server/internal/hl7"
	"github.com/martinkinghello/hl7-server/internal/httpapi"
	"github.com/martinkinghello/hl7-server/internal/ingest"
	"github.com/martinkinghello/hl7-server/internal/store"
)

const (
	defaultPort         = "8080"
	defaultDBPath       = "./data/messages.db"
	defaultMaxBodyBytes = 1 << 20 // 1 MiB
	defaultProfileDir   = "./config/profiles"
	defaultLogLevel     = "info"

	defaultReadHeaderTimeoutSeconds = 5
	defaultReadTimeoutSeconds       = 30
	defaultWriteTimeoutSeconds      = 30
	defaultIdleTimeoutSeconds       = 60
)

func main() {
	// .env is a local convenience, not a deployment mechanism — Docker Compose
	// and real deployments set environment variables directly. A missing file
	// is not an error.
	_ = godotenv.Load()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: parseLogLevel(env("LOG_LEVEL", defaultLogLevel)),
	}))
	slog.SetDefault(logger)

	if err := run(logger); err != nil {
		logger.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	port := env("PORT", defaultPort)
	dbPath := env("DB_PATH", defaultDBPath)
	maxBody := envInt("MAX_BODY_BYTES", defaultMaxBodyBytes)
	profileDir := env("PROFILE_DIR", defaultProfileDir)

	readHeaderTimeout := envSeconds("READ_HEADER_TIMEOUT", defaultReadHeaderTimeoutSeconds)
	readTimeout := envSeconds("READ_TIMEOUT", defaultReadTimeoutSeconds)
	writeTimeout := envSeconds("WRITE_TIMEOUT", defaultWriteTimeoutSeconds)
	idleTimeout := envSeconds("IDLE_TIMEOUT", defaultIdleTimeoutSeconds)

	// Conformance profiles are loaded, not compiled in. Refusing to start
	// without them is deliberate: a receiver with no rulebook would accept
	// nothing and dead-letter everything, and it should say so now rather than
	// at 3am when the first message arrives.
	profiles, err := hl7.LoadRegistry(profileDir)
	if err != nil {
		return fmt.Errorf("loading conformance profiles: %w", err)
	}
	for _, p := range profiles.Profiles() {
		logger.Info("conformance profile loaded",
			"profile", p.Name, "source", p.Source(),
			"message_types", p.MessageTypes())
	}

	// The compose file mounts ./data, but make this work outside Docker too.
	if dir := filepath.Dir(dbPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}

	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := st.Close(); cerr != nil {
			logger.Error("closing store", "err", cerr)
		}
	}()

	logger.Info("store ready", "path", dbPath)

	svc := ingest.New(st, profiles, logger)
	api := httpapi.New(svc, st, logger, maxBody)

	srv := &http.Server{
		Addr:    ":" + port,
		Handler: api.Router(),
		// HL7 senders can be slow and chatty; these are conservative starting
		// points, not tuned values. Revisit once we know the real transport.
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
	}

	// Graceful shutdown: an in-flight ingest should finish writing before we
	// exit, otherwise a sender gets a connection reset for a message we may
	// have already persisted.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", srv.Addr)
		if lerr := srv.ListenAndServe(); lerr != nil && !errors.Is(lerr, http.ErrServerClosed) {
			errCh <- lerr
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		logger.Info("shutdown requested")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int64) int64 {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		slog.Warn("invalid env value, using default", "key", key, "value", v, "default", fallback)
		return fallback
	}
	return n
}

// envSeconds reads an env var as a whole number of seconds and returns it as
// a time.Duration, falling back (with a warning on invalid input) otherwise.
func envSeconds(key string, fallbackSeconds int64) time.Duration {
	return time.Duration(envInt(key, fallbackSeconds)) * time.Second
}

// parseLogLevel resolves LOG_LEVEL before the JSON logger exists, so an
// invalid value falls back to info silently rather than through a logger
// that hasn't been constructed yet.
func parseLogLevel(s string) slog.Level {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
