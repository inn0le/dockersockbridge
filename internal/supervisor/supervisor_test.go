package supervisor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/inn0le/dockersockbridge/internal/docker"
	"github.com/inn0le/dockersockbridge/internal/reconcile"
)

// stream is the test side of a subscription.
type stream struct {
	ctx    context.Context
	events chan struct{}
	done   chan struct{}
	once   sync.Once
	err    error
}

// finish closes the stream once; later calls change nothing.
func (s *stream) finish(err error) {
	s.once.Do(func() {
		s.err = err
		close(s.done)
	})
}

// fire delivers one event notification, as the docker wrapper does.
func (s *stream) fire() {
	select {
	case s.events <- struct{}{}:
	default:
	}
	synctest.Wait()
}

// end terminates the stream; a nil err is a clean end.
func (s *stream) end(err error) {
	s.finish(err)
	synctest.Wait()
}

// engine scripts Docker and the Reconciler behind the generated mocks and
// records every call in order.
type engine struct {
	mu      sync.Mutex
	journal []string
	streams []*stream
	logs    bytes.Buffer

	socketGone   bool
	pingErr      error
	subscribeErr error
	snapshotErr  error
	listErr      error
	applyErr     error
	healErr      error
	// state is what Snapshot and List report as the fingerprint.
	state docker.Fingerprint
	// deadStreams makes every new subscription end at once.
	deadStreams bool
	// failSubscribes makes that many of the next Subscribe calls fail.
	failSubscribes int
	// failSessions makes that many of the next NewSession calls fail.
	failSessions int
	// eventOnSubscribe queues an event on every new subscription, as if a
	// container changed right after the stream was opened.
	eventOnSubscribe bool
}

func (e *engine) record(call string) {
	e.journal = append(e.journal, call)
}

// set changes the script under the lock.
func (e *engine) set(change func(e *engine)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	change(e)
}

func (e *engine) calls(call string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, c := range e.journal {
		if c == call {
			n++
		}
	}
	return n
}

func (e *engine) lastIndex(call string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	for i, c := range slices.Backward(e.journal) {
		if c == call {
			return i
		}
	}
	return -1
}

func (e *engine) firstStream() *stream {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.streams[0]
}

func (e *engine) lastStream() *stream {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.streams[len(e.streams)-1]
}

func (e *engine) logged(substr string) bool {
	return e.logCount(substr) > 0
}

func (e *engine) logCount(substr string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return strings.Count(e.logs.String(), substr)
}

// Write collects the supervisor's log.
func (e *engine) Write(p []byte) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.logs.Write(p)
}

func (e *engine) newSession() (Session, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.record("session")
	if e.failSessions > 0 {
		e.failSessions--
		return nil, errRefused
	}
	return &MockSession{
		PingFunc: func(context.Context) error {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.record("ping")
			return e.pingErr
		},
		SubscribeFunc: func(ctx context.Context) (Subscription, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.record("subscribe")
			if e.subscribeErr != nil {
				return nil, e.subscribeErr
			}
			if e.failSubscribes > 0 {
				e.failSubscribes--
				return nil, errRefused
			}
			s := &stream{ctx: ctx, events: make(chan struct{}, 1), done: make(chan struct{})}
			// Like the real subscription, the stream ends when its context
			// is cancelled.
			context.AfterFunc(ctx, func() { s.finish(context.Canceled) })
			if e.deadStreams {
				s.finish(nil)
			}
			if e.eventOnSubscribe {
				s.events <- struct{}{}
			}
			e.streams = append(e.streams, s)
			return &MockSubscription{
				EventsFunc: func() <-chan struct{} { return s.events },
				DoneFunc:   func() <-chan struct{} { return s.done },
				ErrFunc:    func() error { return s.err },
			}, nil
		},
		SnapshotFunc: func(context.Context) (docker.Snapshot, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.record("snapshot")
			if e.snapshotErr != nil {
				return docker.Snapshot{}, e.snapshotErr
			}
			return docker.Snapshot{Fingerprint: e.state}, nil
		},
		ListFunc: func(context.Context) (docker.Fingerprint, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.record("list")
			if e.listErr != nil {
				return "", e.listErr
			}
			return e.state, nil
		},
		CloseFunc: func() error {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.record("close")
			return nil
		},
	}, nil
}

