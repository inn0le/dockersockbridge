package reconcile

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inn0le/dockersockbridge/internal/docker"
	"github.com/inn0le/dockersockbridge/internal/fsutil"
)

const testTimeout = 5 * time.Second

func sortProblems(problems []Problem) {
	slices.SortFunc(problems, compareProblems)
}

// logBuffer collects log output so that tests can count lines.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) count(substr string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Count(b.buf.String(), substr)
}

type env struct {
	t    *testing.T
	root string
	base string
	rec  *Reconciler
	logs *logBuffer
}

// newEnv creates a base directory with a short path (socket paths are limited
// to 103 bytes, which rules out t.TempDir()) and a Reconciler on it.
func newEnv(t *testing.T) *env {
	t.Helper()
	root, err := os.MkdirTemp("", "sb")
	if err != nil {
		t.Fatalf("creating temp dir: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Errorf("removing temp dir: %v", err)
		}
	})
	base := filepath.Join(root, "b")
	if err := fsutil.CheckBase(base); err != nil {
		t.Fatalf("CheckBase(): %v", err)
	}
	lock, err := fsutil.Acquire(base)
	if err != nil {
		t.Fatalf("Acquire(): %v", err)
	}
	logs := &logBuffer{}
	logger := slog.New(slog.NewTextHandler(io.MultiWriter(logs, t.Output()), nil))
	e := &env{t: t, root: root, base: base, rec: New(base, lock, logger), logs: logs}
	t.Cleanup(func() {
		if err := e.rec.Close(); err != nil {
			t.Errorf("Close(): %v", err)
		}
	})
	return e
}

func (e *env) apply(containers ...docker.Container) Report {
	e.t.Helper()
	report, err := e.rec.Apply(e.t.Context(), snapshot(containers...))
	if err != nil {
		e.t.Fatalf("Apply(): %v", err)
	}
	return report
}

func (e *env) heal() Report {
	e.t.Helper()
	report, err := e.rec.Heal(e.t.Context())
	if err != nil {
		e.t.Fatalf("Heal(): %v", err)
	}
	return report
}

func (e *env) full(rel string) string {
	return filepath.Join(e.base, rel)
}

// connect dials a socket of the base and returns the connection together
// with the banner of the upstream that answered.
func (e *env) connect(rel string) (net.Conn, string) {
	e.t.Helper()
	conn, err := net.DialTimeout("unix", e.full(rel), testTimeout)
	if err != nil {
		e.t.Fatalf("connecting to %s: %v", rel, err)
	}
	e.t.Cleanup(func() {
		if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			e.t.Errorf("closing connection: %v", err)
		}
	})
	if err := conn.SetDeadline(time.Now().Add(testTimeout)); err != nil {
		e.t.Fatalf("setting deadline: %v", err)
	}
	banner := make([]byte, 1)
	if _, err := io.ReadFull(conn, banner); err != nil {
		e.t.Fatalf("reading the banner from %s: %v", rel, err)
	}
	return conn, string(banner)
}

func (e *env) expectBanner(rel, want string) {
	e.t.Helper()
	if _, got := e.connect(rel); got != want {
		e.t.Errorf("%s is served by upstream %q, want %q", rel, got, want)
	}
}

func (e *env) expectMissing(rel string) {
	e.t.Helper()
	if _, err := os.Lstat(e.full(rel)); !errors.Is(err, fs.ErrNotExist) {
		e.t.Errorf("%s still exists: %v", rel, err)
	}
}

