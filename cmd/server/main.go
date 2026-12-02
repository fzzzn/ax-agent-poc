// Command server runs the AgentForge HTTP API.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/fzzzn/ax-agent-poc/internal/auth"
	"github.com/fzzzn/ax-agent-poc/internal/axclient"
	"github.com/fzzzn/ax-agent-poc/internal/db"
	"github.com/fzzzn/ax-agent-poc/internal/jobs"
	"github.com/fzzzn/ax-agent-poc/internal/storage"
	"github.com/fzzzn/ax-agent-poc/internal/web"
)

func main() {
	logger := initLogger()
	if err := run(logger); err != nil {
		logger.Error("fatal", slog.String("err", err.Error()))
		os.Exit(1)
	}
}

func initLogger() *slog.Logger {
	opts := &slog.HandlerOptions{Level: slog.LevelInfo}
	if strings.EqualFold(os.Getenv("LOG_FORMAT"), "json") {
		return slog.New(slog.NewJSONHandler(os.Stdout, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stdout, opts))
}

func run(logger *slog.Logger) error {
	addr := env("ADDR", "127.0.0.1:8090")
	publicURL := strings.TrimRight(env("PUBLIC_URL", ""), "/")
	cookieSecure := envBool("COOKIE_SECURE", strings.HasPrefix(publicURL, "https://"))
	trustProxy := envBool("TRUST_PROXY", false)

	dataDir := env("DATA_DIR", "./data")
	databaseURL := os.Getenv("DATABASE_URL")
	signupCredits := envIntAllowZero("SIGNUP_CREDITS", 10)
	sessionTTLHours := envInt("SESSION_TTL_HOURS", 168)
	defaultAtespace := env("AX_ATESPACE", "default")
	var adminEmails []string
	for _, e := range strings.Split(os.Getenv("ADMIN_EMAILS"), ",") {
		if trimmed := strings.TrimSpace(e); trimmed != "" {
			adminEmails = append(adminEmails, trimmed)
		}
	}

	maxConcurrent := envInt("MAX_CONCURRENT_JOBS", 2)
	timeout := time.Duration(envInt("JOB_TIMEOUT_SEC", 180)) * time.Second
	workspace := env("AX_WORKSPACE", "omp-9router")
	gateway := env("AX_GATEWAY", "nine-router")
	model := env("AX_MODEL", "nine-router/deepseek-v4.1-flash-1017")
	image := env("AX_RUNNER_IMAGE", "ghcr.io/google/ax/ax-runner@sha256:0937ebe5ad2d8db6bb25e88ded44d2d65de1b1bd8f0a9a97c6bb3787407d9947")

	ctx := context.Background()
	database, err := db.Open(databaseURL, dataDir)
	if err != nil {
		return fmt.Errorf("db: %w", err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}

	store, storageBackend, err := storage.NewFromEnv(ctx, dataDir)
	if err != nil {
		return fmt.Errorf("storage: %w", err)
	}

	authSvc := auth.New(database, auth.Config{
		SignupCredits:   signupCredits,
		SessionTTL:      time.Duration(sessionTTLHours) * time.Hour,
		DefaultAtespace: defaultAtespace,
		AdminEmails:     adminEmails,
	})
	if err := authSvc.EnsureAdmins(ctx); err != nil {
		return fmt.Errorf("ensure admins: %w", err)
	}

	var redirectURL string
	if publicURL != "" {
		redirectURL = publicURL + "/api/auth/github/callback"
	}
	ghOAuth := auth.NewGitHubOAuth(
		os.Getenv("GITHUB_CLIENT_ID"),
		os.Getenv("GITHUB_CLIENT_SECRET"),
		redirectURL,
	)

	runner := &axclient.CLIRunner{Image: image}
	mgr, err := jobs.New(jobs.Config{
		DB:            database,
		Storage:       store,
		MaxConcurrent: maxConcurrent,
		Timeout:       timeout,
		Workspace:     workspace,
		Gateway:       gateway,
		Model:         model,
		Runner:        runner,
		Credits:       authSvc,
	})
	if err != nil {
		return fmt.Errorf("jobs: %w", err)
	}
	defer mgr.Close()

	srv := web.New(authSvc, ghOAuth, mgr, store, database, web.ServerConfig{
		PublicURL:      publicURL,
		CookieSecure:   cookieSecure,
		TrustProxy:     trustProxy,
		StorageBackend: storageBackend,
		Logger:         logger,
	})

	httpServer := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-sigCtx.Done():
				return
			case <-ticker.C:
				_ = authSvc.CleanupExpiredSessions(context.Background())
			}
		}
	}()

	serveErr := make(chan error, 1)
	go func() {
		logger.Info("agentforge listening",
			slog.String("addr", addr),
			slog.String("db", string(database.Dialect)),
			slog.String("storage", storageBackend),
			slog.Bool("githubOAuth", ghOAuth.Enabled()),
			slog.Int("maxConcurrent", maxConcurrent),
		)
		err := httpServer.ListenAndServe()
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErr <- err
	}()

	select {
	case err := <-serveErr:
		return err
	case <-sigCtx.Done():
	}

	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	return <-serveErr
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	v, err := strconv.Atoi(os.Getenv(key))
	if err != nil || v <= 0 {
		return fallback
	}
	return v
}

func envIntAllowZero(key string, fallback int) int {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		return fallback
	}
	return v
}

func envBool(key string, fallback bool) bool {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	return raw == "1" || strings.EqualFold(raw, "true") || strings.EqualFold(raw, "yes")
}