func (e *engine) reconciler() *MockReconciler {
	return &MockReconciler{
		ApplyFunc: func(context.Context, docker.Snapshot) (reconcile.Report, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.record("apply")
			return reconcile.Report{}, e.applyErr
		},
		HealFunc: func(context.Context) (reconcile.Report, error) {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.record("heal")
			return reconcile.Report{}, e.healErr
		},
		CloseAllFunc: func() {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.record("closeall")
		},
	}
}

// running is a Supervisor started in the current synctest bubble.
type running struct {
	t      *testing.T
	cancel context.CancelFunc
	result chan error
}

// start runs a Supervisor against the engine and waits until it has gone as
// far as it can without time passing.
func start(t *testing.T, e *engine) *running {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	sup := New(Config{
		NewSession: e.newSession,
		Reconciler: e.reconciler(),
		SocketExists: func() bool {
			e.mu.Lock()
			defer e.mu.Unlock()
			return !e.socketGone
		},
		Logger: slog.New(slog.NewTextHandler(io.MultiWriter(e, t.Output()), nil)),
	})
	r := &running{t: t, cancel: cancel, result: make(chan error, 1)}
	go func() { r.result <- sup.Run(ctx) }()
	synctest.Wait()
	return r
}

// stop cancels the Supervisor and returns what Run returned.
func (r *running) stop() error {
	r.t.Helper()
	r.cancel()
	return r.exited()
}

// exited returns what Run returned and fails the test if it is still going.
func (r *running) exited() error {
	r.t.Helper()
	synctest.Wait()
	select {
	case err := <-r.result:
		return err
	default:
		r.t.Fatal("Run() has not returned")
		return nil
	}
}

func (r *running) mustBeRunning() {
	r.t.Helper()
	synctest.Wait()
	select {
	case err := <-r.result:
		r.t.Fatalf("Run() returned %v, want it to keep going", err)
	default:
	}
}

// advance lets fake time pass and waits for everything it triggers.
func advance(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func expectCalls(t *testing.T, e *engine, call string, want int) {
	t.Helper()
	if got := e.calls(call); got != want {
		t.Errorf("%d %q calls, want %d", got, call, want)
	}
}

var (
	errRefused = errors.New("connection refused")
	errTimeout = fmt.Errorf("request cancelled: %w", context.DeadlineExceeded)
)

func TestSubscribesBeforeFirstSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{}
		r := start(t, e)

		want := []string{"session", "ping", "subscribe", "snapshot", "apply"}
		e.mu.Lock()
		got := slices.Clone(e.journal)
		e.mu.Unlock()
		if !slices.Equal(got, want) {
			t.Errorf("calls = %v, want %v", got, want)
		}

		if err := r.stop(); err != nil {
			t.Errorf("Run() = %v after cancellation, want nil", err)
		}
		expectCalls(t, e, "closeall", 1)
		expectCalls(t, e, "close", 1)
		if e.firstStream().ctx.Err() == nil {
			t.Error("the subscription outlived the Supervisor")
		}
	})
}

func TestStartWithoutSocket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{socketGone: true}
		r := start(t, e)

		if err := r.exited(); err != nil {
			t.Errorf("Run() = %v, want nil", err)
		}
		expectCalls(t, e, "session", 0)
	})
}

func TestEngineSilentAtStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{pingErr: errRefused}
		r := start(t, e)

		// Ten seconds of pings per attempt, then pauses of 1, 2, 4 and 8
		// seconds: attempts begin at 0, 11, 23, 37 and 55 seconds.
		advance(time.Minute)
		r.mustBeRunning()
		expectCalls(t, e, "session", 5)
		expectCalls(t, e, "subscribe", 0)

		e.set(func(e *engine) { e.pingErr = nil })
		advance(time.Second)
		expectCalls(t, e, "subscribe", 1)
		expectCalls(t, e, "apply", 1)

		if err := r.stop(); err != nil {
			t.Errorf("Run() = %v, want nil", err)
		}
	})
}