// upstream starts a TCP server that greets every connection with a one-byte
// banner and then echoes. It returns the port.
func upstream(t *testing.T, banner string) uint16 {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("starting upstream: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close() //nolint:errcheck // test helper
				if _, err := conn.Write([]byte(banner)); err != nil {
					return
				}
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	t.Cleanup(func() {
		if err := ln.Close(); err != nil {
			t.Errorf("closing upstream: %v", err)
		}
		<-done
	})
	return uint16(ln.Addr().(*net.TCPAddr).Port)
}

func echoes(t *testing.T, conn net.Conn) bool {
	t.Helper()
	if _, err := conn.Write([]byte("x")); err != nil {
		return false
	}
	_, err := io.ReadFull(conn, make([]byte, 1))
	return err == nil
}

func pg(path string) map[string]string {
	return map[string]string{"sockbridge.5432": path}
}

func kinds(problems []Problem) []Kind {
	res := make([]Kind, 0, len(problems))
	for _, p := range problems {
		res = append(res, p.Kind)
	}
	return res
}

func TestApplyOpensAndCloses(t *testing.T) {
	e := newEnv(t)
	port := upstream(t, "A")

	report := e.apply(container("a", 0, port, pg("shop/db/.s.PGSQL.5432")))
	if want := []string{"shop/db/.s.PGSQL.5432"}; !reflect.DeepEqual(report.Opened, want) {
		t.Errorf("Opened = %v, want %v", report.Opened, want)
	}
	if len(report.Closed) != 0 || len(report.Problems) != 0 {
		t.Errorf("report = %+v, want nothing closed and no problems", report)
	}
	e.expectBanner("shop/db/.s.PGSQL.5432", "A")

	for rel, want := range map[string]fs.FileMode{"shop": 0o700, "shop/db": 0o700, "shop/db/.s.PGSQL.5432": 0o600} {
		info, err := os.Lstat(e.full(rel))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s has mode %04o, want %04o", rel, got, want)
		}
	}

	// The same snapshot again changes nothing.
	if report := e.apply(container("a", 0, port, pg("shop/db/.s.PGSQL.5432"))); len(report.Opened)+len(report.Closed) != 0 {
		t.Errorf("a repeated snapshot changed sockets: %+v", report)
	}

	report = e.apply()
	if want := []string{"shop/db/.s.PGSQL.5432"}; !reflect.DeepEqual(report.Closed, want) {
		t.Errorf("Closed = %v, want %v", report.Closed, want)
	}
	e.expectMissing("shop/db/.s.PGSQL.5432")
	if _, err := os.Lstat(e.full("shop/db")); err != nil {
		t.Errorf("the directory was removed together with the socket: %v", err)
	}
}

func TestApplyReplacesBridgeWhenTargetChanges(t *testing.T) {
	e := newEnv(t)
	portA, portB := upstream(t, "A"), upstream(t, "B")

	e.apply(container("a", 0, portA, pg("pg.sock")))
	old, banner := e.connect("pg.sock")
	if banner != "A" {
		t.Fatalf("banner = %q, want A", banner)
	}

	// The container was restarted and got another host port.
	report := e.apply(container("a", time.Minute, portB, pg("pg.sock")))
	if len(report.Opened) != 1 || len(report.Closed) != 1 {
		t.Errorf("report = %+v, want the socket closed and opened again", report)
	}
	e.expectBanner("pg.sock", "B")
	if echoes(t, old) {
		t.Error("a connection to the old target survived the change")
	}
}

func TestConflictAndHandover(t *testing.T) {
	e := newEnv(t)
	portA, portB := upstream(t, "A"), upstream(t, "B")
	early := container("early", 0, portA, pg("pg.sock"))
	late := container("late", time.Minute, portB, pg("pg.sock"))

	report := e.apply(late, early)
	if got := kinds(report.Problems); !reflect.DeepEqual(got, []Kind{KindConflict}) {
		t.Fatalf("problem kinds = %v, want one conflict", got)
	}
	if report.Problems[0].ContainerID != "late" {
		t.Errorf("the conflict is reported for %q, want the later container", report.Problems[0].ContainerID)
	}
	e.expectBanner("pg.sock", "A")

	// When the winner stops, the path goes to the runner-up.
	report = e.apply(late)
	if len(report.Problems) != 0 {
		t.Errorf("Problems = %+v, want none", report.Problems)
	}
	e.expectBanner("pg.sock", "B")
}

func TestSamePathTwiceInOneContainer(t *testing.T) {
	e := newEnv(t)
	port := upstream(t, "A")
	// Container port 6379 is published on port+1, where nothing listens:
	// the banner proves that port 5432 won.
	report := e.apply(container("a", 0, port, map[string]string{
		"sockbridge.5432": "x.sock",
		"sockbridge.6379": "x.sock",
	}))
	if got := kinds(report.Problems); !reflect.DeepEqual(got, []Kind{KindConflict}) {
		t.Errorf("problem kinds = %v, want one conflict", got)
	}
	e.expectBanner("x.sock", "A")
}

