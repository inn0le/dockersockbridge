// Package reconcile keeps the Unix sockets on disk in line with what the
// running containers ask for.
package reconcile

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"path"
	"path/filepath"
	"slices"

	"github.com/inn0le/dockersockbridge/internal/docker"
	"github.com/inn0le/dockersockbridge/internal/fsutil"
	"github.com/inn0le/dockersockbridge/internal/proxy"
)

// ErrBaseLost reports that the base directory was removed or replaced and
// could not be taken back: it failed the safety checks or another process
// locked it first. The process cannot keep its sockets and should exit.
var ErrBaseLost = errors.New("base directory is lost")

// Report says what one Apply or Heal changed.
type Report struct {
	// Opened and Closed list socket paths relative to the base.
	Opened []string
	Closed []string
	// Problems is the complete current list, not only the new ones.
	Problems []Problem
}

// tracked is a bridge together with the claim it serves.
type tracked struct {
	bridge *proxy.Bridge
	claim  claim
}

// Reconciler owns every bridge of the process. It is not safe for concurrent
// use: one goroutine calls Apply, Heal and CloseAll.
type Reconciler struct {
	base   string
	lock   *fsutil.Lock
	logger *slog.Logger

	// desired holds the winning claims of the last snapshot in the order
	// they are applied; static holds its filesystem-independent problems.
	desired []claim
	static  []Problem
	// bridges are the bridges that accept connections, by relative path.
	bridges map[string]tracked
	// retired are bridges that were replaced while they still had
	// connections. They accept nothing new and go away when idle.
	retired []tracked
	// journal is the set of problems already written to the log.
	journal map[Problem]struct{}
	// names maps container IDs of the last snapshot to names, for the log.
	names map[string]string
}

// New creates a Reconciler for a base directory that passed fsutil.CheckBase
// and is locked by lock. The Reconciler takes over the lock.
func New(base string, lock *fsutil.Lock, logger *slog.Logger) *Reconciler {
	return &Reconciler{
		base:    base,
		lock:    lock,
		logger:  logger,
		bridges: make(map[string]tracked),
		journal: make(map[Problem]struct{}),
	}
}

// Apply makes the sockets match the snapshot. Problems with single labels or
// paths end up in the report and in the log, never in the error. The error is
// non-nil only when the base directory is lost (ErrBaseLost); the report is
// then empty.
func (r *Reconciler) Apply(ctx context.Context, snap docker.Snapshot) (Report, error) {
	var report Report
	if err := r.repair(&report); err != nil {
		return Report{}, err
	}
	r.desired, r.static = plan(snap)
	names := make(map[string]string, len(snap.Containers))
	for _, ctr := range snap.Containers {
		names[ctr.ID] = ctr.Name()
	}
	// The names of containers that just stopped stay known for this one
	// pass, so that "problem gone" can still say whose problem it was.
	departed := r.names
	r.names = maps.Clone(names)
	for id, name := range departed {
		if _, ok := r.names[id]; !ok {
			r.names[id] = name
		}
	}
	r.finish(ctx, &report, r.sync(ctx, &report))
	r.names = names
	return report, nil
}

// Heal repairs local damage without asking Docker: a deleted or re-created
// base, missing or replaced socket files, a dead accept loop, a path that
// could not be opened earlier. It also refreshes the modification time of
// everything the bridge keeps in the base, so that a cleaner of
// long-unmodified files in /tmp does not pick them.
//
// Like Apply, it returns a non-nil error only for ErrBaseLost.
func (r *Reconciler) Heal(ctx context.Context) (Report, error) {
	var report Report
	if err := r.repair(&report); err != nil {
		return Report{}, err
	}
	problems := r.sync(ctx, &report)
	r.touch()
	r.finish(ctx, &report, problems)
	return report, nil
}

// CloseAll closes every bridge, including retired ones with their
// connections, and forgets the desired state. The next Apply starts from
// scratch.
func (r *Reconciler) CloseAll() {
	for _, relPath := range slices.Sorted(maps.Keys(r.bridges)) {
		r.closeBridge(r.bridges[relPath])
	}
	for _, t := range r.retired {
		r.closeBridge(t)
	}
	clear(r.bridges)
	clear(r.journal)
	r.retired = nil
	r.desired = nil
	r.static = nil
}

// Close closes every bridge and releases the lock on the base.
func (r *Reconciler) Close() error {
	r.CloseAll()
	return r.lock.Release()
}