func TestStreamLossWithSuccessfulReconnect(t *testing.T) {
	for name, streamErr := range map[string]error{"error": errRefused, "clean end": nil} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := &engine{}
				r := start(t, e)

				advance(15 * time.Second)
				e.firstStream().end(streamErr)

				// One immediate attempt, and the sockets were never closed.
				expectCalls(t, e, "session", 2)
				expectCalls(t, e, "subscribe", 2)
				expectCalls(t, e, "apply", 2)
				expectCalls(t, e, "closeall", 0)
				expectCalls(t, e, "close", 1)
				r.mustBeRunning()
			})
		})
	}
}

func TestStreamLossWithFailedReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{}
		r := start(t, e)

		advance(15 * time.Second)
		e.set(func(e *engine) { e.pingErr = errRefused })
		e.firstStream().end(errRefused)

		// The immediate attempt is under way; the sockets are still open.
		expectCalls(t, e, "session", 2)
		expectCalls(t, e, "closeall", 0)

		// It runs out of pings: now the sockets go, and the pause begins.
		advance(pingWindow)
		expectCalls(t, e, "closeall", 1)
		expectCalls(t, e, "session", 2)

		advance(minBackoff)
		expectCalls(t, e, "session", 3)
		r.mustBeRunning()
	})
}

func TestShortSessionGetsNoImmediateRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{}
		r := start(t, e)

		advance(5 * time.Second)
		e.firstStream().end(errRefused)
		expectCalls(t, e, "closeall", 1)
		expectCalls(t, e, "session", 1)

		advance(minBackoff)
		expectCalls(t, e, "session", 2)
		r.mustBeRunning()
	})
}

func TestWaitingForTheEngineDoesNotCountAsSessionAge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{pingErr: errRefused}
		r := start(t, e)

		// The engine starts answering only at the very end of the window.
		advance(9 * time.Second)
		e.set(func(e *engine) { e.pingErr = nil })
		advance(time.Second)
		expectCalls(t, e, "apply", 1)

		// Fifteen seconds after the first ping, but only five after the
		// first snapshot: this is a short session.
		advance(5 * time.Second)
		e.firstStream().end(errRefused)
		expectCalls(t, e, "closeall", 1)
		expectCalls(t, e, "session", 1)
		r.mustBeRunning()
	})
}

func TestRepeatedLossesBackOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{deadStreams: true}
		r := start(t, e)

		// Every session dies at once. Pauses of 1, 2, 4, 8, 16 and 30
		// seconds put the attempts at 0, 1, 3, 7, 15, 31 and 61 seconds.
		advance(time.Minute)
		expectCalls(t, e, "session", 6)
		advance(time.Second)
		expectCalls(t, e, "session", 7)
		advance(maxBackoff - time.Second)
		expectCalls(t, e, "session", 7)
		advance(time.Second)
		expectCalls(t, e, "session", 8)
		r.mustBeRunning()
	})
}

func TestBackoffResetsAfterLongSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{deadStreams: true}
		r := start(t, e)
		advance(time.Minute) // the pause has grown to 30 seconds

		e.set(func(e *engine) { e.deadStreams = false })
		advance(time.Second) // attempt at 61 s gets a working stream
		sessions := e.calls("session")
		last := e.lastStream()

		advance(minSessionAge)
		last.end(errRefused) // immediate reconnect
		expectCalls(t, e, "session", sessions+1)

		// The new session breaks young: the pause starts from one second.
		advance(time.Second)
		e.lastStream().end(errRefused)
		advance(minBackoff)
		expectCalls(t, e, "session", sessions+2)
		r.mustBeRunning()
	})
}

func TestSocketDisappearsAfterLoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{}
		r := start(t, e)

		advance(15 * time.Second)
		e.set(func(e *engine) { e.pingErr = errRefused })
		e.firstStream().end(errRefused)

		// OrbStack removes the socket two to three seconds after it stops.
		advance(3 * time.Second)
		r.mustBeRunning()
		e.set(func(e *engine) { e.socketGone = true })
		advance(time.Second)

		if err := r.exited(); err != nil {
			t.Errorf("Run() = %v, want nil", err)
		}
		if got := e.calls("ping"); got > 7 {
			t.Errorf("%d pings, want a handful", got)
		}
		expectCalls(t, e, "session", 2)
		expectCalls(t, e, "closeall", 1)
	})
}