func TestSocketAndDirectoryConflict(t *testing.T) {
	e := newEnv(t)
	port := upstream(t, "A")
	report := e.apply(
		container("a", 0, port, pg("a")),
		container("b", time.Minute, port, pg("a/b.sock")),
	)
	if got := kinds(report.Problems); !reflect.DeepEqual(got, []Kind{KindConflict}) {
		t.Errorf("problem kinds = %v, want one conflict", got)
	}
	e.expectBanner("a", "A")
}

func caseSensitive(t *testing.T, dir string) bool {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "CaseProbe"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := os.Lstat(filepath.Join(dir, "caseprobe"))
	return errors.Is(err, fs.ErrNotExist)
}

func TestTwoSpellingsOfOneFile(t *testing.T) {
	e := newEnv(t)
	portA, portB := upstream(t, "A"), upstream(t, "B")
	sensitive := caseSensitive(t, e.root)

	report := e.apply(
		container("a", 0, portA, pg("Shop/x.sock")),
		container("b", time.Minute, portB, pg("shop/x.sock")),
	)
	if sensitive {
		// Two distinct files: both sockets exist.
		if len(report.Problems) != 0 || len(report.Opened) != 2 {
			t.Fatalf("report = %+v, want two sockets and no problems", report)
		}
		e.expectBanner("Shop/x.sock", "A")
		e.expectBanner("shop/x.sock", "B")
		return
	}
	// One file under two names: the second claim must not steal it.
	if got := kinds(report.Problems); !reflect.DeepEqual(got, []Kind{KindSocket}) {
		t.Fatalf("problem kinds = %v, want one socket problem", got)
	}
	if p := report.Problems[0]; p.ContainerID != "b" || !strings.Contains(p.Detail, "same file as Shop/x.sock") {
		t.Errorf("problem = %+v, want container b pointed at Shop/x.sock", p)
	}
	e.expectBanner("Shop/x.sock", "A")
	e.expectBanner("shop/x.sock", "A")
}

func TestHealRestoresDeletedSocket(t *testing.T) {
	e := newEnv(t)
	port := upstream(t, "A")
	e.apply(container("a", 0, port, pg("pg.sock")))
	active, _ := e.connect("pg.sock")

	if err := os.Remove(e.full("pg.sock")); err != nil {
		t.Fatal(err)
	}
	report := e.heal()
	if want := []string{"pg.sock"}; !reflect.DeepEqual(report.Opened, want) {
		t.Errorf("Opened = %v, want %v", report.Opened, want)
	}
	if !echoes(t, active) {
		t.Error("the connection opened before the repair was dropped")
	}
	e.expectBanner("pg.sock", "A")
}