// repair brings the base and the existing bridges back to a state sync can
// build on.
func (r *Reconciler) repair(report *Report) error {
	if err := r.repairBase(report); err != nil {
		return err
	}
	for _, relPath := range slices.Sorted(maps.Keys(r.bridges)) {
		t := r.bridges[relPath]
		reason := r.damage(t)
		if reason == "" {
			continue
		}
		// The replacement is opened by sync. Connections of the old bridge
		// are left to finish: they are unaffected by what happened to the
		// socket file.
		r.logger.Warn("socket needs repair", "socket", relPath, "reason", reason)
		r.retire(relPath, t, report)
	}
	r.retired = slices.DeleteFunc(r.retired, func(t tracked) bool {
		select {
		case <-t.bridge.Done():
			r.closeBridge(t)
			return true
		default:
			return false
		}
	})
	return nil
}

func (r *Reconciler) repairBase(report *Report) error {
	err := r.lock.Check()
	if err == nil {
		return nil
	}
	if !errors.Is(err, fsutil.ErrBaseReplaced) {
		// The base is still ours; only the check itself or the .pid file
		// failed. That is worth a line but not a restart.
		r.logger.Warn("checking the base directory failed", "error", err)
		return nil
	}
	r.logger.Warn("base directory was removed or replaced, restoring it", "base", r.base)
	for _, relPath := range slices.Sorted(maps.Keys(r.bridges)) {
		r.retire(relPath, r.bridges[relPath], report)
	}
	if err := fsutil.CheckBase(r.base); err != nil {
		return fmt.Errorf("%w: %w", ErrBaseLost, err)
	}
	// The old lock sits on a directory that is no longer reachable by
	// path, so it protects nothing. A new one is needed on the new
	// directory.
	lock, err := fsutil.Acquire(r.base)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBaseLost, err)
	}
	stale := r.lock
	r.lock = lock
	if err := stale.Release(); err != nil {
		r.logger.Warn("releasing the lock on the old base directory failed", "error", err)
	}
	return nil
}

// damage returns why a bridge has to be replaced, or "" if it is fine.
func (r *Reconciler) damage(t tracked) string {
	if !t.bridge.Alive() {
		return "the bridge stopped accepting connections"
	}
	id, err := fsutil.LstatID(t.bridge.Path())
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "the socket file is missing"
	case err != nil:
		return "the socket file cannot be inspected: " + err.Error()
	case id != t.bridge.FileID():
		return "the socket file was replaced"
	}
	return ""
}

func (r *Reconciler) retire(relPath string, t tracked, report *Report) {
	t.bridge.Retire()
	r.retired = append(r.retired, t)
	delete(r.bridges, relPath)
	report.Closed = append(report.Closed, relPath)
}

// sync closes the bridges whose claim is gone and opens the missing ones. It
// returns the problems met while opening.
func (r *Reconciler) sync(ctx context.Context, report *Report) []Problem {
	wanted := make(map[string]claim, len(r.desired))
	for _, c := range r.desired {
		wanted[c.path] = c
	}
	keeps := func(t tracked) bool {
		c, ok := wanted[t.claim.path]
		return ok && c.owner() == t.claim.owner()
	}

	// Closing comes first: a path that changes hands must be free before
	// its new owner binds it.
	for _, relPath := range slices.Sorted(maps.Keys(r.bridges)) {
		t := r.bridges[relPath]
		if keeps(t) {
			continue
		}
		r.closeBridge(t)
		delete(r.bridges, relPath)
		report.Closed = append(report.Closed, relPath)
		r.logger.Info("socket closed", "socket", relPath, "container", t.claim.containerName)
	}
	// A retired bridge may keep its connections only while the container
	// port they lead to is still wanted.
	r.retired = slices.DeleteFunc(r.retired, func(t tracked) bool {
		if keeps(t) {
			return false
		}
		r.closeBridge(t)
		return true
	})

	var problems []Problem
	for _, c := range r.desired {
		if _, ok := r.bridges[c.path]; ok {
			continue
		}
		if err := r.open(ctx, c); err != nil {
			problems = append(problems, Problem{
				ContainerID: c.containerID, Label: c.label, Path: c.path, Kind: KindSocket, Detail: err.Error(),
			})
			continue
		}
		report.Opened = append(report.Opened, c.path)
		r.logger.Info("socket opened", "socket", c.path, "target", c.target, "container", c.containerName)
	}
	return problems
}

