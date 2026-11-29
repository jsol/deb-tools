package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestDir(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	d := Dir{Root: filepath.Join(root, "repo")}
	if _, err := d.Get(ctx, "dists/stable/Release"); !errors.Is(err, ErrNotExist) {
		t.Fatalf("Get missing = %v", err)
	}
	if err := d.Put(ctx, "dists/stable/Release", []byte("x"), Meta{}); err != nil {
		t.Fatal(err)
	}
	if got, err := d.Get(ctx, "dists/stable/Release"); err != nil || string(got) != "x" {
		t.Fatalf("Get = %q, %v", got, err)
	}
	// Keys cannot escape the root.
	if err := d.Put(ctx, "../../escape", []byte("y"), Meta{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "escape")); err == nil {
		t.Fatal("Put wrote outside the root")
	}
	if _, err := os.Stat(filepath.Join(root, "repo", "escape")); err != nil {
		t.Fatalf("cleaned key not stored under root: %v", err)
	}
}

func TestMem(t *testing.T) {
	ctx := context.Background()
	m := NewMem()
	if _, err := m.Get(ctx, "k"); !errors.Is(err, ErrNotExist) {
		t.Fatal(err)
	}
	m.Put(ctx, "k", []byte("v"), Meta{CacheControl: "no-cache"})
	got, _ := m.Get(ctx, "k")
	got[0] = 'x' // callers cannot modify stored data
	if again, _ := m.Get(ctx, "k"); string(again) != "v" || m.Meta("k").CacheControl != "no-cache" {
		t.Fatal("Mem does not copy data or keep metadata")
	}
}