func TestHealRestoresReplacedSocket(t *testing.T) {
	e := newEnv(t)
	port := upstream(t, "A")
	e.apply(container("a", 0, port, pg("pg.sock")))

	// Somebody bound their own socket over ours.
	if err := os.Remove(e.full("pg.sock")); err != nil {
		t.Fatal(err)
	}
	foreign, err := net.ListenUnix("unix", &net.UnixAddr{Name: e.full("pg.sock"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	foreign.SetUnlinkOnClose(false)
	if err := foreign.Close(); err != nil {
		t.Fatal(err)
	}

	e.heal()
	e.expectBanner("pg.sock", "A")
}

func TestHealRestoresBase(t *testing.T) {
	e := newEnv(t)
	port := upstream(t, "A")
	e.apply(container("a", 0, port, pg("shop/pg.sock")))
	active, _ := e.connect("shop/pg.sock")

	if err := os.RemoveAll(e.base); err != nil {
		t.Fatal(err)
	}
	report := e.heal()
	if want := []string{"shop/pg.sock"}; !reflect.DeepEqual(report.Opened, want) {
		t.Errorf("Opened = %v, want %v", report.Opened, want)
	}
	e.expectBanner("shop/pg.sock", "A")
	if !echoes(t, active) {
		t.Error("the connection opened before the base was removed was dropped")
	}
	if _, err := os.Lstat(filepath.Join(e.base, fsutil.PIDFileName)); err != nil {
		t.Errorf("the pid file was not restored: %v", err)
	}

	// The lock moved to the new directory: nobody else can take it.
	var locked *fsutil.LockedError
	if _, err := fsutil.Acquire(e.base); !errors.As(err, &locked) {
		t.Errorf("Acquire() on the restored base = %v, want *LockedError", err)
	}
}

func TestBaseTakenByAnotherProcess(t *testing.T) {
	for _, op := range []string{"heal", "apply"} {
		t.Run(op, func(t *testing.T) {
			e := newEnv(t)
			port := upstream(t, "A")
			ctr := container("a", 0, port, pg("pg.sock"))
			e.apply(ctr)

			// Another instance re-created the base and locked it first.
			if err := os.Rename(e.base, e.base+".old"); err != nil {
				t.Fatal(err)
			}
			if err := fsutil.CheckBase(e.base); err != nil {
				t.Fatal(err)
			}
			rival, err := fsutil.Acquire(e.base)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := rival.Release(); err != nil {
					t.Errorf("Release(): %v", err)
				}
			})

			var report Report
			if op == "heal" {
				report, err = e.rec.Heal(t.Context())
			} else {
				report, err = e.rec.Apply(t.Context(), snapshot(ctr))
			}
			if !errors.Is(err, ErrBaseLost) {
				t.Errorf("error = %v, want ErrBaseLost", err)
			}
			if !reflect.DeepEqual(report, Report{}) {
				t.Errorf("report = %+v, want it empty beside an error", report)
			}
		})
	}
}

func TestPathTooLong(t *testing.T) {
	e := newEnv(t)
	port := upstream(t, "A")
	fits := strings.Repeat("a", fsutil.MaxSocketPath-len(e.base)-1)

	report := e.apply(
		container("a", 0, port, pg(fits)),
		container("b", time.Minute, port, pg(fits+"b")),
	)
	if want := []string{fits}; !reflect.DeepEqual(report.Opened, want) {
		t.Errorf("Opened = %v, want only the %d-byte path", report.Opened, fsutil.MaxSocketPath)
	}
	if got := kinds(report.Problems); !reflect.DeepEqual(got, []Kind{KindSocket}) {
		t.Fatalf("problem kinds = %v, want one socket problem", got)
	}
	if p := report.Problems[0]; p.ContainerID != "b" || !strings.Contains(p.Detail, "too long") {
		t.Errorf("problem = %+v, want a too-long path for container b", p)
	}
	e.expectBanner(fits, "A")
}

func TestRegularFileInTheWay(t *testing.T) {
	e := newEnv(t)
	port := upstream(t, "A")
	ctr := container("a", 0, port, pg("pg.sock"))
	if err := os.WriteFile(e.full("pg.sock"), []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}

	report := e.apply(ctr)
	if got := kinds(report.Problems); !reflect.DeepEqual(got, []Kind{KindSocket}) {
		t.Fatalf("problem kinds = %v, want one socket problem", got)
	}
	if data, err := os.ReadFile(e.full("pg.sock")); err != nil || string(data) != "precious" {
		t.Errorf("the regular file was touched: %q, %v", data, err)
	}
	if got := e.logs.count("socket not available"); got != 1 {
		t.Errorf("the problem was logged %d times, want 1", got)
	}

	// The same problem again, by snapshot and by timer, stays silent but is
	// still reported.
	if report := e.apply(ctr); len(report.Problems) != 1 {
		t.Errorf("Problems = %+v, want the problem to persist", report.Problems)
	}
	if report := e.heal(); len(report.Problems) != 1 {
		t.Errorf("Problems = %+v, want the problem to persist", report.Problems)
	}
	if got := e.logs.count("socket not available"); got != 1 {
		t.Errorf("the unchanged problem was logged %d times, want 1", got)
	}

	// Once the file is out of the way the socket appears without any
	// Docker event.
	if err := os.Remove(e.full("pg.sock")); err != nil {
		t.Fatal(err)
	}
	report = e.heal()
	if want := []string{"pg.sock"}; !reflect.DeepEqual(report.Opened, want) || len(report.Problems) != 0 {
		t.Errorf("report = %+v, want the socket opened and no problems", report)
	}
	if got := e.logs.count("problem gone"); got != 1 {
		t.Errorf("the recovery was logged %d times, want 1", got)
	}
	e.expectBanner("pg.sock", "A")
}

func TestHealRefreshesModificationTimes(t *testing.T) {
	e := newEnv(t)
	port := upstream(t, "A")
	e.apply(container("a", 0, port, pg("shop/db/pg.sock")))

	paths := []string{
		e.base,
		e.full("shop"),
		e.full("shop/db"),
		e.full("shop/db/pg.sock"),
		e.full(fsutil.PIDFileName),
	}
	old := time.Now().Add(-72 * time.Hour)
	for _, path := range paths {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}

	e.heal()
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if age := time.Since(info.ModTime()); age > time.Minute {
			t.Errorf("%s was modified %v ago, want just now", path, age)
		}
	}
}

