package fsutil

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// PIDFileName is the file inside the base that names the lock holder.
const PIDFileName = ".pid"

// ErrBaseReplaced reports that the directory at the base path is no longer
// the one the lock was taken on: it was removed or re-created.
var ErrBaseReplaced = errors.New("base directory was removed or replaced")

// LockedError reports that another process holds the lock on the base.
type LockedError struct {
	Base string
	// PID is the holder read from the .pid file, or 0 when the file is
	// missing or unreadable. flock itself does not name the owner.
	PID int
}

func (e *LockedError) Error() string {
	if e.PID == 0 {
		return fmt.Sprintf("base directory %s is in use by another process", e.Base)
	}
	return fmt.Sprintf("base directory %s is in use by process %d", e.Base, e.PID)
}

// Lock is an exclusive advisory lock on the base directory. The kernel drops
// it when the process exits, however it exits.
type Lock struct {
	base string
	dir  *os.File
	id   FileID
}

// Acquire locks the base directory without blocking and records the current
// PID in the .pid file. It returns a *LockedError when another process holds
// the lock.
func Acquire(base string) (*Lock, error) {
	dir, err := os.OpenFile(base, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("opening base directory: %w", err)
	}
	lock, err := lockDir(base, dir)
	if err != nil {
		return nil, errors.Join(err, dir.Close())
	}
	return lock, nil
}

func lockDir(base string, dir *os.File) (*Lock, error) {
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, &LockedError{Base: base, PID: readPID(base)}
		}
		return nil, fmt.Errorf("locking base directory: %w", err)
	}
	info, err := dir.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspecting base directory: %w", err)
	}
	id, err := IDOf(info)
	if err != nil {
		return nil, fmt.Errorf("inspecting base directory: %w", err)
	}
	lock := &Lock{base: base, dir: dir, id: id}
	if err := lock.writePID(); err != nil {
		return nil, err
	}
	return lock, nil
}

// PIDFile returns the path of the .pid file.
func (l *Lock) PIDFile() string {
	return filepath.Join(l.base, PIDFileName)
}

// Check verifies that the locked directory is still the one at the base path
// and restores the .pid file if it went missing. It returns ErrBaseReplaced
// when the base was removed or re-created: the lock then guards a directory
// nobody can reach, and the caller has to acquire a new one.
func (l *Lock) Check() error {
	id, err := LstatID(l.base)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s: %w", l.base, ErrBaseReplaced)
	}
	if err != nil {
		return fmt.Errorf("inspecting base directory: %w", err)
	}
	if id != l.id {
		return fmt.Errorf("%s: %w", l.base, ErrBaseReplaced)
	}
	_, err = os.Lstat(l.PIDFile())
	if errors.Is(err, fs.ErrNotExist) {
		return l.writePID()
	}
	if err != nil {
		return fmt.Errorf("inspecting pid file: %w", err)
	}
	return nil
}

// Release drops the lock. The .pid file is left in place: removing it could
// delete the file of a process that took the lock in the meantime.
func (l *Lock) Release() error {
	if err := l.dir.Close(); err != nil {
		return fmt.Errorf("releasing base directory lock: %w", err)
	}
	return nil
}

func (l *Lock) writePID() error {
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC | syscall.O_NOFOLLOW
	file, err := os.OpenFile(l.PIDFile(), flags, 0o600)
	if err != nil {
		return fmt.Errorf("writing pid file: %w", err)
	}
	_, err = file.WriteString(strconv.Itoa(os.Getpid()) + "\n")
	if err := errors.Join(err, file.Close()); err != nil {
		return fmt.Errorf("writing pid file: %w", err)
	}
	return nil
}

// readPID returns the PID stored in the base, or 0 when it cannot be read.
// The value only decorates an error message, so a failure is not reported.
func readPID(base string) int {
	data, err := os.ReadFile(filepath.Join(base, PIDFileName))
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}