func TestDebounce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{}
		r := start(t, e)
		s := e.firstStream()

		// Three events 100 ms apart: one snapshot 200 ms after the last.
		s.fire()
		advance(100 * time.Millisecond)
		s.fire()
		advance(100 * time.Millisecond)
		s.fire()
		advance(debounceQuiet - time.Millisecond)
		expectCalls(t, e, "snapshot", 1)
		advance(time.Millisecond)
		expectCalls(t, e, "snapshot", 2)
		expectCalls(t, e, "apply", 2)
		r.mustBeRunning()
	})
}

func TestDebounceCeiling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{}
		r := start(t, e)
		s := e.firstStream()

		// A steady stream of events never goes quiet; the snapshot is taken
		// one second after the first of them anyway.
		for range 10 {
			s.fire()
			expectCalls(t, e, "snapshot", 1)
			advance(100 * time.Millisecond)
		}
		expectCalls(t, e, "snapshot", 2)
		r.mustBeRunning()
	})
}

func TestTickHealsAndLists(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{}
		r := start(t, e)

		advance(tickInterval)
		expectCalls(t, e, "heal", 1)
		expectCalls(t, e, "list", 1)
		if e.lastIndex("heal") > e.lastIndex("list") {
			t.Error("the list was taken before the local repair")
		}

		// Nothing changed: no snapshot, no new subscription, even after the
		// grace period.
		advance(eventGrace)
		expectCalls(t, e, "snapshot", 1)
		expectCalls(t, e, "subscribe", 1)
		r.mustBeRunning()
	})
}

func TestSilentChangeResubscribes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{state: "v1"}
		r := start(t, e)

		// The containers change and no event says so.
		e.set(func(e *engine) { e.state = "v2" })
		advance(tickInterval)
		expectCalls(t, e, "subscribe", 1)

		advance(eventGrace)
		expectCalls(t, e, "subscribe", 2)
		expectCalls(t, e, "snapshot", 2)
		expectCalls(t, e, "apply", 2)
		if e.lastIndex("subscribe") > e.lastIndex("snapshot") {
			t.Error("the snapshot was taken before the new subscription")
		}
		if !e.logged("event stream may be dead") {
			t.Error("the dead stream was not logged")
		}
		if e.firstStream().ctx.Err() == nil {
			t.Error("the dead subscription was not cancelled")
		}
		// The same session goes on with its sockets.
		expectCalls(t, e, "session", 1)
		expectCalls(t, e, "closeall", 0)

		// The new state is known now: the next tick is quiet.
		advance(tickInterval + eventGrace)
		expectCalls(t, e, "subscribe", 2)
		r.mustBeRunning()
	})
}

func TestLateEventCancelsResubscription(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{state: "v1"}
		r := start(t, e)

		// The list at the tick is ahead of the event, which is still on its
		// way. It arrives so late in the grace period that its debounced
		// snapshot falls after the period has run out: the event itself has
		// to call the alarm off.
		e.set(func(e *engine) { e.state = "v2" })
		advance(tickInterval)
		advance(eventGrace - debounceQuiet/2)
		e.firstStream().fire()
		advance(debounceQuiet / 2)
		expectCalls(t, e, "snapshot", 1)
		expectCalls(t, e, "subscribe", 1)

		advance(debounceQuiet / 2)
		expectCalls(t, e, "snapshot", 2)
		expectCalls(t, e, "subscribe", 1)
		if e.logged("event stream may be dead") {
			t.Error("a live stream was declared dead")
		}
		r.mustBeRunning()
	})
}