func TestHealReplacesDeadBridge(t *testing.T) {
	e := newEnv(t)
	port := upstream(t, "A")
	e.apply(container("a", 0, port, pg("pg.sock")))

	// Retire stops the accept loop and leaves the file in place, which is
	// what a bridge that gave up on Accept errors looks like.
	e.rec.bridges["pg.sock"].bridge.Retire()
	if conn, err := net.DialTimeout("unix", e.full("pg.sock"), testTimeout); err == nil {
		t.Fatalf("the dead bridge accepted a connection: %v", conn.Close())
	}

	report := e.heal()
	if want := []string{"pg.sock"}; !reflect.DeepEqual(report.Opened, want) {
		t.Errorf("Opened = %v, want %v", report.Opened, want)
	}
	e.expectBanner("pg.sock", "A")
}

func TestApplyDropsRetiredConnectionsOfStoppedContainer(t *testing.T) {
	e := newEnv(t)
	port := upstream(t, "A")
	ctr := container("a", 0, port, pg("pg.sock"))
	e.apply(ctr)
	active, _ := e.connect("pg.sock")

	if err := os.Remove(e.full("pg.sock")); err != nil {
		t.Fatal(err)
	}
	e.heal()
	if len(e.rec.retired) != 1 {
		t.Fatalf("%d retired bridges, want 1", len(e.rec.retired))
	}

	// While the container runs, a new snapshot leaves the old connection be.
	e.apply(ctr)
	if !echoes(t, active) {
		t.Fatal("the connection of the retired bridge was dropped while its container runs")
	}

	e.apply()
	if echoes(t, active) {
		t.Error("the connection outlived its container")
	}
	if len(e.rec.retired) != 0 {
		t.Errorf("%d retired bridges left, want 0", len(e.rec.retired))
	}
	e.expectMissing("pg.sock")
}

func TestIdleRetiredBridgeIsForgotten(t *testing.T) {
	e := newEnv(t)
	port := upstream(t, "A")
	e.apply(container("a", 0, port, pg("pg.sock")))
	old := e.rec.bridges["pg.sock"].bridge

	if err := os.Remove(e.full("pg.sock")); err != nil {
		t.Fatal(err)
	}
	e.heal()

	select {
	case <-old.Done():
	case <-time.After(testTimeout):
		t.Fatal("a retired bridge without connections did not finish")
	}
	e.heal()
	if len(e.rec.retired) != 0 {
		t.Errorf("%d retired bridges left, want 0", len(e.rec.retired))
	}
	// Forgetting the old bridge must not take the new socket with it.
	e.expectBanner("pg.sock", "A")
}

func TestCloseAll(t *testing.T) {
	e := newEnv(t)
	port := upstream(t, "A")
	e.apply(
		container("a", 0, port, pg("a.sock")),
		container("b", time.Minute, port, pg("b.sock")),
	)
	active, _ := e.connect("a.sock")
	retiring, _ := e.connect("b.sock")
	if err := os.Remove(e.full("b.sock")); err != nil {
		t.Fatal(err)
	}
	e.heal()

	e.rec.CloseAll()
	e.expectMissing("a.sock")
	e.expectMissing("b.sock")
	if echoes(t, active) || echoes(t, retiring) {
		t.Error("a connection survived CloseAll()")
	}
	// Nothing is wanted any more: a later Heal must not bring sockets back.
	if report := e.heal(); len(report.Opened) != 0 {
		t.Errorf("Heal() after CloseAll() opened %v", report.Opened)
	}
}
