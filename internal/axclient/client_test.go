package axclient

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestPackSeedDir(t *testing.T) {
	emptyDir := t.TempDir()
	got, err := packSeedDir(emptyDir)
	if err != nil {
		t.Fatalf("packSeedDir(empty): %v", err)
	}
	if got != nil {
		t.Fatalf("packSeedDir(empty) = %d bytes, want nil", len(got))
	}

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".ax"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<h1>v1</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "app.js"), []byte("console.log(1)"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".ax", "secret"), []byte("skip"), 0o644); err != nil {
		t.Fatal(err)
	}

	archive, err := packSeedDir(dir)
	if err != nil {
		t.Fatalf("packSeedDir(nested): %v", err)
	}
	if len(archive) == 0 {
		t.Fatal("packSeedDir(nested) returned empty archive")
	}

	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	entries := map[string]string{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("tar.Next: %v", err)
		}
		raw, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("ReadAll(%s): %v", hdr.Name, err)
		}
		entries[hdr.Name] = string(raw)
	}

	if len(entries) != 2 || entries["index.html"] != "<h1>v1</h1>" || entries["sub/app.js"] != "console.log(1)" {
		t.Fatalf("entries = %#v, want index.html and sub/app.js only", entries)
	}
}

func TestManifestSeedEnv(t *testing.T) {
	spec := TaskSpec{
		Name:      "af-1",
		AteSpace:  "default",
		Workspace: "omp-9router",
		Gateway:   "nine-router",
		Model:     "model",
		Prompt:    "hi",
	}

	hasSeed := func(raw []byte) bool {
		var m taskManifest
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		for _, e := range m.Spec.Env {
			if e.Name == "AF_SEED" && e.Value == "1" {
				return true
			}
		}
		return false
	}

	noSeedRaw, err := manifest(spec, "img", false)
	if err != nil {
		t.Fatalf("manifest(false): %v", err)
	}
	if hasSeed(noSeedRaw) {
		t.Fatal("expected AF_SEED=1 to be absent when seed=false")
	}

	seedRaw, err := manifest(spec, "img", true)
	if err != nil {
		t.Fatalf("manifest(true): %v", err)
	}
	if !hasSeed(seedRaw) {
		t.Fatal("expected AF_SEED=1 when seed=true")
	}
}
