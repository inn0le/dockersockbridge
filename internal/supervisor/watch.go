package supervisor

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/inn0le/dockersockbridge/internal/docker"
)

// errLost marks the end of a session: the connection to Docker is gone and a
// new session has to take over. It never leaves this package.
var errLost = errors.New("connection to docker lost")

// watch is the state of one established session. Subscription, debounce
// timer, ticker and grace timer are all served by the single select in run.
type watch struct {
	conn   Session
	rec    Reconciler
	logger *slog.Logger

	sub       Subscription
	cancelSub context.CancelFunc

	// established is the time of the first applied snapshot.
	established time.Time
	// lastSeen is the fingerprint of the last applied snapshot.
	lastSeen docker.Fingerprint
	// silent is set while calls to the engine time out although the event
	// stream is open. It limits the log to one line per such period.
	silent bool

	// refresh fires when a snapshot is due: after an event, or as the retry
	// of a snapshot that timed out. It is armed from the moment an event
	// arrives until the snapshot starts, so while it is non-nil a list that
	// differs from lastSeen has its explanation on the way. pendingSince is
	// the time of the first event of the current burst; retryIn is the pause
	// before the next retry, zero when the last snapshot did not time out.
	refresh      <-chan time.Time
	pendingSince time.Time
	retryIn      time.Duration
	// grace fires when a list disagreed with lastSeen and no event came to
	// explain it.
	grace <-chan time.Time
}

// run subscribes, applies the first snapshot and then serves events and
// ticks until the session is lost or ctx is cancelled. The subscription comes
// first on purpose: a container that starts between the two steps is then
// reported by an event instead of being missed.
func (w *watch) run(ctx context.Context) (time.Duration, error) {
	if err := w.start(ctx); err != nil {
		return w.finish(err)
	}
	w.logger.Info("watching docker events")

	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	for {
		var err error
		select {
		case <-ctx.Done():
			err = errLost
		case <-w.sub.Done():
			err = w.streamEnded()
		case <-w.sub.Events():
			w.onEvent()
		case <-w.refresh:
			err = w.takeSnapshot(ctx)
		case <-ticker.C:
			err = w.onTick(ctx)
		case <-w.grace:
			err = w.onSilentChange(ctx)
		}
		if err != nil {
			return w.finish(err)
		}
	}
}

// finish translates the reason a session ended into the result of run.
func (w *watch) finish(err error) (time.Duration, error) {
	if !errors.Is(err, errLost) {
		return 0, err
	}
	if w.established.IsZero() {
		return 0, nil
	}
	return time.Since(w.established), nil
}

// start performs the strict opening sequence. Unlike later calls, nothing
// here is forgiven: a session that cannot even begin is not a session.
func (w *watch) start(ctx context.Context) error {
	if err := w.subscribe(ctx); err != nil {
		w.logger.Warn("subscribing to docker events failed", "error", err)
		return errLost
	}
	snap, err := w.conn.Snapshot(ctx)
	if err != nil {
		w.logger.Warn("reading containers failed", "error", err)
		return errLost
	}
	// A stream that the engine refused reports that only through Done, a
	// moment after Subscribe returned. The snapshot request gave it that
	// moment: without this check an engine that lists containers but
	// refuses events would have its sockets opened and closed again on
	// every attempt.
	select {
	case <-w.sub.Done():
		return w.streamEnded()
	default:
	}
	return w.apply(ctx, snap)
}

func (w *watch) subscribe(ctx context.Context) error {
	subCtx, cancel := context.WithCancel(ctx)
	sub, err := w.conn.Subscribe(subCtx)
	if err != nil {
		cancel()
		return err
	}
	if w.cancelSub != nil {
		w.cancelSub()
	}
	w.sub, w.cancelSub = sub, cancel
	return nil
}

