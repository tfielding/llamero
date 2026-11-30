package atomicfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHashedPath(t *testing.T) {
	dir := t.TempDir()
	p1 := HashedPath(dir, "+15550000001")
	p2 := HashedPath(dir, "+15550000002")
	if p1 == p2 {
		t.Error("different ids got the same path")
	}
	if !strings.HasSuffix(p1, ".json") {
		t.Errorf("path: %s", p1)
	}
	if strings.Contains(filepath.Base(p1), "555") {
		t.Errorf("path leaks the id: %s", p1)
	}
	if HashedPath(dir, "+15550000001") != p1 {
		t.Error("same id got different paths")
	}
	if filepath.Dir(p1) != dir {
		t.Errorf("path: %s", p1)
	}
}

func TestWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file.json")
	if err := Write(path, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello" {
		t.Errorf("got %q", got)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("perms: %o", fi.Mode().Perm())
	}
	// The temp file is gone.
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("temp file left: %v", err)
	}
	// Overwriting replaces the file, leaving one file.
	if err := Write(path, []byte("world"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, _ = os.ReadFile(path)
	if string(got) != "world" {
		t.Errorf("got %q", got)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("files: %v", entries)
	}
}

func TestWriteErrors(t *testing.T) {
	t.Run("missing directory", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "missing", "file.json")
		if err := Write(path, []byte("x"), 0o600); err == nil {
			t.Fatal("no error")
		}
	})

	t.Run("can't create the temp file", func(t *testing.T) {
		// The original is untouched, and a directory in the temp file's place isn't removed.
		dir := t.TempDir()
		path := filepath.Join(dir, "file.json")
		if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path+".tmp", 0o700); err != nil {
			t.Fatal(err)
		}
		if err := Write(path, []byte("new"), 0o600); err == nil {
			t.Fatal("no error")
		}
		if got, _ := os.ReadFile(path); string(got) != "old" {
			t.Errorf("original changed: %q", got)
		}
		if fi, err := os.Stat(path + ".tmp"); err != nil || !fi.IsDir() {
			t.Errorf("directory in the temp file's place: %v", err)
		}
	})

	t.Run("rename fails", func(t *testing.T) {
		// A non-empty directory at path can't be replaced: the error is returned, the directory
		// is left alone, and the temp file is cleaned up.
		dir := t.TempDir()
		path := filepath.Join(dir, "file.json")
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "keep"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := Write(path, []byte("new"), 0o600); err == nil {
			t.Fatal("no error")
		}
		if _, err := os.Stat(filepath.Join(path, "keep")); err != nil {
			t.Errorf("directory at path changed: %v", err)
		}
		if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
			t.Errorf("temp file left: %v", err)
		}
	})

	t.Run("a stale temp file is replaced", func(t *testing.T) {
		// A temp file left by a crash mid-write doesn't end up in the result.
		dir := t.TempDir()
		path := filepath.Join(dir, "file.json")
		if err := os.WriteFile(path+".tmp", []byte("stale and longer"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := Write(path, []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(path); string(got) != "new" {
			t.Errorf("got %q", got)
		}
		if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
			t.Errorf("temp file left: %v", err)
		}
	})
}

func TestRemoveError(t *testing.T) {
	// Errors other than a missing file are returned: here, a non-empty directory.
	path := filepath.Join(t.TempDir(), "dir")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Remove(path); err == nil {
		t.Error("no error")
	}
}

func TestSyncDirMissing(t *testing.T) {
	if err := syncDir(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("no error")
	}
}

func TestRemove(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file.json")
	if err := Write(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("file left: %v", err)
	}
	// A missing file is not an error.
	if err := Remove(path); err != nil {
		t.Errorf("missing file: %v", err)
	}
}
