package fsutil

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// tempDir returns a short temporary directory. t.TempDir() is too long for
// socket paths, which are limited to 103 bytes.
func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sb")
	if err != nil {
		t.Fatalf("creating temp dir: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("removing temp dir: %v", err)
		}
	})
	return dir
}

// staleSocket leaves a socket file nobody listens on at path.
func staleSocket(t *testing.T, path string) {
	t.Helper()
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatalf("binding socket: %v", err)
	}
	ln.SetUnlinkOnClose(false)
	if err := ln.Close(); err != nil {
		t.Fatalf("closing listener: %v", err)
	}
}

func mode(t *testing.T, path string) fs.FileMode {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	return info.Mode().Perm()
}

func TestCheckBaseCreates(t *testing.T) {
	base := filepath.Join(tempDir(t), "base")
	if err := CheckBase(base); err != nil {
		t.Fatalf("CheckBase() on a missing directory: %v", err)
	}
	if got := mode(t, base); got != 0o700 {
		t.Errorf("created base has mode %04o, want 0700", got)
	}
	if err := CheckBase(base); err != nil {
		t.Errorf("CheckBase() on an existing directory: %v", err)
	}
}

func TestCheckBaseRejects(t *testing.T) {
	t.Run("symlink", func(t *testing.T) {
		dir := tempDir(t)
		target := filepath.Join(dir, "target")
		if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatal(err)
		}
		base := filepath.Join(dir, "base")
		if err := os.Symlink(target, base); err != nil {
			t.Fatal(err)
		}
		if err := CheckBase(base); !errors.Is(err, ErrSymlink) {
			t.Errorf("CheckBase() = %v, want ErrSymlink", err)
		}
	})
	t.Run("group writable", func(t *testing.T) {
		base := filepath.Join(tempDir(t), "base")
		if err := os.Mkdir(base, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(base, 0o770); err != nil {
			t.Fatal(err)
		}
		err := CheckBase(base)
		if err == nil || !strings.Contains(err.Error(), "write access") {
			t.Errorf("CheckBase() = %v, want a write access error", err)
		}
	})
	t.Run("world writable", func(t *testing.T) {
		base := filepath.Join(tempDir(t), "base")
		if err := os.Mkdir(base, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(base, 0o702); err != nil {
			t.Fatal(err)
		}
		if err := CheckBase(base); err == nil {
			t.Error("CheckBase() = nil, want an error")
		}
	})
	t.Run("regular file", func(t *testing.T) {
		base := filepath.Join(tempDir(t), "base")
		if err := os.WriteFile(base, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := CheckBase(base); err == nil {
			t.Error("CheckBase() = nil, want an error")
		}
	})
	t.Run("missing parent", func(t *testing.T) {
		base := filepath.Join(tempDir(t), "missing", "base")
		if err := CheckBase(base); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("CheckBase() = %v, want fs.ErrNotExist", err)
		}
	})
}

func TestMkdirAll(t *testing.T) {
	base := tempDir(t)
	if err := MkdirAll(base, "shop/postgres"); err != nil {
		t.Fatalf("MkdirAll(): %v", err)
	}
	for _, rel := range []string{"shop", "shop/postgres"} {
		if got := mode(t, filepath.Join(base, rel)); got != 0o700 {
			t.Errorf("%s has mode %04o, want 0700", rel, got)
		}
	}
	if err := MkdirAll(base, "shop/postgres"); err != nil {
		t.Errorf("MkdirAll() on existing directories: %v", err)
	}
	if err := MkdirAll(base, "."); err != nil {
		t.Errorf("MkdirAll() with nothing to create: %v", err)
	}
}

func TestMkdirAllRejects(t *testing.T) {
	t.Run("symlink in the middle", func(t *testing.T) {
		base := tempDir(t)
		outside := tempDir(t)
		if err := os.Symlink(outside, filepath.Join(base, "shop")); err != nil {
			t.Fatal(err)
		}
		if err := MkdirAll(base, "shop/postgres"); !errors.Is(err, ErrSymlink) {
			t.Errorf("MkdirAll() = %v, want ErrSymlink", err)
		}
		if _, err := os.Lstat(filepath.Join(outside, "postgres")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a directory was created through the symlink: %v", err)
		}
	})
	t.Run("existing directory writable by others", func(t *testing.T) {
		base := tempDir(t)
		shared := filepath.Join(base, "shop")
		if err := os.Mkdir(shared, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(shared, 0o777); err != nil {
			t.Fatal(err)
		}
		err := MkdirAll(base, "shop/postgres")
		if err == nil || !strings.Contains(err.Error(), "write access") {
			t.Errorf("MkdirAll() = %v, want a write access error", err)
		}
	})
	t.Run("path out of the base", func(t *testing.T) {
		parent := tempDir(t)
		base := filepath.Join(parent, "base")
		if err := os.Mkdir(base, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, rel := range []string{"../escape", "a/../../escape", "/escape"} {
			if err := MkdirAll(base, rel); !errors.Is(err, ErrOutsideBase) {
				t.Errorf("MkdirAll(%q) = %v, want ErrOutsideBase", rel, err)
			}
		}
		if _, err := os.Lstat(filepath.Join(parent, "escape")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a directory was created outside the base: %v", err)
		}
	})
	t.Run("file in the middle", func(t *testing.T) {
		base := tempDir(t)
		if err := os.WriteFile(filepath.Join(base, "shop"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := MkdirAll(base, "shop/postgres"); err == nil {
			t.Error("MkdirAll() = nil, want an error")
		}
	})
}

func TestSocketPath(t *testing.T) {
	base := "/tmp/dockersockbridge"
	fits := strings.Repeat("a", MaxSocketPath-len(base)-1)

	got, err := SocketPath(base, fits)
	if err != nil {
		t.Fatalf("SocketPath() with a %d-byte result: %v", MaxSocketPath, err)
	}
	if len(got) != MaxSocketPath {
		t.Fatalf("len(SocketPath()) = %d, want %d", len(got), MaxSocketPath)
	}
	if _, err := SocketPath(base, fits+"a"); !errors.Is(err, ErrPathTooLong) {
		t.Errorf("SocketPath() with a %d-byte result = %v, want ErrPathTooLong", MaxSocketPath+1, err)
	}
	for _, rel := range []string{"../x.sock", "a/../../x.sock", "/x.sock", ""} {
		if got, err := SocketPath(base, rel); !errors.Is(err, ErrOutsideBase) || got != "" {
			t.Errorf("SocketPath(%q) = %q, %v; want ErrOutsideBase", rel, got, err)
		}
	}
}

func TestRemoveStaleSocket(t *testing.T) {
	nobody := func(FileID) bool { return false }

	t.Run("missing file", func(t *testing.T) {
		if err := RemoveStaleSocket(filepath.Join(tempDir(t), "x.sock"), nobody); err != nil {
			t.Errorf("RemoveStaleSocket() = %v, want nil", err)
		}
	})
	t.Run("stale socket", func(t *testing.T) {
		path := filepath.Join(tempDir(t), "x.sock")
		staleSocket(t, path)
		if err := RemoveStaleSocket(path, nobody); err != nil {
			t.Fatalf("RemoveStaleSocket() = %v, want nil", err)
		}
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the stale socket is still there: %v", err)
		}
	})
	t.Run("regular file", func(t *testing.T) {
		path := filepath.Join(tempDir(t), "x.sock")
		if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := RemoveStaleSocket(path, nobody); !errors.Is(err, ErrNotSocket) {
			t.Errorf("RemoveStaleSocket() = %v, want ErrNotSocket", err)
		}
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("the regular file was removed: %v", err)
		}
	})
	t.Run("directory", func(t *testing.T) {
		path := filepath.Join(tempDir(t), "x.sock")
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := RemoveStaleSocket(path, nobody); !errors.Is(err, ErrNotSocket) {
			t.Errorf("RemoveStaleSocket() = %v, want ErrNotSocket", err)
		}
	})
	t.Run("live socket", func(t *testing.T) {
		path := filepath.Join(tempDir(t), "x.sock")
		staleSocket(t, path)
		want, err := LstatID(path)
		if err != nil {
			t.Fatal(err)
		}
		live := func(id FileID) bool { return id == want }
		if err := RemoveStaleSocket(path, live); !errors.Is(err, ErrLiveSocket) {
			t.Errorf("RemoveStaleSocket() = %v, want ErrLiveSocket", err)
		}
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("the live socket was removed: %v", err)
		}
	})
}

func TestTouch(t *testing.T) {
	dir := tempDir(t)
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	for _, path := range []string{dir, file} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}

	if err := Touch([]string{dir, file, filepath.Join(dir, "missing")}); err != nil {
		t.Fatalf("Touch() = %v, want nil", err)
	}
	for _, path := range []string{dir, file} {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if age := time.Since(info.ModTime()); age > time.Minute {
			t.Errorf("%s was modified %v ago, want just now", path, age)
		}
	}
}
