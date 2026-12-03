// Package storage provides a pluggable artifact store backed by a local
// filesystem volume or an S3-compatible object store (AWS S3 / RustFS / MinIO).
package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
)

var (
	// ErrNotFound is returned when a requested artifact or job has no files.
	ErrNotFound = errors.New("storage: not found")
	// ErrInvalidPath is returned when an artifact path attempts traversal or is empty.
	ErrInvalidPath = errors.New("storage: invalid path")
)

// Store persists and serves exported job artifacts.
type Store interface {
	PutDir(ctx context.Context, jobID, srcDir string) ([]string, error)
	DownloadDir(ctx context.Context, jobID, dstDir string) error
	ReadFile(ctx context.Context, jobID, relPath string) ([]byte, error)
	WriteFile(ctx context.Context, jobID, relPath string, data []byte) error
	DeleteFile(ctx context.Context, jobID, relPath string) error
	Exists(ctx context.Context, jobID, relPath string) (bool, error)
	ListFiles(ctx context.Context, jobID string) ([]string, error)
	WriteArchive(ctx context.Context, jobID string, w io.Writer) (int, error)
	Ping(ctx context.Context) error
}

// CleanRelPath normalizes and validates a relative slash-separated artifact path.
func CleanRelPath(name string) (string, error) {
	if name == "" || strings.ContainsRune(name, 0) {
		return "", ErrInvalidPath
	}
	name = strings.ReplaceAll(name, `\`, "/")
	if path.IsAbs(name) {
		return "", ErrInvalidPath
	}
	clean := path.Clean(name)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", ErrInvalidPath
	}
	return clean, nil
}

// NewFromEnv builds the configured artifact store from environment variables.
// STORAGE_BACKEND defaults to "volume" (local disk / PVC); "s3" uses S3_*.
func NewFromEnv(ctx context.Context, dataDir string) (Store, string, error) {
	backend := strings.ToLower(strings.TrimSpace(os.Getenv("STORAGE_BACKEND")))
	if backend == "" || backend == "volume" || backend == "local" {
		s, err := NewLocal(dataDir)
		if err != nil {
			return nil, "", err
		}
		return s, "volume", nil
	}
	if backend == "s3" {
		cfg := S3Config{
			Bucket:          strings.TrimSpace(os.Getenv("S3_BUCKET")),
			Region:          strings.TrimSpace(os.Getenv("S3_REGION")),
			Endpoint:        strings.TrimSpace(os.Getenv("S3_ENDPOINT")),
			AccessKeyID:     strings.TrimSpace(os.Getenv("S3_ACCESS_KEY_ID")),
			SecretAccessKey: strings.TrimSpace(os.Getenv("S3_SECRET_ACCESS_KEY")),
			Prefix:          strings.TrimSpace(os.Getenv("S3_PREFIX")),
		}
		if raw := strings.TrimSpace(os.Getenv("S3_FORCE_PATH_STYLE")); raw != "" {
			v := raw == "1" || strings.EqualFold(raw, "true")
			cfg.ForcePathStyle = &v
		}
		s, err := NewS3(ctx, cfg)
		if err != nil {
			return nil, "", err
		}
		return s, "s3", nil
	}
	return nil, "", fmt.Errorf("storage: unsupported STORAGE_BACKEND %q (expected volume or s3)", backend)
}
