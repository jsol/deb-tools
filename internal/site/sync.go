// Package site mirrors a built static site (e.g. Hugo's public/) into a
// bucket served by an S3 website endpoint (e.g. Garage's).
package site

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/jsol/deb-tools/internal/store"
)

// Options configures a sync.
type Options struct {
	DryRun bool
	// AllowMassDelete permits deleting more than half of a bucket with more
	// than MassDeleteMin objects, which usually means the wrong bucket or an
	// empty build.
	AllowMassDelete bool
	Logf            func(format string, args ...any)
}

// MassDeleteMin is the bucket size from which the mass-delete guard applies.
const MassDeleteMin = 10

// Result lists what a sync changed (or would change, in a dry run).
type Result struct {
	Uploaded  []string
	Deleted   []string
	Unchanged int
}

type localFile struct {
	key  string
	path string
	size int64
	md5  string
}

// Sync makes the bucket an exact copy of dir. Files are uploaded only when
// their content changed (by MD5), in an order that keeps the site working
// while it runs: assets first, then pages (HTML), and stale objects are
// deleted last.
func Sync(ctx context.Context, st store.SyncStore, dir string, o Options) (*Result, error) {
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	local, err := walk(dir)
	if err != nil {
		return nil, err
	}
	if len(local) == 0 {
		return nil, fmt.Errorf("%s contains no files; refusing to empty the bucket", dir)
	}
	remote, err := st.List(ctx)
	if err != nil {
		return nil, err
	}
	have := map[string]store.Object{}
	for _, obj := range remote {
		have[obj.Key] = obj
	}

	res := &Result{}
	var assets, pages []localFile
	for _, f := range local {
		if obj, ok := have[f.key]; ok && obj.Size == f.size && strings.EqualFold(obj.ETag, f.md5) {
			res.Unchanged++
			continue
		}
		if isPage(f.key) {
			pages = append(pages, f)
		} else {
			assets = append(assets, f)
		}
	}
	keep := map[string]bool{}
	for _, f := range local {
		keep[f.key] = true
	}
	var stale []string
	for _, obj := range remote {
		if !keep[obj.Key] {
			stale = append(stale, obj.Key)
		}
	}
	slices.Sort(stale)
	if len(remote) > MassDeleteMin && 2*len(stale) > len(remote) && !o.AllowMassDelete {
		return nil, fmt.Errorf("would delete %d of the bucket's %d objects; check the bucket and "+
			"the build, then use --allow-mass-delete if this is intended", len(stale), len(remote))
	}

	for _, f := range append(assets, pages...) {
		res.Uploaded = append(res.Uploaded, f.key)
		if o.DryRun {
			o.Logf("would upload %s", f.key)
			continue
		}
		data, err := os.ReadFile(f.path)
		if err != nil {
			return nil, err
		}
		if err := st.Put(ctx, f.key, data, Meta(f.key)); err != nil {
			return nil, err
		}
		o.Logf("uploaded %s", f.key)
	}
	for _, key := range stale {
		res.Deleted = append(res.Deleted, key)
		if o.DryRun {
			o.Logf("would delete %s", key)
			continue
		}
		if err := st.Delete(ctx, key); err != nil {
			return nil, err
		}
		o.Logf("deleted %s", key)
	}
	return res, nil
}

// walk lists the regular files under dir, keyed by slash-separated path.
func walk(dir string) ([]localFile, error) {
	var out []localFile
	err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() {
			return nil
		}
		if !e.Type().IsRegular() {
			return fmt.Errorf("%s: only regular files can be published (symlinks are not followed)", p)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		sum := md5.Sum(data)
		out = append(out, localFile{
			key: filepath.ToSlash(rel), path: p, size: int64(len(data)), md5: hex.EncodeToString(sum[:]),
		})
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%s does not exist: build the site first", dir)
	}
	slices.SortFunc(out, func(a, b localFile) int { return strings.Compare(a.key, b.key) })
	return out, err
}

func isPage(key string) bool { return strings.EqualFold(path.Ext(key), ".html") }

// Content types for common site files; the system table covers the rest.
var contentTypes = map[string]string{
	".html":        "text/html; charset=utf-8",
	".css":         "text/css; charset=utf-8",
	".js":          "text/javascript; charset=utf-8",
	".mjs":         "text/javascript; charset=utf-8",
	".json":        "application/json",
	".xml":         "application/xml",
	".txt":         "text/plain; charset=utf-8",
	".svg":         "image/svg+xml",
	".png":         "image/png",
	".jpg":         "image/jpeg",
	".jpeg":        "image/jpeg",
	".gif":         "image/gif",
	".webp":        "image/webp",
	".avif":        "image/avif",
	".ico":         "image/x-icon",
	".woff":        "font/woff",
	".woff2":       "font/woff2",
	".ttf":         "font/ttf",
	".otf":         "font/otf",
	".pdf":         "application/pdf",
	".webmanifest": "application/manifest+json",
	".wasm":        "application/wasm",
	".map":         "application/json",
}

// Hugo's fingerprinted resources: name.<md5/sha256 hex>.ext
var fingerprinted = regexp.MustCompile(`\.[0-9a-f]{32,64}\.[A-Za-z0-9]+$`)

// Meta returns the Content-Type and Cache-Control for a key. Pages, feeds
// and other files whose URL never changes are revalidated on every request;
// fingerprinted assets are cached for a year; other assets for an hour.
func Meta(key string) store.Meta {
	ext := strings.ToLower(path.Ext(key))
	ct := contentTypes[ext]
	if ct == "" {
		ct = mime.TypeByExtension(ext)
	}
	if ct == "" {
		ct = "application/octet-stream"
	}
	cache := "public, max-age=3600"
	switch {
	case fingerprinted.MatchString(path.Base(key)):
		cache = "public, max-age=31536000, immutable"
	case ext == ".html" || ext == ".xml" || ext == ".json" || ext == ".txt" || ext == ".webmanifest":
		cache = "no-cache"
	}
	return store.Meta{ContentType: ct, CacheControl: cache}
}
