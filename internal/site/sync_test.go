package site

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jsol/deb-tools/internal/store"
)

func writeSite(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// recorder wraps a store and records the order of uploads and deletes.
type recorder struct {
	*store.Mem
	ops []string
}

func (r *recorder) Put(ctx context.Context, key string, data []byte, meta store.Meta) error {
	r.ops = append(r.ops, "put "+key)
	return r.Mem.Put(ctx, key, data, meta)
}

func (r *recorder) Delete(ctx context.Context, key string) error {
	r.ops = append(r.ops, "delete "+key)
	return r.Mem.Delete(ctx, key)
}

func sync(t *testing.T, st store.SyncStore, dir string, o Options) *Result {
	t.Helper()
	res, err := Sync(context.Background(), st, dir, o)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestSyncOrderAndIncremental(t *testing.T) {
	st := &recorder{Mem: store.NewMem()}
	dir := writeSite(t, map[string]string{
		"index.html": "home", "css/style.css": "body{}", "recipes/bao/index.html": "bao", "index.xml": "<rss/>",
	})
	sync(t, st, dir, Options{})
	// Assets (anything but HTML) before pages, each group sorted.
	want := []string{"put css/style.css", "put index.xml", "put index.html", "put recipes/bao/index.html"}
	if !slices.Equal(st.ops, want) {
		t.Fatalf("ops = %v, want %v", st.ops, want)
	}

	// Change one page, add an asset, remove a page: only those are touched.
	st.ops = nil
	os.WriteFile(filepath.Join(dir, "index.html"), []byte("home v2"), 0o644)
	os.WriteFile(filepath.Join(dir, "img.png"), []byte("png"), 0o644)
	os.RemoveAll(filepath.Join(dir, "recipes"))
	res := sync(t, st, dir, Options{})
	want = []string{"put img.png", "put index.html", "delete recipes/bao/index.html"}
	if !slices.Equal(st.ops, want) {
		t.Fatalf("ops = %v, want %v", st.ops, want)
	}
	if res.Unchanged != 2 {
		t.Errorf("Unchanged = %d, want 2", res.Unchanged)
	}
	if got := string(st.Objects()["index.html"]); got != "home v2" {
		t.Errorf("index.html = %q", got)
	}
}

func TestSyncDryRunChangesNothing(t *testing.T) {
	st := store.NewMem()
	st.Set("old.html", []byte("old"))
	res := sync(t, st, writeSite(t, map[string]string{"index.html": "x"}), Options{DryRun: true})
	if len(res.Uploaded) != 1 || len(res.Deleted) != 1 {
		t.Errorf("plan = %+v", res)
	}
	if obj := st.Objects(); len(obj) != 1 || obj["old.html"] == nil {
		t.Errorf("dry run changed the store: %v", obj)
	}
}

func TestSyncGuards(t *testing.T) {
	st := store.NewMem()
	for i := 0; i < 20; i++ {
		st.Set(strings.Repeat("p", i+1)+".html", []byte("x"))
	}
	// An empty build never empties the bucket.
	if _, err := Sync(context.Background(), st, t.TempDir(), Options{}); err == nil {
		t.Fatal("synced an empty directory")
	}
	// A build that would delete most of the bucket needs explicit permission.
	small := writeSite(t, map[string]string{"index.html": "x"})
	if _, err := Sync(context.Background(), st, small, Options{}); err == nil || !strings.Contains(err.Error(), "allow-mass-delete") {
		t.Fatalf("err = %v", err)
	}
	if len(st.Objects()) != 20 {
		t.Fatal("guard deleted objects")
	}
	sync(t, st, small, Options{AllowMassDelete: true})
	if len(st.Objects()) != 1 {
		t.Errorf("objects = %d, want 1", len(st.Objects()))
	}
	// A missing directory is an error, not an empty site.
	if _, err := Sync(context.Background(), st, filepath.Join(t.TempDir(), "public"), Options{}); err == nil {
		t.Fatal("synced a missing directory")
	}
}

func TestSyncRejectsSymlinks(t *testing.T) {
	dir := writeSite(t, map[string]string{"index.html": "x"})
	os.Symlink("/etc/passwd", filepath.Join(dir, "passwd"))
	if _, err := Sync(context.Background(), store.NewMem(), dir, Options{}); err == nil {
		t.Fatal("published a symlink")
	}
}

func TestMeta(t *testing.T) {
	cases := map[string][2]string{
		"index.html": {"text/html; charset=utf-8", "no-cache"},
		"index.xml":  {"application/xml", "no-cache"},
		"css/style.min.0123456789abcdef0123456789abcdef.css": {"text/css; charset=utf-8", "public, max-age=31536000, immutable"},
		"js/app.js":     {"text/javascript; charset=utf-8", "public, max-age=3600"},
		"images/x.webp": {"image/webp", "public, max-age=3600"},
		"fonts/a.woff2": {"font/woff2", "public, max-age=3600"},
		"blob":          {"application/octet-stream", "public, max-age=3600"},
	}
	for key, want := range cases {
		m := Meta(key)
		if m.ContentType != want[0] || m.CacheControl != want[1] {
			t.Errorf("Meta(%q) = %+v, want %v", key, m, want)
		}
	}
}

func TestDirStoreSync(t *testing.T) {
	// The directory store is what --dir uses; check it round-trips.
	target := store.Dir{Root: filepath.Join(t.TempDir(), "bucket")}
	dir := writeSite(t, map[string]string{"index.html": "x", "a/b.css": "y"})
	sync(t, target, dir, Options{})
	res := sync(t, target, dir, Options{})
	if len(res.Uploaded) != 0 || res.Unchanged != 2 {
		t.Errorf("second sync = %+v", res)
	}
}