func TestTickDuringSnapshotRetryDoesNotBlameTheStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{state: "v1"}
		r := start(t, e)

		// An event announces a change, but its snapshot times out and a
		// retry is scheduled. The tick falls between the two.
		advance(tickInterval - 500*time.Millisecond)
		e.set(func(e *engine) {
			e.state = "v2"
			e.snapshotErr = errTimeout
		})
		e.firstStream().fire()
		advance(debounceQuiet)
		expectCalls(t, e, "snapshot", 2)

		advance(300 * time.Millisecond) // the tick: the list works and differs
		expectCalls(t, e, "list", 1)
		if e.logged("docker answers again") {
			t.Error("a list that got through was taken for a recovery while the snapshot is still due")
		}

		// The retry times out too; the next one, two seconds later, works.
		advance(refreshRetry - 300*time.Millisecond)
		expectCalls(t, e, "snapshot", 3)
		e.set(func(e *engine) { e.snapshotErr = nil })
		advance(2 * refreshRetry)
		expectCalls(t, e, "snapshot", 4)
		expectCalls(t, e, "apply", 2)
		if got := e.logCount("docker answers again"); got != 1 {
			t.Errorf("the recovery was logged %d times, want 1", got)
		}

		// The stream, which did deliver the event, is never blamed, and the
		// session went on with its sockets throughout.
		advance(eventGrace)
		if e.logged("event stream may be dead") {
			t.Error("a live stream was declared dead")
		}
		expectCalls(t, e, "subscribe", 1)
		expectCalls(t, e, "session", 1)
		expectCalls(t, e, "closeall", 0)
		r.mustBeRunning()
	})
}

func TestEventBetweenSubscribeAndFirstSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The reason for subscribing first: a change that happens while the
		// first snapshot is being taken is reported and leads to a second.
		e := &engine{eventOnSubscribe: true}
		r := start(t, e)
		expectCalls(t, e, "snapshot", 1)

		advance(debounceQuiet)
		expectCalls(t, e, "snapshot", 2)
		expectCalls(t, e, "apply", 2)
		r.mustBeRunning()
	})
}

func TestResubscribeKeepsSessionAge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{state: "v1"}
		r := start(t, e)

		e.set(func(e *engine) { e.state = "v2" })
		advance(tickInterval + eventGrace)
		expectCalls(t, e, "subscribe", 2)

		// Three seconds after the resubscription, but half a minute into
		// the session: the loss still earns the immediate reconnect.
		advance(3 * time.Second)
		e.lastStream().end(errRefused)
		expectCalls(t, e, "session", 2)
		expectCalls(t, e, "closeall", 0)
		r.mustBeRunning()
	})
}

func TestResubscribeFailureIsALoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{state: "v1"}
		r := start(t, e)

		e.set(func(e *engine) {
			e.state = "v2"
			e.failSubscribes = 1
		})
		advance(tickInterval + eventGrace)

		// The session is over, but it was old enough: the reconnect is
		// immediate and the sockets were not closed.
		expectCalls(t, e, "session", 2)
		expectCalls(t, e, "subscribe", 3)
		expectCalls(t, e, "closeall", 0)
		r.mustBeRunning()
	})
}

func TestFailedFirstSnapshotOfReconnectClosesSockets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{}
		r := start(t, e)

		advance(15 * time.Second)
		e.set(func(e *engine) { e.snapshotErr = errTimeout })
		e.firstStream().end(errRefused)

		// Nothing is forgiven while a session is being opened, a timeout
		// included: the immediate attempt failed.
		expectCalls(t, e, "session", 2)
		expectCalls(t, e, "closeall", 1)

		advance(minBackoff)
		expectCalls(t, e, "session", 3)
		r.mustBeRunning()
	})
}

func TestRefusedStreamOpensNoSockets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The engine lists containers but ends every event stream at once.
		// Applying the snapshot would open sockets only to close them again.
		e := &engine{deadStreams: true}
		r := start(t, e)
		advance(time.Minute)

		expectCalls(t, e, "snapshot", 6)
		expectCalls(t, e, "apply", 0)
		r.mustBeRunning()
	})
}

func TestSessionFactoryFailureBacksOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{failSessions: 2}
		r := start(t, e)
		expectCalls(t, e, "session", 1)
		expectCalls(t, e, "closeall", 1)

		advance(minBackoff)
		expectCalls(t, e, "session", 2)
		advance(2 * minBackoff)
		expectCalls(t, e, "session", 3)
		expectCalls(t, e, "apply", 1)
		r.mustBeRunning()
	})
}

func TestSocketDisappearsDuringPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{}
		r := start(t, e)

		advance(5 * time.Second)
		e.firstStream().end(errRefused) // a short session: sockets closed, pause
		e.set(func(e *engine) { e.socketGone = true })
		advance(minBackoff)

		if err := r.exited(); err != nil {
			t.Errorf("Run() = %v, want nil", err)
		}
		expectCalls(t, e, "session", 1)
	})
}

func TestCancellationOutsideASession(t *testing.T) {
	t.Run("while waiting for the engine", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := &engine{pingErr: errRefused}
			r := start(t, e)
			advance(3 * time.Second)

			if err := r.stop(); err != nil {
				t.Errorf("Run() = %v, want nil", err)
			}
			expectCalls(t, e, "close", 1)
		})
	})
	t.Run("during the pause", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := &engine{deadStreams: true}
			r := start(t, e)
			advance(20 * time.Second) // deep in a 16-second pause

			sessions := e.calls("session")
			if err := r.stop(); err != nil {
				t.Errorf("Run() = %v, want nil", err)
			}
			expectCalls(t, e, "session", sessions)
		})
	})
}

func TestListTimeoutsNeverEndTheSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// What a sleeping Mac looks like from inside: the event stream stays
		// open while every list request times out, for hours.
		e := &engine{listErr: errTimeout}
		r := start(t, e)

		advance(20 * tickInterval)
		expectCalls(t, e, "list", 20)
		expectCalls(t, e, "session", 1)
		expectCalls(t, e, "closeall", 0)
		if got := e.logCount("docker does not answer in time"); got != 1 {
			t.Errorf("the silence was logged %d times, want 1", got)
		}

		e.set(func(e *engine) { e.listErr = nil })
		advance(tickInterval)
		if got := e.logCount("docker answers again"); got != 1 {
			t.Errorf("the recovery was logged %d times, want 1", got)
		}

		// A new silence is a new period and is reported again.
		e.set(func(e *engine) { e.listErr = errTimeout })
		advance(2 * tickInterval)
		if got := e.logCount("docker does not answer in time"); got != 2 {
			t.Errorf("silences were logged %d times, want 2", got)
		}
		expectCalls(t, e, "session", 1)
		expectCalls(t, e, "closeall", 0)
		r.mustBeRunning()
	})
}

func TestLossDuringSilenceIsStillALoss(t *testing.T) {
	t.Run("the stream ends", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := &engine{listErr: errTimeout}
			r := start(t, e)
			advance(2 * tickInterval)
			expectCalls(t, e, "session", 1)

			e.firstStream().end(nil)
			expectCalls(t, e, "session", 2)
			r.mustBeRunning()
		})
	})
	t.Run("a call fails outright", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := &engine{listErr: errTimeout}
			r := start(t, e)
			advance(2 * tickInterval)
			expectCalls(t, e, "session", 1)

			e.set(func(e *engine) { e.listErr = errRefused })
			advance(tickInterval)
			expectCalls(t, e, "session", 2)
			r.mustBeRunning()
		})
	})
}

func TestListTransportErrorIsALoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{listErr: errRefused}
		r := start(t, e)

		advance(tickInterval)
		expectCalls(t, e, "session", 2)
		r.mustBeRunning()
	})
}

func TestSnapshotTimeoutIsRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{}
		r := start(t, e)

		e.set(func(e *engine) { e.snapshotErr = errTimeout })
		e.firstStream().fire()
		advance(debounceQuiet)
		expectCalls(t, e, "snapshot", 2)
		expectCalls(t, e, "apply", 1)
		expectCalls(t, e, "session", 1)

		e.set(func(e *engine) { e.snapshotErr = nil })
		advance(refreshRetry)
		expectCalls(t, e, "snapshot", 3)
		expectCalls(t, e, "apply", 2)
		expectCalls(t, e, "session", 1)
		expectCalls(t, e, "closeall", 0)
		r.mustBeRunning()
	})
}

func TestSnapshotTransportErrorIsALoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{}
		r := start(t, e)
		advance(15 * time.Second)

		// Only a timeout is forgiven: an outright failure ends the session.
		e.set(func(e *engine) { e.snapshotErr = errRefused })
		e.firstStream().fire()
		advance(debounceQuiet)
		expectCalls(t, e, "session", 2)
		r.mustBeRunning()
	})
}

func TestEventDuringRetryTakesTheSnapshotSooner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{}
		r := start(t, e)

		// Three timeouts in a row: the next retry is four seconds away.
		e.set(func(e *engine) { e.snapshotErr = errTimeout })
		e.firstStream().fire()
		advance(debounceQuiet + 3*time.Second)
		expectCalls(t, e, "snapshot", 4)

		// A new event does not wait for it.
		e.set(func(e *engine) { e.snapshotErr = nil })
		e.firstStream().fire()
		advance(debounceQuiet)
		expectCalls(t, e, "snapshot", 5)
		expectCalls(t, e, "apply", 2)

		// And the retry it replaced never fires.
		advance(maxRefreshRetry)
		expectCalls(t, e, "snapshot", 5)
		r.mustBeRunning()
	})
}

func TestListAndSnapshotTimingOutTogether(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{}
		r := start(t, e)
		advance(tickInterval - time.Second)

		e.set(func(e *engine) {
			e.snapshotErr = errTimeout
			e.listErr = errTimeout
		})
		e.firstStream().fire()
		advance(3 * tickInterval)
		expectCalls(t, e, "session", 1)
		expectCalls(t, e, "closeall", 0)
		if got := e.logCount("docker does not answer in time"); got != 1 {
			t.Errorf("the silence was logged %d times, want 1", got)
		}

		// The list recovers first. That alone is not a recovery: the
		// snapshot is what the sockets are waiting for.
		e.set(func(e *engine) { e.listErr = nil })
		advance(tickInterval)
		if e.logged("docker answers again") {
			t.Error("a recovery was logged while the snapshot still times out")
		}

		e.set(func(e *engine) { e.snapshotErr = nil })
		advance(maxRefreshRetry)
		expectCalls(t, e, "apply", 2)
		if got := e.logCount("docker answers again"); got != 1 {
			t.Errorf("the recovery was logged %d times, want 1", got)
		}
		r.mustBeRunning()
	})
}

func TestChangeMissedDuringSilenceIsCaughtAfterwards(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The night as it is meant to go: the engine is frozen, the stream
		// dies quietly, a container changes, the engine comes back.
		e := &engine{state: "v1", listErr: errTimeout}
		r := start(t, e)
		advance(5 * tickInterval)

		e.set(func(e *engine) {
			e.state = "v2"
			e.listErr = nil
		})
		advance(tickInterval)
		if got := e.logCount("docker answers again"); got != 1 {
			t.Errorf("the recovery was logged %d times, want 1", got)
		}
		expectCalls(t, e, "subscribe", 1)

		advance(eventGrace)
		expectCalls(t, e, "subscribe", 2)
		expectCalls(t, e, "apply", 2)
		expectCalls(t, e, "session", 1)
		expectCalls(t, e, "closeall", 0)
		r.mustBeRunning()
	})
}

func TestResubscribeTimeoutIsForgiven(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{state: "v1"}
		r := start(t, e)

		e.set(func(e *engine) {
			e.state = "v2"
			e.subscribeErr = errTimeout
		})
		advance(tickInterval + eventGrace)
		expectCalls(t, e, "subscribe", 2)
		expectCalls(t, e, "session", 1)
		expectCalls(t, e, "closeall", 0)
		if e.firstStream().ctx.Err() != nil {
			t.Error("the old subscription was cancelled although the new one never came up")
		}

		// The next tick sees the same difference and tries again.
		e.set(func(e *engine) { e.subscribeErr = nil })
		advance(tickInterval)
		expectCalls(t, e, "subscribe", 3)
		expectCalls(t, e, "apply", 2)
		expectCalls(t, e, "session", 1)
		r.mustBeRunning()
	})
}

