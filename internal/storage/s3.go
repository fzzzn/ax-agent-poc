package storage

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
)

// S3Config configures an S3-compatible object store.
type S3Config struct {
	Bucket          string
	Region          string
	Endpoint        string
	AccessKeyID     string
	SecretAccessKey string
	Prefix          string
	ForcePathStyle  *bool
}

// S3Store stores job artifacts in an S3 bucket (AWS S3, RustFS, or MinIO).
type S3Store struct {
	client *s3.Client
	bucket string
	prefix string
}

var _ Store = (*S3Store)(nil)

// NewS3 constructs an S3Store from cfg.
func NewS3(ctx context.Context, cfg S3Config) (*S3Store, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("storage: S3_BUCKET is required when STORAGE_BACKEND=s3")
	}
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	prefix := strings.Trim(cfg.Prefix, "/")
	if prefix == "" {
		prefix = "artifacts"
	}

	opts := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(cfg.Region),
	}
	if cfg.AccessKeyID != "" && cfg.SecretAccessKey != "" {
		opts = append(opts, awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
		))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("storage: load aws config: %w", err)
	}

	pathStyle := cfg.Endpoint != ""
	if cfg.ForcePathStyle != nil {
		pathStyle = *cfg.ForcePathStyle
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if cfg.Endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
		}
		o.UsePathStyle = pathStyle
	})
	return &S3Store{
		client: client,
		bucket: cfg.Bucket,
		prefix: prefix,
	}, nil
}

func (s *S3Store) jobPrefix(jobID string) (string, error) {
	cleanID, err := CleanRelPath(jobID)
	if err != nil {
		return "", err
	}
	return s.prefix + "/" + cleanID + "/", nil
}

func (s *S3Store) objectKey(jobID, relPath string) (string, string, error) {
	jp, err := s.jobPrefix(jobID)
	if err != nil {
		return "", "", err
	}
	clean, err := CleanRelPath(relPath)
	if err != nil {
		return "", "", err
	}
	return jp + clean, clean, nil
}

func (s *S3Store) PutDir(ctx context.Context, jobID, srcDir string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(srcDir, func(p string, d fs.DirEntry, walkErr error) error {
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
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		key, clean, err := s.objectKey(jobID, filepath.ToSlash(rel))
		if err != nil {
			return err
		}
		if _, err := s.client.PutObject(ctx, &s3.PutObjectInput{
			Bucket: aws.String(s.bucket),
			Key:    aws.String(key),
			Body:   bytes.NewReader(raw),
		}); err != nil {
			return fmt.Errorf("storage: s3 put %s: %w", clean, err)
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

func (s *S3Store) DownloadDir(ctx context.Context, jobID, dstDir string) error {
	files, err := s.ListFiles(ctx, jobID)
	if err != nil {
		return err
	}
	for _, rel := range files {
		raw, err := s.ReadFile(ctx, jobID, rel)
		if err != nil {
			return err
		}
		dst := filepath.Join(dstDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, raw, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func (s *S3Store) ReadFile(ctx context.Context, jobID, relPath string) ([]byte, error) {
	key, _, err := s.objectKey(jobID, relPath)
	if err != nil {
		return nil, err
	}
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if isS3NotFound(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	defer out.Body.Close()
	return io.ReadAll(out.Body)
}

func (s *S3Store) Exists(ctx context.Context, jobID, relPath string) (bool, error) {
	key, _, err := s.objectKey(jobID, relPath)
	if err != nil {
		return false, err
	}
	_, err = s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		if isS3NotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (s *S3Store) WriteFile(ctx context.Context, jobID, relPath string, data []byte) error {
	key, _, err := s.objectKey(jobID, relPath)
	if err != nil {
		return err
	}
	_, err = s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
		Body:   bytes.NewReader(data),
	})
	return err
}

func (s *S3Store) DeleteFile(ctx context.Context, jobID, relPath string) error {
	key, _, err := s.objectKey(jobID, relPath)
	if err != nil {
		return err
	}
	_, err = s.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	return err
}

func (s *S3Store) ListFiles(ctx context.Context, jobID string) ([]string, error) {
	jp, err := s.jobPrefix(jobID)
	if err != nil {
		return nil, err
	}
	var files []string
	var token *string
	for {
		out, err := s.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket:            aws.String(s.bucket),
			Prefix:            aws.String(jp),
			ContinuationToken: token,
		})
		if err != nil {
			return nil, err
		}
		for _, obj := range out.Contents {
			k := aws.ToString(obj.Key)
			if strings.HasPrefix(k, jp) {
				rel := strings.TrimPrefix(k, jp)
				if rel != "" && !strings.HasSuffix(rel, "/") {
					files = append(files, rel)
				}
			}
		}
		if !aws.ToBool(out.IsTruncated) || out.NextContinuationToken == nil {
			break
		}
		token = out.NextContinuationToken
	}
	slices.Sort(files)
	return files, nil
}

func (s *S3Store) WriteArchive(ctx context.Context, jobID string, w io.Writer) (int, error) {
	files, err := s.ListFiles(ctx, jobID)
	if err != nil {
		return 0, err
	}
	if len(files) == 0 {
		return 0, ErrNotFound
	}
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	now := time.Now().UTC()
	written := 0
	for _, rel := range files {
		raw, err := s.ReadFile(ctx, jobID, rel)
		if err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return written, err
		}
		hdr := &tar.Header{
			Name:    rel,
			Mode:    0o644,
			Size:    int64(len(raw)),
			ModTime: now,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return written, err
		}
		if _, err := tw.Write(raw); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			return written, err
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

func (s *S3Store) Ping(ctx context.Context) error {
	_, err := s.client.HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket: aws.String(s.bucket),
	})
	return err
}

func isS3NotFound(err error) bool {
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		code := apiErr.ErrorCode()
		return code == "NoSuchKey" || code == "NotFound" || code == "404"
	}
	return false
}
