// Package store holds the apt repository's files: an S3 bucket in production,
// a local directory or memory for tests.
package store

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// ErrNotExist is returned by Get when the object does not exist. Any other
// error means the store could not be read, which must never be treated as
// "empty": that would overwrite what other publishers put there.
var ErrNotExist = errors.New("object does not exist")

// Meta is optional metadata for an uploaded object.
type Meta struct {
	ContentType  string
	CacheControl string
}

// Store is a flat key/value object store with "/"-separated keys.
type Store interface {
	Get(ctx context.Context, key string) ([]byte, error)
	Put(ctx context.Context, key string, data []byte, meta Meta) error
}

// Object describes a stored object for syncing.
type Object struct {
	Key  string
	Size int64
	// ETag is the object's MD5 in hex for single-part uploads (S3, Garage);
	// other values (multipart uploads) never match a local MD5.
	ETag string
}

// SyncStore can also list and delete objects, for mirroring a directory.
type SyncStore interface {
	Store
	List(ctx context.Context) ([]Object, error)
	Delete(ctx context.Context, key string) error
}

func md5Hex(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

// Mem is an in-memory Store. GetHook, if set, runs before every Get and can
// return an error or change the contents, to simulate failures and
// concurrent publishers in tests.
type Mem struct {
	mu      sync.Mutex
	objects map[string][]byte
	meta    map[string]Meta
	GetHook func(key string) error
}

// NewMem returns an empty in-memory store.
func NewMem() *Mem {
	return &Mem{objects: map[string][]byte{}, meta: map[string]Meta{}}
}

func (m *Mem) Get(_ context.Context, key string) ([]byte, error) {
	if m.GetHook != nil {
		if err := m.GetHook(key); err != nil {
			return nil, err
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	data, ok := m.objects[key]
	if !ok {
		return nil, ErrNotExist
	}
	return append([]byte(nil), data...), nil
}

func (m *Mem) Put(_ context.Context, key string, data []byte, meta Meta) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = append([]byte(nil), data...)
	m.meta[key] = meta
	return nil
}

func (m *Mem) List(_ context.Context) ([]Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Object
	for k, v := range m.objects {
		out = append(out, Object{Key: k, Size: int64(len(v)), ETag: md5Hex(v)})
	}
	return out, nil
}

func (m *Mem) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
	delete(m.meta, key)
	return nil
}

// Set stores data without metadata, bypassing hooks (for test setup).
func (m *Mem) Set(key string, data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = append([]byte(nil), data...)
}

// Objects returns a copy of all keys and contents.
func (m *Mem) Objects() map[string][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return maps.Clone(m.objects)
}

// Meta returns the metadata stored with key.
func (m *Mem) Meta(key string) Meta {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.meta[key]
}

// Dir is a Store backed by a local directory (e.g. a repository served by a
// local web server, or for testing with apt's file: URIs).
type Dir struct{ Root string }

func (d Dir) path(key string) (string, error) {
	clean := filepath.Clean("/" + key)
	if clean == "/" || strings.Contains(key, "\\") {
		return "", errors.New("store: invalid key " + key)
	}
	return filepath.Join(d.Root, clean), nil
}

func (d Dir) Get(_ context.Context, key string) ([]byte, error) {
	p, err := d.path(key)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotExist
	}
	return data, err
}

func (d Dir) List(_ context.Context) ([]Object, error) {
	var out []Object
	err := filepath.WalkDir(d.Root, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && p == d.Root {
				return fs.SkipAll // nothing stored yet
			}
			return err
		}
		if !e.Type().IsRegular() || strings.HasPrefix(e.Name(), ".tmp-") {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(d.Root, p)
		out = append(out, Object{Key: filepath.ToSlash(rel), Size: int64(len(data)), ETag: md5Hex(data)})
		return nil
	})
	return out, err
}

func (d Dir) Delete(_ context.Context, key string) error {
	p, err := d.path(key)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (d Dir) Put(_ context.Context, key string, data []byte, _ Meta) error {
	p, err := d.path(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p)
}