func (w *watch) apply(ctx context.Context, snap docker.Snapshot) error {
	if _, err := w.rec.Apply(ctx, snap); err != nil {
		return err
	}
	w.lastSeen = snap.Fingerprint
	// A fresh snapshot settles any disagreement a list was waiting on.
	w.grace = nil
	if w.established.IsZero() {
		w.established = time.Now()
	}
	return nil
}

func (w *watch) streamEnded() error {
	if err := w.sub.Err(); err != nil {
		w.logger.Warn("docker event stream failed", "error", err)
	} else {
		w.logger.Warn("docker event stream ended")
	}
	return errLost
}

func (w *watch) onEvent() {
	// Whatever the last list disagreed about, this event accounts for it.
	w.grace = nil

	now := time.Now()
	if w.pendingSince.IsZero() {
		w.pendingSince = now
	}
	wait := min(debounceQuiet, w.pendingSince.Add(debounceMax).Sub(now))
	w.refresh = time.After(wait)
}

func (w *watch) takeSnapshot(ctx context.Context) error {
	w.refresh = nil
	w.pendingSince = time.Time{}

	snap, err := w.conn.Snapshot(ctx)
	if err != nil {
		if lost := w.callFailed(ctx, "snapshot", err); lost != nil {
			return lost
		}
		w.retryIn = min(max(2*w.retryIn, refreshRetry), maxRefreshRetry)
		w.refresh = time.After(w.retryIn)
		return nil
	}
	w.retryIn = 0
	w.answered()
	return w.apply(ctx, snap)
}

func (w *watch) onTick(ctx context.Context) error {
	if _, err := w.rec.Heal(ctx); err != nil {
		return err
	}
	seen, err := w.conn.List(ctx)
	if err != nil {
		return w.callFailed(ctx, "list", err)
	}
	if w.refresh != nil {
		// A snapshot is already due, so the sockets are about to be
		// rebuilt from fresh data whatever this list says. If that
		// snapshot is the retry of one that timed out, a list that got
		// through does not mean the engine is well either: it is the
		// snapshot that decides.
		return nil
	}
	w.answered()
	if seen == w.lastSeen || w.grace != nil {
		return nil
	}
	w.grace = time.After(eventGrace)
	return nil
}

// onSilentChange handles a change that no event announced. The usual cause
// is a stream that is open but dead; a change that emits neither a start nor
// a die event (a network disconnect that drops published ports) looks the
// same. Either way the subscription is replaced and a snapshot taken; the
// sockets stay as they are until that snapshot says otherwise.
func (w *watch) onSilentChange(ctx context.Context) error {
	w.grace = nil
	w.logger.Warn("containers changed without an event: the event stream may be dead, subscribing again")
	if err := w.subscribe(ctx); err != nil {
		// A timeout leaves the old subscription in place and is forgiven
		// like any other; the next tick sees the same difference and
		// brings the session back here.
		return w.callFailed(ctx, "subscribe", err)
	}
	return w.takeSnapshot(ctx)
}

// callFailed decides whether a failed List, Snapshot or re-subscription ends
// the session. It returns errLost if so and nil if the failure is forgiven.
//
// A timeout is always forgiven while the event stream is open, however many
// follow each other. An engine that accepts the request and then says nothing
// is frozen rather than gone: that is what a sleeping Mac looks like during
// its brief wake-ups, when the VM gets no time to answer. Counting two
// timeouts as a loss closed every socket for the night and dropped the
// connections that were open through them. A real stop of the engine ends the
// event stream or fails with a transport error, and both still end the
// session.
func (w *watch) callFailed(ctx context.Context, call string, err error) error {
	if ctx.Err() != nil {
		return errLost
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		w.logger.Warn("docker call failed", "call", call, "error", err)
		return errLost
	}
	if !w.silent {
		w.silent = true
		w.logger.Warn("docker does not answer in time; the event stream is open, sockets stay as they are",
			"call", call, "error", err)
	}
	return nil
}

// answered records that the engine replied in time again.
func (w *watch) answered() {
	if w.silent {
		w.silent = false
		w.logger.Info("docker answers again")
	}
}
