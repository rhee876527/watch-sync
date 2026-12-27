package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func snapshotDir(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	snap := make(map[string][]byte, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		snap[entry.Name()] = b
	}
	return snap
}

func assertSameDir(t *testing.T, dir string, want map[string][]byte) {
	t.Helper()
	got := snapshotDir(t, dir)
	if len(got) != len(want) {
		t.Fatalf("directory entries changed: got %d, want %d", len(got), len(want))
	}
	for name, wantBytes := range want {
		gotBytes, ok := got[name]
		if !ok {
			t.Fatalf("file %q disappeared", name)
		}
		if !bytes.Equal(gotBytes, wantBytes) {
			t.Fatalf("file %q was modified", name)
		}
	}
}

func TestDevServerIgnoresAndDoesNotModifyConfiguredDatabase(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "real.db")

	realStore, err := OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := realStore.SetSetting("token", "real-token"); err != nil {
		t.Fatal(err)
	}
	if err := realStore.SetSetting("sentinel", "keep"); err != nil {
		t.Fatal(err)
	}
	if err := realStore.Close(); err != nil {
		t.Fatal(err)
	}
	before := snapshotDir(t, dir)

	sv, devStore, err := prepareServer(dbPath, true)
	if err != nil {
		t.Fatal(err)
	}
	if sv.token != "" {
		t.Fatalf("dev server loaded real auth token %q", sv.token)
	}
	if _, ok, err := devStore.GetSetting("sentinel"); err != nil || ok {
		t.Fatalf("dev store read real setting: ok=%v err=%v", ok, err)
	}

	// Exercise writes through both the server's store and a demo service.
	if err := devStore.SetSetting("dev-only", "scratch"); err != nil {
		t.Fatal(err)
	}
	d := &demoService{name: "jellyfin", store: devStore, seed: seedJellyfin()}
	if _, err := d.Pull(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := devStore.GetSetting("_demo_jellyfin"); err != nil || !ok {
		t.Fatalf("demo state not written to in-memory store: ok=%v err=%v", ok, err)
	}
	if err := devStore.Close(); err != nil {
		t.Fatal(err)
	}

	assertSameDir(t, dir, before)

	// Non-dev mode must still open and read the configured database.
	realStore, err = openStore(dbPath, false)
	if err != nil {
		t.Fatal(err)
	}
	defer realStore.Close()
	val, ok, err := realStore.GetSetting("sentinel")
	if err != nil || !ok || !bytes.Contains(val, []byte("keep")) {
		t.Fatalf("non-dev store did not read configured database: ok=%v err=%v val=%s", ok, err, val)
	}
}

func TestDevServerDoesNotCreateConfiguredDatabase(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "missing.db")

	sv, devStore, err := prepareServer(dbPath, true)
	if err != nil {
		t.Fatal(err)
	}
	if sv == nil {
		t.Fatal("nil server")
	}
	if err := devStore.SetSetting("dev-only", "scratch"); err != nil {
		t.Fatal(err)
	}
	if err := devStore.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(dbPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("configured database was created in dev mode: err=%v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil {
		t.Fatal(err)
	} else if len(entries) != 0 {
		t.Fatalf("dev mode created files: %v", entries)
	}
}
