package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/jackc/pgx/v5/pgconn"
)

// Execer is a pool or a transaction.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// ErrNoBlob means the object does not exist.
var ErrNoBlob = errors.New("store: no such blob")

// Blobs keeps audio.
type Blobs interface {
	Put(ctx context.Context, key string, b []byte) error
	Get(ctx context.Context, key string) ([]byte, error)
	Delete(ctx context.Context, key string) error
}

// sealed encrypts everything before it reaches the disk or the bucket.
type sealed struct {
	s *Store
	b Blobs
}

func (x *sealed) Put(ctx context.Context, key string, b []byte) error {
	return x.b.Put(ctx, key, x.s.Seal(b, key))
}

func (x *sealed) Get(ctx context.Context, key string) ([]byte, error) {
	b, err := x.b.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	return x.s.Unseal(b, key)
}

func (x *sealed) Delete(ctx context.Context, key string) error { return x.b.Delete(ctx, key) }

// Dir stores blobs in a directory.
type Dir string

func (d Dir) path(key string) (string, error) {
	if !filepath.IsLocal(key) {
		return "", errors.New("store: bad key")
	}
	return filepath.Join(string(d), key), nil
}

// Put implements Blobs.
func (d Dir) Put(_ context.Context, key string, b []byte) error {
	p, err := d.path(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(p), ".tmp*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), p)
}

// Get implements Blobs.
func (d Dir) Get(_ context.Context, key string) ([]byte, error) {
	p, err := d.path(key)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoBlob
	}
	return b, err
}

// Delete implements Blobs.
func (d Dir) Delete(_ context.Context, key string) error {
	p, err := d.path(key)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	_ = os.Remove(filepath.Dir(p)) // only when empty
	return nil
}

// S3 stores blobs in a bucket of any S3-compatible service.
type S3 struct {
	c      *s3.Client
	bucket string
}

// NewS3 uses the default AWS credentials; endpoint is for other services.
func NewS3(ctx context.Context, bucket, region, endpoint string) (*S3, error) {
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	if err != nil {
		return nil, err
	}
	return &S3{bucket: bucket, c: s3.NewFromConfig(cfg, func(o *s3.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
			o.UsePathStyle = !strings.Contains(endpoint, "amazonaws.com")
		}
	})}, nil
}

// Put implements Blobs.
func (s *S3) Put(ctx context.Context, key string, b []byte) error {
	_, err := s.c.PutObject(ctx, &s3.PutObjectInput{Bucket: &s.bucket, Key: &key, Body: bytes.NewReader(b)})
	return err
}

// Get implements Blobs.
func (s *S3) Get(ctx context.Context, key string) ([]byte, error) {
	o, err := s.c.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &key})
	var none *types.NoSuchKey
	if errors.As(err, &none) {
		return nil, ErrNoBlob
	}
	if err != nil {
		return nil, err
	}
	defer o.Body.Close()
	return io.ReadAll(o.Body)
}

// Delete implements Blobs.
func (s *S3) Delete(ctx context.Context, key string) error {
	_, err := s.c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: &key})
	return err
}
