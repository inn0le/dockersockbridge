package fsutil

import (
	"errors"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"testing"
)

func acquire(t *testing.T, base string) *Lock {
	t.Helper()
	lock, err := Acquire(base)
	if err != nil {
		t.Fatalf("Acquire(): %v", err)
	}
	t.Cleanup(func() {
		// A test may already have released the lock; closing twice is harmless.
		if err := lock.Release(); err != nil && !errors.Is(err, fs.ErrClosed) {
			t.Errorf("Release(): %v", err)
		}
	})
	return lock
}

func TestAcquireWritesPID(t *testing.T) {
	base := tempDir(t)
	lock := acquire(t, base)

	data, err := os.ReadFile(lock.PIDFile())
	if err != nil {
		t.Fatalf("reading pid file: %v", err)
	}
	if got, want := strings.TrimSpace(string(data)), strconv.Itoa(os.Getpid()); got != want {
		t.Errorf("pid file contains %q, want %q", got, want)
	}
	if got := mode(t, lock.PIDFile()); got != 0o600 {
		t.Errorf("pid file has mode %04o, want 0600", got)
	}
}

func TestAcquireTwice(t *testing.T) {
	base := tempDir(t)
	first := acquire(t, base)

	second, err := Acquire(base)
	if second != nil {
		t.Fatal("the second Acquire() returned a lock")
	}
	var locked *LockedError
	if !errors.As(err, &locked) {
		t.Fatalf("the second Acquire() = %v, want *LockedError", err)
	}
	if locked.PID != os.Getpid() {
		t.Errorf("LockedError.PID = %d, want %d", locked.PID, os.Getpid())
	}

	if err := first.Release(); err != nil {
		t.Fatalf("Release(): %v", err)
	}
	acquire(t, base)
}

func TestAcquireRejectsSymlink(t *testing.T) {
	dir := tempDir(t)
	link := dir + "/link"
	if err := os.Symlink(tempDir(t), link); err != nil {
		t.Fatal(err)
	}
	if lock, err := Acquire(link); err == nil {
		t.Errorf("Acquire() on a symlink succeeded: %v", lock.Release())
	}
}

func TestCheckRestoresPID(t *testing.T) {
	base := tempDir(t)
	lock := acquire(t, base)

	if err := os.Remove(lock.PIDFile()); err != nil {
		t.Fatal(err)
	}
	if err := lock.Check(); err != nil {
		t.Fatalf("Check(): %v", err)
	}
	if _, err := os.Lstat(lock.PIDFile()); err != nil {
		t.Errorf("the pid file was not restored: %v", err)
	}
}

func TestCheckDetectsReplacedBase(t *testing.T) {
	t.Run("removed", func(t *testing.T) {
		base := tempDir(t) + "/base"
		if err := CheckBase(base); err != nil {
			t.Fatal(err)
		}
		lock := acquire(t, base)
		if err := os.RemoveAll(base); err != nil {
			t.Fatal(err)
		}
		if err := lock.Check(); !errors.Is(err, ErrBaseReplaced) {
			t.Errorf("Check() = %v, want ErrBaseReplaced", err)
		}
	})
	t.Run("re-created", func(t *testing.T) {
		parent := tempDir(t)
		base := parent + "/base"
		if err := CheckBase(base); err != nil {
			t.Fatal(err)
		}
		lock := acquire(t, base)
		// Rename instead of remove: the old inode stays allocated, so the
		// new directory is guaranteed to get a different one.
		if err := os.Rename(base, parent+"/old"); err != nil {
			t.Fatal(err)
		}
		if err := CheckBase(base); err != nil {
			t.Fatal(err)
		}
		if err := lock.Check(); !errors.Is(err, ErrBaseReplaced) {
			t.Errorf("Check() = %v, want ErrBaseReplaced", err)
		}
		// The stale lock must not stop a new one on the new directory.
		acquire(t, base)
	})
}
