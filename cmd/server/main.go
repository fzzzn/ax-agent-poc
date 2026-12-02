// Command server runs the AgentForge HTTP API.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/fzzzn/ax-agent-poc/internal/auth"
	"github.com/fzzzn/ax-agent-poc/internal/axclient"
	"github.com/fzzzn/ax-agent-poc/internal/jobs"
	"github.com/fzzzn/ax-agent-poc/internal/web"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	addr := env("ADDR", "127.0.0.1:8090")
	dataDir := env("DATA_DIR", "./data")
	maxConcurrent := envInt("MAX_CONCURRENT_JOBS", 2)
	timeout := time.Duration(envInt("JOB_TIMEOUT_SEC", 180)) * time.Second
	workspace := env("AX_WORKSPACE", "omp-9router")
	gateway := env("AX_GATEWAY", "nine-router")
	model := env("AX_MODEL", "nine-router/deepseek-v4.1-flash-1017")
	image := env("AX_RUNNER_IMAGE", "ghcr.io/google/ax/ax-runner@sha256:0937ebe5ad2d8db6bb25e88ded44d2d65de1b1bd8f0a9a97c6bb3787407d9947")

	tenants, err := auth.Open(dataDir)
	if err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	runner := &axclient.CLIRunner{Image: image}
	mgr, err := jobs.New(jobs.Config{
		DataDir:       dataDir,
		MaxConcurrent: maxConcurrent,
		Timeout:       timeout,
		Workspace:     workspace,
		Gateway:       gateway,
		Model:         model,
		Runner:        runner,
		Credits:       tenants,
	})
	if err != nil {
		return fmt.Errorf("jobs: %w", err)
	}
	defer mgr.Close()

	server := &http.Server{
		Addr:              addr,
		Handler:           web.New(tenants, mgr, dataDir).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	serveErr := make(chan error, 1)
	go func() {
		log.Printf("agentforge listening on http://%s (data=%s, maxConcurrent=%d)", addr, dataDir, maxConcurrent)
		err := server.ListenAndServe()
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErr <- err
	}()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
	}

	log.Print("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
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