func TestSilentChangeWhoseSnapshotTimesOutIsRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{state: "v1"}
		r := start(t, e)

		e.set(func(e *engine) {
			e.state = "v2"
			e.snapshotErr = errTimeout
		})
		advance(tickInterval + eventGrace)
		expectCalls(t, e, "subscribe", 2)
		expectCalls(t, e, "snapshot", 2)
		expectCalls(t, e, "session", 1)

		e.set(func(e *engine) { e.snapshotErr = nil })
		advance(refreshRetry)
		expectCalls(t, e, "snapshot", 3)
		expectCalls(t, e, "apply", 2)
		expectCalls(t, e, "subscribe", 2)
		if got := e.logCount("event stream may be dead"); got != 1 {
			t.Errorf("the dead stream was reported %d times, want 1", got)
		}
		expectCalls(t, e, "session", 1)
		expectCalls(t, e, "closeall", 0)
		r.mustBeRunning()
	})
}

func TestSnapshotRetriesBackOffAndNeverEndTheSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{}
		r := start(t, e)

		e.set(func(e *engine) { e.snapshotErr = errTimeout })
		e.firstStream().fire()
		advance(debounceQuiet)
		expectCalls(t, e, "snapshot", 2)

		// Retries after 1, 2, 4, 8 and 16 seconds, then every 30.
		want := 2
		for _, pause := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
			advance(pause*time.Second - time.Millisecond)
			expectCalls(t, e, "snapshot", want)
			advance(time.Millisecond)
			want++
			expectCalls(t, e, "snapshot", want)
		}
		expectCalls(t, e, "apply", 1)
		expectCalls(t, e, "session", 1)
		expectCalls(t, e, "closeall", 0)
		if got := e.logCount("docker does not answer in time"); got != 1 {
			t.Errorf("the silence was logged %d times, want 1", got)
		}

		e.set(func(e *engine) { e.snapshotErr = nil })
		advance(maxRefreshRetry)
		expectCalls(t, e, "apply", 2)
		if got := e.logCount("docker answers again"); got != 1 {
			t.Errorf("the recovery was logged %d times, want 1", got)
		}

		// After a recovery the pause starts from one second again.
		snapshots := e.calls("snapshot")
		e.set(func(e *engine) { e.snapshotErr = errTimeout })
		e.firstStream().fire()
		advance(debounceQuiet)
		expectCalls(t, e, "snapshot", snapshots+1)
		advance(refreshRetry)
		expectCalls(t, e, "snapshot", snapshots+2)
		r.mustBeRunning()
	})
}

func TestReconcilerErrorStopsRun(t *testing.T) {
	baseLost := fmt.Errorf("%w: locked by another process", reconcile.ErrBaseLost)

	t.Run("heal", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := &engine{}
			r := start(t, e)

			e.set(func(e *engine) { e.healErr = baseLost })
			advance(tickInterval)
			if err := r.exited(); !errors.Is(err, reconcile.ErrBaseLost) {
				t.Errorf("Run() = %v, want ErrBaseLost", err)
			}
			expectCalls(t, e, "closeall", 1)
			expectCalls(t, e, "close", 1)
		})
	})
	t.Run("first apply", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := &engine{applyErr: baseLost}
			r := start(t, e)

			if err := r.exited(); !errors.Is(err, reconcile.ErrBaseLost) {
				t.Errorf("Run() = %v, want ErrBaseLost", err)
			}
		})
	})
	t.Run("apply after an event", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := &engine{}
			r := start(t, e)

			e.set(func(e *engine) { e.applyErr = baseLost })
			e.firstStream().fire()
			advance(debounceQuiet)
			if err := r.exited(); !errors.Is(err, reconcile.ErrBaseLost) {
				t.Errorf("Run() = %v, want ErrBaseLost", err)
			}
		})
	})
}

func TestSubscribeFailureIsALoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &engine{subscribeErr: errRefused}
		r := start(t, e)

		expectCalls(t, e, "snapshot", 0)
		expectCalls(t, e, "closeall", 1)
		advance(minBackoff)
		expectCalls(t, e, "session", 2)
		r.mustBeRunning()
	})
}
