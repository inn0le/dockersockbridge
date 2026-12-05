// Package fsutil holds the filesystem rules of the bridge: the base directory
// checks, symlink-free directory creation, stale socket removal and the
// single-instance lock.
//
// Every function here touches only the local filesystem and returns quickly,
// so none of them takes a context.
package fsutil

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// MaxSocketPath is the longest socket path bind accepts on macOS: sun_path is
// 104 bytes including the terminating NUL.
const MaxSocketPath = 103

const (
	dirMode = 0o700
	// insecureBits are the group and other write bits. With either set
	// somebody else could replace sockets inside the base.
	insecureBits = 0o022
)

var (
	// ErrPathTooLong reports a socket path over MaxSocketPath bytes.
	ErrPathTooLong = errors.New("socket path is too long")
	// ErrNotSocket reports that something other than a socket occupies a
	// socket path. The bridge never deletes such files.
	ErrNotSocket = errors.New("path exists and is not a socket")
	// ErrLiveSocket reports that the file at a socket path belongs to a
	// bridge that is still accepting connections.
	ErrLiveSocket = errors.New("socket file belongs to a live bridge")
	// ErrSymlink reports a symbolic link where a real directory is required.
	ErrSymlink = errors.New("path is a symbolic link")
	// ErrOutsideBase reports a relative path that is absolute or climbs out
	// of the base directory.
	ErrOutsideBase = errors.New("path leaves the base directory")
)

// FileID identifies a file by device and inode. Paths can be spelled in many
// ways (case-insensitive volumes) and files can be replaced under the same
// name; the pair cannot.
type FileID struct {
	Dev uint64
	Ino uint64
}

// IDOf extracts the FileID from file information returned by os.Lstat,
// os.Stat or (*os.File).Stat.
func IDOf(info fs.FileInfo) (FileID, error) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return FileID{}, fmt.Errorf("no device and inode for %s", info.Name())
	}
	//nolint:unconvert // the field types differ between platforms
	return FileID{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}, nil
}

// LstatID returns the FileID of path without following a final symlink.
func LstatID(path string) (FileID, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return FileID{}, err
	}
	return IDOf(info)
}

// CheckBase makes sure the base directory exists and is safe to put sockets
// in: a real directory owned by the current user that group and others cannot
// write to. It creates the directory when it is missing; the parent must
// exist.
//
// The base is deliberately never passed through filepath.EvalSymlinks: the
// sun_path limit applies to the literal string given to bind.
func CheckBase(base string) error {
	err := os.Mkdir(base, dirMode)
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("creating base directory: %w", err)
	}
	info, err := os.Lstat(base)
	if err != nil {
		return fmt.Errorf("inspecting base directory: %w", err)
	}
	if err := checkDir(base, info); err != nil {
		return fmt.Errorf("base directory: %w", err)
	}
	return nil
}

// checkDir applies the rules for every directory on the way to a socket: a
// real directory, owned by the current user, that nobody else can write to.
// Anything weaker would let another local user swap a path component for a
// symlink between the check and the bind.
func checkDir(path string, info fs.FileInfo) error {
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%s: %w", path, ErrSymlink)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s exists and is not a directory", path)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("directory %s: cannot read the owner", path)
	}
	if uid := os.Getuid(); int(st.Uid) != uid {
		return fmt.Errorf("directory %s is owned by uid %d, not by the current user (uid %d)", path, st.Uid, uid)
	}
	if perm := info.Mode().Perm(); perm&insecureBits != 0 {
		return fmt.Errorf("directory %s has mode %04o: group and others must not have write access", path, perm)
	}
	return nil
}

// MkdirAll creates the directory relDir below base one component at a time
// with mode 0700. It refuses to walk through a symlink: a link inside the
// base could redirect a socket outside of it. Directories that already exist
// must pass the same ownership and permission rules as the base.
func MkdirAll(base, relDir string) error {
	if !filepath.IsLocal(relDir) {
		return fmt.Errorf("%s: %w", relDir, ErrOutsideBase)
	}
	relDir = filepath.Clean(relDir)
	if relDir == "." {
		return nil
	}
	current := base
	for name := range strings.SplitSeq(relDir, string(filepath.Separator)) {
		current = filepath.Join(current, name)
		err := os.Mkdir(current, dirMode)
		if err == nil {
			continue
		}
		if !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("creating directory: %w", err)
		}
		info, err := os.Lstat(current)
		if err != nil {
			return fmt.Errorf("inspecting directory: %w", err)
		}
		if err := checkDir(current, info); err != nil {
			return err
		}
	}
	return nil
}

// SocketPath joins base and rel and enforces the sun_path limit. A rel that
// would leave the base is rejected here as well, so that the rule does not
// rest on the label parser alone.
func SocketPath(base, rel string) (string, error) {
	if !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%s: %w", rel, ErrOutsideBase)
	}
	full := filepath.Join(base, rel)
	if len(full) > MaxSocketPath {
		return "", fmt.Errorf("%s is %d bytes, the limit is %d: %w", full, len(full), MaxSocketPath, ErrPathTooLong)
	}
	return full, nil
}

// RemoveStaleSocket clears path for a new bind. It removes the file only when
// it is a socket and live does not claim it: a socket left behind by a crash
// or by a retired bridge is safe to delete, a regular file or the socket of a
// working bridge is not. A missing file is not an error.
func RemoveStaleSocket(path string, live func(FileID) bool) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspecting socket path: %w", err)
	}
	if info.Mode()&fs.ModeSocket == 0 {
		return fmt.Errorf("%s: %w", path, ErrNotSocket)
	}
	id, err := IDOf(info)
	if err != nil {
		return fmt.Errorf("inspecting socket path: %w", err)
	}
	if live(id) {
		return fmt.Errorf("%s: %w", path, ErrLiveSocket)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("removing stale socket: %w", err)
	}
	return nil
}

// Touch sets the access and modification times of every path to now. macOS
// cleans /tmp every night: regular files whose access, modification and
// status-change times are all more than three days old, and empty directories
// not modified for that long. Sockets are never picked, so what the refresh
// protects is the .pid file and a directory that happens to be empty. Paths
// that no longer exist are skipped: restoring them is the caller's job.
func Touch(paths []string) error {
	now := time.Now()
	var errs []error
	for _, path := range paths {
		if err := os.Chtimes(path, now, now); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
