package storage

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestLocalStoreLifecycle(t *testing.T) {
	ctx := context.Background()
	store, err := NewLocal(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	if err := store.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	// Empty job archive returns ErrNotFound.
	var emptyBuf bytes.Buffer
	if _, err := store.WriteArchive(ctx, "job-empty", &emptyBuf); !errors.Is(err, ErrNotFound) {
		t.Fatalf("WriteArchive(empty) = %v, want ErrNotFound", err)
	}

	// PutDir + ListFiles + ReadFile + WriteFile + DownloadDir + WriteArchive.
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "index.html"), []byte("<h1>v1</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "assets", "app.css"), []byte("body{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	files, err := store.PutDir(ctx, "job-1", src)
	if err != nil {
		t.Fatalf("PutDir: %v", err)
	}
	if !slices.Equal(files, []string{"assets/app.css", "index.html"}) {
		t.Fatalf("files = %v", files)
	}

	if ok, err := store.Exists(ctx, "job-1", "index.html"); err != nil || !ok {
		t.Fatalf("Exists = %v, %v", ok, err)
	}
	if _, err := store.ReadFile(ctx, "job-1", "../escape"); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("ReadFile traversal = %v, want ErrInvalidPath", err)
	}

	if err := store.WriteFile(ctx, "job-1", "index.html", []byte("<h1>v2</h1>")); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	raw, err := store.ReadFile(ctx, "job-1", "index.html")
	if err != nil || string(raw) != "<h1>v2</h1>" {
		t.Fatalf("ReadFile = %q, %v", raw, err)
	}
	if err := store.WriteFile(ctx, "job-1", "temp.txt", []byte("bye")); err != nil {
		t.Fatalf("WriteFile temp: %v", err)
	}
	if err := store.DeleteFile(ctx, "job-1", "temp.txt"); err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}
	if err := store.DeleteFile(ctx, "job-1", "temp.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteFile missing = %v, want ErrNotFound", err)
	}

	dst := t.TempDir()
	if err := store.DownloadDir(ctx, "job-1", dst); err != nil {
		t.Fatalf("DownloadDir: %v", err)
	}
	gotCSS, err := os.ReadFile(filepath.Join(dst, "assets", "app.css"))
	if err != nil || string(gotCSS) != "body{}" {
		t.Fatalf("downloaded app.css = %q, %v", gotCSS, err)
	}

	var arch bytes.Buffer
	count, err := store.WriteArchive(ctx, "job-1", &arch)
	if err != nil || count != 2 {
		t.Fatalf("WriteArchive = %d, %v", count, err)
	}
	gz, err := gzip.NewReader(&arch)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var archived []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		archived = append(archived, hdr.Name)
	}
	if !slices.Equal(archived, []string{"assets/app.css", "index.html"}) {
		t.Fatalf("archived = %v", archived)
	}
}

func TestS3StoreMock(t *testing.T) {
	var mu sync.Mutex
	objects := map[string][]byte{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Path style: /<bucket> or /<bucket>/<key>
		trimmed := strings.TrimPrefix(r.URL.Path, "/")
		parts := strings.SplitN(trimmed, "/", 2)
		if len(parts) == 0 || parts[0] != "test-bucket" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if len(parts) == 1 || parts[1] == "" {
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
				prefix := r.URL.Query().Get("prefix")
				type item struct {
					Key string `xml:"Key"`
				}
				var res struct {
					XMLName  xml.Name `xml:"ListBucketResult"`
					Contents []item   `xml:"Contents"`
				}
				mu.Lock()
				for k := range objects {
					if strings.HasPrefix(k, prefix) {
						res.Contents = append(res.Contents, item{Key: k})
					}
				}
				mu.Unlock()
				w.Header().Set("Content-Type", "application/xml")
				_ = xml.NewEncoder(w).Encode(res)
				return
			}
		}
		key := parts[1]
		switch r.Method {
		case http.MethodPut:
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			objects[key] = raw
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			mu.Lock()
			raw, ok := objects[key]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write(raw)
		case http.MethodHead:
			mu.Lock()
			_, ok := objects[key]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	forcePath := true
	store, err := NewS3(ctx, S3Config{
		Bucket:          "test-bucket",
		Region:          "us-east-1",
		Endpoint:        srv.URL,
		AccessKeyID:     "test",
		SecretAccessKey: "test",
		Prefix:          "artifacts",
		ForcePathStyle:  &forcePath,
	})
	if err != nil {
		t.Fatalf("NewS3: %v", err)
	}
	if err := store.Ping(ctx); err != nil {
		t.Fatalf("S3 Ping: %v", err)
	}

	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "index.html"), []byte("<h1>s3</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	files, err := store.PutDir(ctx, "job-s3", src)
	if err != nil || !slices.Equal(files, []string{"index.html"}) {
		t.Fatalf("S3 PutDir = %v, %v", files, err)
	}

	raw, err := store.ReadFile(ctx, "job-s3", "index.html")
	if err != nil || string(raw) != "<h1>s3</h1>" {
		t.Fatalf("S3 ReadFile = %q, %v", raw, err)
	}
	if err := store.WriteFile(ctx, "job-s3", "index.html", []byte("<h1>s3-v2</h1>")); err != nil {
		t.Fatalf("S3 WriteFile: %v", err)
	}
	var arch bytes.Buffer
	count, err := store.WriteArchive(ctx, "job-s3", &arch)
	if err != nil || count != 1 {
		t.Fatalf("S3 WriteArchive = %d, %v", count, err)
	}
}
