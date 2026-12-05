package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// installBinary puts a new file at path the way an installer does: written
// elsewhere and renamed into place, so the path gets a new inode.
func installBinary(t *testing.T, path, content string) {
	t.Helper()
	staged := path + ".staged"
	if err := os.WriteFile(staged, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(staged, path); err != nil {
		t.Fatal(err)
	}
}

// rewriteBinary changes the contents of the file at path in place: same
// inode, and a modification time that is certain to differ.
func rewriteBinary(t *testing.T, path, content string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	later := info.ModTime().Add(time.Minute)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
}

func remove(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

// watcher runs waitForReplacement in the current synctest bubble.
type watcher struct {
	t      *testing.T
	cancel context.CancelFunc
	result chan bool
	logs   *bytes.Buffer
}

func watch(t *testing.T, path string) *watcher {
	t.Helper()
	original, err := inspectExecutable(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	w := &watcher{t: t, cancel: cancel, result: make(chan bool, 1), logs: &bytes.Buffer{}}
	logger := slog.New(slog.NewTextHandler(w.logs, nil))
	go func() {
		_, replaced := waitForReplacement(ctx, logger, path, original)
		w.result <- replaced
	}()
	synctest.Wait()
	return w
}

// after lets the given number of checks happen.
func (w *watcher) after(checks int) *watcher {
	time.Sleep(time.Duration(checks) * upgradeCheckInterval)
	synctest.Wait()
	return w
}

func (w *watcher) expectWaiting() {
	w.t.Helper()
	select {
	case replaced := <-w.result:
		w.t.Fatalf("waitForReplacement() returned %v, want it to keep waiting", replaced)
	default:
	}
}

func (w *watcher) expectResult(want bool) {
	w.t.Helper()
	select {
	case replaced := <-w.result:
		if replaced != want {
			w.t.Errorf("waitForReplacement() = %v, want %v", replaced, want)
		}
	default:
		w.t.Fatalf("waitForReplacement() is still waiting, want %v", want)
	}
}

// expectConfirmedAfterTwoChecks asserts the rule for a new version that is
// already in place: one sighting is not enough, the second one is.
func (w *watcher) expectConfirmedAfterTwoChecks() {
	w.t.Helper()
	w.after(1).expectWaiting()
	w.after(1).expectResult(true)
}

func (w *watcher) logged(substr string) int {
	return strings.Count(w.logs.String(), substr)
}

// bubble runs a test body with a v1 binary installed at a fresh path.
func bubble(t *testing.T, body func(t *testing.T, path string)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "bridge")
		installBinary(t, path, "v1")
		body(t, path)
	})
}

