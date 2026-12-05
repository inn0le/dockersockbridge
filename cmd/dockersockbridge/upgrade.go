package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/inn0le/dockersockbridge/internal/fsutil"
)

// upgradeCheckInterval is how often the process compares its executable with
// the one it was started from. A replacement has to be seen twice in a row,
// so an upgrade takes effect within two intervals.
const upgradeCheckInterval = 10 * time.Second

// fileStat is the cheap part of a program file's identity. It changes
// whenever the file may have changed: a new inode after a rename or after a
// symlink was pointed elsewhere, a new size or modification time after a
// rewrite in place.
type fileStat struct {
	file    fsutil.FileID
	size    int64
	modTime time.Time
}

func (s fileStat) same(other fileStat) bool {
	return s.file == other.file && s.size == other.size && s.modTime.Equal(other.modTime)
}

// executable identifies a program file by its contents. The checksum is what
// decides: a touch or a rebuild that produced the same bytes changes the
// metadata and is not a new version.
type executable struct {
	stat fileStat
	sum  [sha256.Size]byte
}

// short returns enough of the checksum to tell two builds apart in a log.
func (e executable) short() string {
	return hex.EncodeToString(e.sum[:6])
}

// statExecutable follows symlinks on purpose: after a Homebrew upgrade the
// stable link in $(brew --prefix)/bin is the same path leading to a new file.
// Anything that could not be started is an error, so that the process never
// gives way to a directory or a file without the executable bit.
func statExecutable(path string) (fileStat, error) {
	info, err := os.Stat(path)
	if err != nil {
		return fileStat{}, fmt.Errorf("inspecting executable: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return fileStat{}, fmt.Errorf("inspecting executable: %s is not an executable file", path)
	}
	id, err := fsutil.IDOf(info)
	if err != nil {
		return fileStat{}, fmt.Errorf("inspecting executable: %w", err)
	}
	return fileStat{file: id, size: info.Size(), modTime: info.ModTime()}, nil
}

func hashExecutable(path string) (sum [sha256.Size]byte, err error) {
	file, err := os.Open(path)
	if err != nil {
		return sum, fmt.Errorf("reading executable: %w", err)
	}
	hash := sha256.New()
	_, err = io.Copy(hash, file)
	if err := errors.Join(err, file.Close()); err != nil {
		return sum, fmt.Errorf("reading executable: %w", err)
	}
	return [sha256.Size]byte(hash.Sum(nil)), nil
}

func inspectExecutable(path string) (executable, error) {
	stat, err := statExecutable(path)
	if err != nil {
		return executable{}, err
	}
	sum, err := hashExecutable(path)
	if err != nil {
		return executable{}, err
	}
	return executable{stat: stat, sum: sum}, nil
}

// restartOnUpgrade returns a context that is cancelled when the program file
// of this process is replaced, which makes the process shut down cleanly.
// Under launchd that is a restart: the agent is started again at once, from
// the new file, for as long as the Docker socket exists. Without it an
// upgraded installation would keep running the old code until the next
// engine restart.
//
// The watcher goroutine lives until the returned stop function is called;
// stop waits for it.
func restartOnUpgrade(ctx context.Context, logger *slog.Logger) (context.Context, func()) {
	path, err := os.Executable()
	if err != nil {
		logger.Warn("cannot watch the executable for upgrades", "error", err)
		return ctx, func() {}
	}
	return watchExecutable(ctx, logger, path)
}

func watchExecutable(ctx context.Context, logger *slog.Logger, path string) (context.Context, func()) {
	// The file is read a moment after it was executed. A replacement that
	// lands in between is taken for the running version and goes unnoticed
	// until the file changes again; the window is the startup of the
	// process.
	original, err := inspectExecutable(path)
	if err != nil {
		logger.Warn("cannot watch the executable for upgrades", "error", err)
		return ctx, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		replacement, replaced := waitForReplacement(ctx, logger, path, original)
		if !replaced {
			return
		}
		logger.Info("the executable was replaced, exiting; under launchd the new version starts at once",
			"path", path, "running", original.short(), "installed", replacement.short())
		cancel()
	}()
	return ctx, func() {
		cancel()
		<-done
	}
}

// waitForReplacement blocks until the file at path holds different contents
// than original and returns it with true, or until ctx is done and returns
// false.
//
// A file that cannot be inspected is not a replacement: in the middle of an
// upgrade the path may briefly not exist. New contents count only once two
// consecutive checks saw the same ones, so that a binary that is still being
// written is not started half-finished.
func waitForReplacement(ctx context.Context, logger *slog.Logger, path string, original executable) (executable, bool) {
	ticker := time.NewTicker(upgradeCheckInterval)
	defer ticker.Stop()

	var (
		// known is the latest metadata seen with the original contents.
		// While the file still looks like that, it is not read again.
		known     = original.stat
		candidate executable
		pending   bool
		failing   bool
	)
	for {
		select {
		case <-ctx.Done():
			return executable{}, false
		case <-ticker.C:
		}
		current, err := recheck(path, known, original)
		if err != nil {
			// Reported once per outage, not on every check.
			if !failing {
				logger.Warn("cannot inspect the executable, not watching for upgrades until it is back",
					"path", path, "error", err)
			}
			failing, pending = true, false
			continue
		}
		if failing {
			logger.Info("the executable can be inspected again", "path", path)
			failing = false
		}
		switch {
		case current.sum == original.sum:
			known, pending = current.stat, false
		case pending && current.sum == candidate.sum:
			return current, true
		default:
			candidate, pending = current, true
		}
	}
}

// recheck inspects the file again. It reads the contents only when the
// metadata no longer matches what the original contents were last seen with.
func recheck(path string, known fileStat, original executable) (executable, error) {
	stat, err := statExecutable(path)
	if err != nil {
		return executable{}, err
	}
	if stat.same(known) {
		return executable{stat: stat, sum: original.sum}, nil
	}
	sum, err := hashExecutable(path)
	if err != nil {
		return executable{}, err
	}
	return executable{stat: stat, sum: sum}, nil
}
