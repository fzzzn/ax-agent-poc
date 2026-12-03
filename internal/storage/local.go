package storage

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// LocalStore stores job artifacts under <dataDir>/artifacts/<jobID>/.
type LocalStore struct {
	root string
}

var _ Store = (*LocalStore)(nil)

// NewLocal initializes a local volume artifact store under dataDir.
func NewLocal(dataDir string) (*LocalStore, error) {
	if dataDir == "" {
		dataDir = "./data"
	}
	root := filepath.Join(dataDir, "artifacts")
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("storage: create artifacts root: %w", err)
	}
	return &LocalStore{root: root}, nil
}

func (s *LocalStore) jobDir(jobID string) (string, error) {
	cleanID, err := CleanRelPath(jobID)
	if err != nil || cleanID == "" {
		return "", ErrInvalidPath
	}
	return filepath.Join(s.root, filepath.FromSlash(cleanID)), nil
}

func (s *LocalStore) resolve(jobID, relPath string) (string, string, error) {
	jdir, err := s.jobDir(jobID)
	if err != nil {
		return "", "", err
	}
	clean, err := CleanRelPath(relPath)
	if err != nil {
		return "", "", err
	}
	dst := filepath.Join(jdir, filepath.FromSlash(clean))
	return dst, clean, nil
}

func (s *LocalStore) PutDir(_ context.Context, jobID, srcDir string) ([]string, error) {
	jdir, err := s.jobDir(jobID)
	if err != nil {
		return nil, err
	}
	if err := os.RemoveAll(jdir); err != nil {
		return nil, fmt.Errorf("storage: reset job dir: %w", err)
	}
	if err := os.MkdirAll(jdir, 0o755); err != nil {
		return nil, fmt.Errorf("storage: create job dir: %w", err)
	}

	var files []string
	err = filepath.WalkDir(srcDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(srcDir, p)
		if err != nil {
			return err
		}
		clean, err := CleanRelPath(filepath.ToSlash(rel))
		if err != nil {
			return err
		}
		dst := filepath.Join(jdir, filepath.FromSlash(clean))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := os.WriteFile(dst, raw, 0o644); err != nil {
			return err
		}
		files = append(files, clean)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(files)
	return files, nil
}

func (s *LocalStore) DownloadDir(ctx context.Context, jobID, dstDir string) error {
	files, err := s.ListFiles(ctx, jobID)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}
	jdir, err := s.jobDir(jobID)
	if err != nil {
		return err
	}
	for _, rel := range files {
		src := filepath.Join(jdir, filepath.FromSlash(rel))
		dst := filepath.Join(dstDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		raw, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		if err := os.WriteFile(dst, raw, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func (s *LocalStore) ReadFile(_ context.Context, jobID, relPath string) ([]byte, error) {
	dst, _, err := s.resolve(jobID, relPath)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(dst)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, ErrNotFound
	}
	return os.ReadFile(dst)
}

func (s *LocalStore) Exists(_ context.Context, jobID, relPath string) (bool, error) {
	dst, _, err := s.resolve(jobID, relPath)
	if err != nil {
		return false, err
	}
	info, err := os.Lstat(dst)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return info.Mode().IsRegular(), nil
}

func (s *LocalStore) WriteFile(_ context.Context, jobID, relPath string, data []byte) error {
	dst, _, err := s.resolve(jobID, relPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (s *LocalStore) DeleteFile(_ context.Context, jobID, relPath string) error {
	dst, _, err := s.resolve(jobID, relPath)
	if err != nil {
		return err
	}
	if err := os.Remove(dst); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ErrNotFound
		}
		return err
	}
	return nil
}

func (s *LocalStore) ListFiles(_ context.Context, jobID string) ([]string, error) {
	jdir, err := s.jobDir(jobID)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(jdir)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.IsDir()) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var files []string
	err = filepath.WalkDir(jdir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if !fi.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(jdir, p)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(files)
	return files, nil
}

func (s *LocalStore) WriteArchive(ctx context.Context, jobID string, w io.Writer) (int, error) {
	files, err := s.ListFiles(ctx, jobID)
	if err != nil {
		return 0, err
	}
	if len(files) == 0 {
		return 0, ErrNotFound
	}
	jdir, err := s.jobDir(jobID)
	if err != nil {
		return 0, err
	}

	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	written := 0
	for _, rel := range files {
		p := filepath.Join(jdir, filepath.FromSlash(rel))
		info, err := os.Lstat(p)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return written, err
		}
		hdr.Name = rel
		if hdr.ModTime.IsZero() {
			hdr.ModTime = time.Now().UTC()
		}
		if err := tw.WriteHeader(hdr); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return written, err
		}
		f, err := os.Open(p)
		if err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return written, err
		}
		_, copyErr := io.Copy(tw, f)
		if closeErr := f.Close(); copyErr == nil {
			copyErr = closeErr
		}
		if copyErr != nil {
			_ = tw.Close()
			_ = gz.Close()
			return written, copyErr
		}
		written++
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		return written, err
	}
	if err := gz.Close(); err != nil {
		return written, err
	}
	return written, nil
}

func (s *LocalStore) Ping(_ context.Context) error {
	info, err := os.Stat(s.root)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("storage: %s is not a directory", s.root)
	}
	return nil
}
