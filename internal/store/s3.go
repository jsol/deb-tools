package store

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// S3Config describes an S3-compatible bucket (Garage, MinIO, AWS, ...).
type S3Config struct {
	Endpoint        string // e.g. https://s3.example.com
	Region          string
	Bucket          string
	AccessKeyID     string
	SecretAccessKey string
}

// S3 is a Store backed by an S3 bucket, using path-style requests.
type S3 struct {
	client *minio.Client
	bucket string
}

// NewS3 connects to the bucket described by cfg.
func NewS3(cfg S3Config) (*S3, error) {
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("store: endpoint must be an http(s) URL, got %q", cfg.Endpoint)
	}
	if u.Path != "" && u.Path != "/" {
		return nil, fmt.Errorf("store: endpoint must not have a path, got %q", cfg.Endpoint)
	}
	client, err := minio.New(u.Host, &minio.Options{
		Creds:        credentials.NewStaticV4(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
		Secure:       u.Scheme == "https",
		Region:       cfg.Region,
		BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	return &S3{client: client, bucket: cfg.Bucket}, nil
}

func (s *S3) Get(ctx context.Context, key string) ([]byte, error) {
	obj, err := s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err == nil {
		var data []byte
		data, err = io.ReadAll(obj) // GetObject is lazy: errors surface on read
		obj.Close()
		if err == nil {
			return data, nil
		}
	}
	if minio.ToErrorResponse(err).Code == "NoSuchKey" {
		return nil, ErrNotExist
	}
	return nil, fmt.Errorf("store: get %s: %w", key, err)
}

func (s *S3) Put(ctx context.Context, key string, data []byte, meta Meta) error {
	_, err := s.client.PutObject(ctx, s.bucket, key, bytes.NewReader(data), int64(len(data)),
		minio.PutObjectOptions{ContentType: meta.ContentType, CacheControl: meta.CacheControl})
	if err != nil {
		return fmt.Errorf("store: put %s: %w", key, err)
	}
	return nil
}

// List returns every object in the bucket.
func (s *S3) List(ctx context.Context) ([]Object, error) {
	var out []Object
	for obj := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Recursive: true}) {
		if obj.Err != nil {
			return nil, fmt.Errorf("store: list %s: %w", s.bucket, obj.Err)
		}
		out = append(out, Object{Key: obj.Key, Size: obj.Size, ETag: strings.Trim(obj.ETag, `"`)})
	}
	return out, nil
}

func (s *S3) Delete(ctx context.Context, key string) error {
	if err := s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{}); err != nil {
		return fmt.Errorf("store: delete %s: %w", key, err)
	}
	return nil
}
