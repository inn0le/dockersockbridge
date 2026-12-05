// Package supervisor drives the bridge: it connects to Docker, subscribes to
// container events, keeps the sockets reconciled and decides what to do when
// the connection is lost.
package supervisor

import (
	"context"
	"io"
	"log/slog"
	"time"

	"github.com/inn0le/dockersockbridge/internal/docker"
	"github.com/inn0le/dockersockbridge/internal/reconcile"
)

const (
	// Around every start, stop and restart the engine accepts connections
	// but stays mute for a few seconds (one to four were measured on
	// OrbStack). Ten one-second probes ride that out with a margin.
	pingInterval = time.Second
	pingWindow   = 10 * time.Second

	// A "compose up" produces a burst of events. The snapshot is taken once
	// the burst has been quiet for debounceQuiet, and no later than
	// debounceMax after its first event.
	debounceQuiet = 200 * time.Millisecond
	debounceMax   = time.Second

	// tickInterval is how often local damage is repaired and the event
	// stream is cross-checked against a container list. It is a judgement
	// call, not a measurement: short enough that a socket lost to a /tmp
	// cleaner or a silently dead stream is noticed within half a minute,
	// long enough that one list request per tick is negligible.
	tickInterval = 30 * time.Second

	// eventGrace is how long a container list that disagrees with the last
	// snapshot may wait for the event that explains it. A list can simply
	// be ahead of an event still in flight; after two seconds the event is
	// not coming and the stream is taken for dead.
	eventGrace = 2 * time.Second

	// minSessionAge separates a connection that worked from one that never
	// really did. Losing a session that lived this long earns one immediate
	// reconnect with the sockets left open, and resets the backoff; a
	// shorter one counts as a failed attempt. A judgement call as well.
	minSessionAge = 10 * time.Second

	minBackoff = time.Second
	maxBackoff = 30 * time.Second

	// refreshRetry is the pause before a snapshot that timed out is taken
	// again.
	refreshRetry = time.Second

	// maxTimeouts is the number of consecutive timed-out calls that counts
	// as a lost connection. A single timeout on a live event stream closes
	// nothing: in every experiment a real engine stop broke the stream
	// first, so a lone timeout is more likely a hiccup (wake from sleep,
	// load) than an outage.
	maxTimeouts = 2
)

// Prober checks on the engine cheaply.
type Prober interface {
	Ping(ctx context.Context) error
	List(ctx context.Context) (docker.Fingerprint, error)
}

// Snapshotter reads the full state the sockets are built from.
type Snapshotter interface {
	Snapshot(ctx context.Context) (docker.Snapshot, error)
}

// Subscriber opens the stream of container events.
type Subscriber interface {
	Subscribe(ctx context.Context) (Subscription, error)
}

// Session is one client connection to Docker. Every connection attempt gets
// a fresh one and closes it afterwards.
type Session interface {
	Prober
	Snapshotter
	Subscriber
	io.Closer
}

// Subscription is a stream of "containers changed" signals. Err is valid
// once Done is closed; a nil Err means the engine ended the stream cleanly.
type Subscription interface {
	Events() <-chan struct{}
	Done() <-chan struct{}
	Err() error
}

// Reconciler owns the sockets.
type Reconciler interface {
	Apply(ctx context.Context, snap docker.Snapshot) (reconcile.Report, error)
	Heal(ctx context.Context) (reconcile.Report, error)
	CloseAll()
}

// Config wires a Supervisor.
type Config struct {
	// NewSession creates the client for one connection attempt.
	NewSession func() (Session, error)
	Reconciler Reconciler
	// SocketExists reports whether the Docker socket file is present. Its
	// absence is the signal to exit: launchd starts the process again when
	// the file comes back.
	SocketExists func() bool
	Logger       *slog.Logger
}

// Supervisor is the top-level state machine. It runs entirely on the
// goroutine that calls Run and starts none of its own; the Reconciler is
// only ever touched from there.
type Supervisor struct {
	newSession   func() (Session, error)
	rec          Reconciler
	socketExists func() bool
	logger       *slog.Logger
}

// New creates a Supervisor.
func New(cfg Config) *Supervisor {
	return &Supervisor{
		newSession:   cfg.NewSession,
		rec:          cfg.Reconciler,
		socketExists: cfg.SocketExists,
		logger:       cfg.Logger,
	}
}

// Run keeps the sockets in sync until there is nothing left to do. It returns
// nil when ctx is cancelled or the Docker socket file disappears, and an
// error when the Reconciler reports one, which means the base directory is
// lost. All sockets are closed before it returns.
//
// The engine not answering is never a reason to return while its socket file
// exists: Run keeps trying with a growing pause. Waiting for the socket file
// to be replaced instead would not work. With OrbStack and Docker Desktop the
// file belongs to a host process rather than to the engine in the VM; an
// engine restart left the file and its inode untouched on OrbStack, so a wait
// for a new inode would never end.
func (s *Supervisor) Run(ctx context.Context) error {
	defer s.rec.CloseAll()

	if !s.socketExists() {
		s.logger.Info("docker socket does not exist, nothing to do")
		return nil
	}
	backoff := minBackoff
	for {
		age, err := s.session(ctx)
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
		if !s.socketExists() {
			s.logger.Info("docker socket is gone, exiting")
			return nil
		}
		if age >= minSessionAge {
			// The engine was fine a moment ago, so this is most likely a
			// restart. One immediate attempt, with the sockets left open:
			// if it works, clients notice nothing.
			backoff = minBackoff
			s.logger.Info("reconnecting to docker, sockets stay open")
			continue
		}
		s.rec.CloseAll()
		s.logger.Info("docker is unavailable, sockets closed", "retry_in", backoff)
		if !sleep(ctx, backoff) {
			return nil
		}
		backoff = min(backoff*2, maxBackoff)
		if !s.socketExists() {
			s.logger.Info("docker socket is gone, exiting")
			return nil
		}
	}
}

// session runs one connection to Docker, from the first ping until the
// connection is lost or ctx is cancelled. It returns how long the session
// was established, counted from its first applied snapshot (zero if it never
// got that far), and a non-nil error only if the Reconciler failed.
func (s *Supervisor) session(ctx context.Context) (time.Duration, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	conn, err := s.newSession()
	if err != nil {
		s.logger.Error("creating the docker client failed", "error", err)
		return 0, nil
	}
	defer func() {
		if err := conn.Close(); err != nil {
			s.logger.Debug("closing the docker client failed", "error", err)
		}
	}()

	if !s.waitReady(ctx, conn) {
		return 0, nil
	}
	w := &watch{conn: conn, rec: s.rec, logger: s.logger}
	return w.run(ctx)
}

// waitReady pings the engine once a second until it answers. It gives up
// when the ping window is over, the socket file disappears or ctx is
// cancelled.
func (s *Supervisor) waitReady(ctx context.Context, conn Prober) bool {
	deadline := time.Now().Add(pingWindow)
	for {
		start := time.Now()
		err := conn.Ping(ctx)
		if err == nil {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		next := start.Add(pingInterval)
		if next.After(deadline) || !s.socketExists() {
			s.logger.Warn("docker does not answer", "error", err)
			return false
		}
		if !sleep(ctx, time.Until(next)) {
			return false
		}
	}
}

// sleep waits for d and reports false if ctx was cancelled first.
func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