func (r *Reconciler) open(ctx context.Context, c claim) error {
	full, err := fsutil.SocketPath(r.base, c.path)
	if err != nil {
		return err
	}
	if err := fsutil.MkdirAll(r.base, path.Dir(c.path)); err != nil {
		return err
	}
	if err := fsutil.RemoveStaleSocket(full, r.live); err != nil {
		if errors.Is(err, fsutil.ErrLiveSocket) {
			return r.describeAlias(full)
		}
		return err
	}
	bridge, err := proxy.Listen(ctx, full, c.target, r.logger)
	if err != nil {
		return err
	}
	r.bridges[c.path] = tracked{bridge: bridge, claim: c}
	return nil
}

// live reports whether a socket file belongs to a bridge that accepts
// connections. Only such a file is protected from removal: the file of a
// retired bridge is exactly what a new bind has to replace.
func (r *Reconciler) live(id fsutil.FileID) bool {
	_, ok := r.liveOwner(id)
	return ok
}

func (r *Reconciler) liveOwner(id fsutil.FileID) (string, bool) {
	for relPath, t := range r.bridges {
		if t.bridge.FileID() == id && t.bridge.Alive() {
			return relPath, true
		}
	}
	return "", false
}

// describeAlias explains a path that turned out to be the socket of another
// path. Two labels can spell one file differently, for example by letter case
// on a case-insensitive volume; the strings differ but the inode gives it
// away.
func (r *Reconciler) describeAlias(full string) error {
	id, err := fsutil.LstatID(full)
	if err != nil {
		return fmt.Errorf("inspecting socket path: %w", err)
	}
	other, ok := r.liveOwner(id)
	if !ok {
		return fmt.Errorf("%s: %w", full, fsutil.ErrLiveSocket)
	}
	return fmt.Errorf("this path is the same file as %s, which is already served", other)
}

// touch refreshes the modification time of the base, the directories on the
// way to every wanted socket, the sockets and the .pid file.
func (r *Reconciler) touch() {
	paths := []string{r.base, r.lock.PIDFile()}
	seen := make(map[string]struct{})
	for _, c := range r.desired {
		for dir := path.Dir(c.path); dir != "."; dir = path.Dir(dir) {
			if _, ok := seen[dir]; ok {
				break
			}
			seen[dir] = struct{}{}
			paths = append(paths, filepath.Join(r.base, dir))
		}
	}
	for _, t := range r.bridges {
		paths = append(paths, t.bridge.Path())
	}
	if err := fsutil.Touch(paths); err != nil {
		r.logger.Warn("refreshing modification times failed", "error", err)
	}
}

// finish completes the report and writes the problems that appeared or went
// away since the last call to the log. An unchanged problem stays silent, so
// a broken label does not fill the log on every pass.
func (r *Reconciler) finish(ctx context.Context, report *Report, dynamic []Problem) {
	current := make(map[Problem]struct{}, len(r.static)+len(dynamic))
	for _, p := range r.static {
		current[p] = struct{}{}
	}
	for _, p := range dynamic {
		current[p] = struct{}{}
	}
	report.Problems = slices.SortedFunc(maps.Keys(current), compareProblems)

	for _, p := range report.Problems {
		if _, known := r.journal[p]; !known {
			r.logger.LogAttrs(ctx, slog.LevelWarn, problemMessage(p), r.problemAttrs(p)...)
		}
	}
	for _, p := range slices.SortedFunc(maps.Keys(r.journal), compareProblems) {
		if _, still := current[p]; !still {
			r.logger.LogAttrs(ctx, slog.LevelInfo, "problem gone", r.problemAttrs(p)...)
		}
	}
	r.journal = current
}

// problemMessage tells a missing socket from a warning about a container
// whose sockets do exist.
func problemMessage(p Problem) string {
	if p.Kind == KindContainer {
		return "container needs attention"
	}
	return "socket not available"
}

func (r *Reconciler) problemAttrs(p Problem) []slog.Attr {
	// Fall back to the ID for a container whose name is not known.
	name, ok := r.names[p.ContainerID]
	if !ok {
		name = p.ContainerID
	}
	attrs := []slog.Attr{slog.String("kind", string(p.Kind)), slog.String("container", name)}
	if p.Label != "" {
		attrs = append(attrs, slog.String("label", p.Label))
	}
	if p.Path != "" {
		attrs = append(attrs, slog.String("path", p.Path))
	}
	return append(attrs, slog.String("reason", p.Detail))
}

func (r *Reconciler) closeBridge(t tracked) {
	if err := t.bridge.Close(); err != nil {
		r.logger.Warn("closing socket failed", "socket", t.claim.path, "error", err)
	}
}