func TestWaitForReplacement(t *testing.T) {
	t.Run("unchanged file", func(t *testing.T) {
		bubble(t, func(t *testing.T, path string) {
			w := watch(t, path)
			w.after(10).expectWaiting()
			w.cancel()
			synctest.Wait()
			w.expectResult(false)
		})
	})
	t.Run("replaced by rename", func(t *testing.T) {
		bubble(t, func(t *testing.T, path string) {
			w := watch(t, path)
			w.after(3).expectWaiting()
			installBinary(t, path, "v2")
			w.expectConfirmedAfterTwoChecks()
		})
	})
	t.Run("rewritten in place with the same size", func(t *testing.T) {
		bubble(t, func(t *testing.T, path string) {
			w := watch(t, path)
			rewriteBinary(t, path, "v2")
			w.expectConfirmedAfterTwoChecks()
		})
	})
	t.Run("only the modification time changed", func(t *testing.T) {
		bubble(t, func(t *testing.T, path string) {
			w := watch(t, path)
			// What touch does, or a rebuild that finds nothing to do.
			later := time.Now().Add(time.Hour)
			if err := os.Chtimes(path, later, later); err != nil {
				t.Fatal(err)
			}
			w.after(5).expectWaiting()
		})
	})
	t.Run("same contents installed again", func(t *testing.T) {
		bubble(t, func(t *testing.T, path string) {
			w := watch(t, path)
			installBinary(t, path, "v1")
			w.after(5).expectWaiting()
		})
	})
	t.Run("target of a symlink replaced", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "real")
			installBinary(t, target, "v1")
			link := filepath.Join(dir, "bridge")
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			w := watch(t, link)

			// The link itself is not touched: only following it shows the
			// change.
			installBinary(t, target, "v2")
			w.expectConfirmedAfterTwoChecks()
		})
	})
	t.Run("symlink pointed at another version", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			installBinary(t, filepath.Join(dir, "v1"), "v1")
			installBinary(t, filepath.Join(dir, "v2"), "v2")
			link := filepath.Join(dir, "bridge")
			if err := os.Symlink(filepath.Join(dir, "v1"), link); err != nil {
				t.Fatal(err)
			}
			w := watch(t, link)

			// What a Homebrew upgrade does to the link in bin.
			remove(t, link)
			w.after(2).expectWaiting()
			if err := os.Symlink(filepath.Join(dir, "v2"), link); err != nil {
				t.Fatal(err)
			}
			w.expectConfirmedAfterTwoChecks()
		})
	})
	t.Run("symlink re-created to the same file", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "real")
			installBinary(t, target, "v1")
			link := filepath.Join(dir, "bridge")
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			w := watch(t, link)

			remove(t, link)
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			w.after(5).expectWaiting()
		})
	})
	t.Run("missing file is not a replacement and is reported once", func(t *testing.T) {
		bubble(t, func(t *testing.T, path string) {
			w := watch(t, path)
			remove(t, path)
			w.after(5).expectWaiting()
			if got := w.logged("cannot inspect the executable"); got != 1 {
				t.Errorf("the outage was logged %d times, want 1", got)
			}

			installBinary(t, path, "v2")
			w.expectConfirmedAfterTwoChecks()
			if got := w.logged("can be inspected again"); got != 1 {
				t.Errorf("the recovery was logged %d times, want 1", got)
			}
		})
	})
	t.Run("something that cannot be started is not a replacement", func(t *testing.T) {
		bubble(t, func(t *testing.T, path string) {
			w := watch(t, path)
			remove(t, path)
			if err := os.WriteFile(path, []byte("v2"), 0o644); err != nil {
				t.Fatal(err)
			}
			w.after(4).expectWaiting()

			remove(t, path)
			if err := os.Mkdir(path, 0o755); err != nil {
				t.Fatal(err)
			}
			w.after(4).expectWaiting()
		})
	})
	t.Run("file still being written", func(t *testing.T) {
		bubble(t, func(t *testing.T, path string) {
			w := watch(t, path)
			content := "v2"
			for range 4 {
				content += " more"
				rewriteBinary(t, path, content)
				w.after(1).expectWaiting()
			}
			w.after(1).expectResult(true)
		})
	})
	t.Run("sightings must be consecutive: the file disappears in between", func(t *testing.T) {
		bubble(t, func(t *testing.T, path string) {
			w := watch(t, path)
			installBinary(t, path, "v2")
			w.after(1).expectWaiting()
			remove(t, path)
			w.after(1).expectWaiting()

			// The same new version comes back: it has to be seen twice
			// again, the sighting before the gap does not count.
			installBinary(t, path, "v2")
			w.expectConfirmedAfterTwoChecks()
		})
	})
	t.Run("sightings must be consecutive: the old version returns in between", func(t *testing.T) {
		bubble(t, func(t *testing.T, path string) {
			w := watch(t, path)
			installBinary(t, path, "v2")
			w.after(1).expectWaiting()
			installBinary(t, path, "v1")
			w.after(1).expectWaiting()

			installBinary(t, path, "v2")
			w.expectConfirmedAfterTwoChecks()
		})
	})
}

func TestWatchExecutable(t *testing.T) {
	t.Run("cancels the context when the file is replaced", func(t *testing.T) {
		bubble(t, func(t *testing.T, path string) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))

			ctx, stop := watchExecutable(t.Context(), logger, path)
			defer stop()

			installBinary(t, path, "v2")
			time.Sleep(2 * upgradeCheckInterval)
			synctest.Wait()
			if ctx.Err() == nil {
				t.Fatal("the context is still alive after the executable was replaced")
			}
			if !strings.Contains(logs.String(), "the executable was replaced") {
				t.Errorf("the reason was not logged: %q", logs.String())
			}
		})
	})
	t.Run("stop ends the watcher", func(t *testing.T) {
		bubble(t, func(t *testing.T, path string) {
			logger := slog.New(slog.NewTextHandler(t.Output(), nil))

			// The parent context is never cancelled, so only stop can end
			// the goroutine. synctest waits for every goroutine of the
			// bubble: a watcher that stop left behind would keep the test
			// from finishing.
			ctx, stop := watchExecutable(context.Background(), logger, path)
			time.Sleep(5 * upgradeCheckInterval)
			synctest.Wait()
			if ctx.Err() != nil {
				t.Fatal("the context was cancelled although nothing changed")
			}
			stop()
			if ctx.Err() == nil {
				t.Error("stop left the context alive")
			}
		})
	})
	t.Run("unreadable executable disables the watch", func(t *testing.T) {
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		parent := t.Context()

		ctx, stop := watchExecutable(parent, logger, filepath.Join(t.TempDir(), "missing"))
		defer stop()
		if ctx != parent {
			t.Error("a new context was returned although nothing is being watched")
		}
		if !strings.Contains(logs.String(), "cannot watch the executable") {
			t.Errorf("the failure was not logged: %q", logs.String())
		}
	})
}

func TestRestartOnUpgradeWatchesTheRunningBinary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		parent := context.Background()

		ctx, stop := restartOnUpgrade(parent, logger)
		if ctx == parent {
			t.Fatalf("the test binary is not being watched: %s", logs.String())
		}
		time.Sleep(3 * upgradeCheckInterval)
		synctest.Wait()
		if ctx.Err() != nil {
			t.Errorf("the context was cancelled although the test binary did not change: %s", logs.String())
		}
		stop()
	})
}
