package proxy

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/inn0le/dockersockbridge/internal/fsutil"
)

// script is what a scripted listener hands out.
type script struct {
	// queue delivers connections once the failures are used up.
	queue chan net.Conn
	// closed is closed by the listener's Close.
	closed chan struct{}
}

// scriptedListener returns a listener mock whose Accept fails the given
// number of times and then hands out queued connections until it is closed.
func scriptedListener(failures int32) (*MockListener, script) {
	s := script{queue: make(chan net.Conn), closed: make(chan struct{})}
	var (
		left      atomic.Int32
		closeOnce sync.Once
	)
	left.Store(failures)
	return &MockListener{
		AcceptFunc: func() (net.Conn, error) {
			select {
			case <-s.closed:
				return nil, net.ErrClosed
			default:
			}
			if left.Add(-1) >= 0 {
				return nil, errors.New("too many open files")
			}
			select {
			case conn := <-s.queue:
				return conn, nil
			case <-s.closed:
				return nil, net.ErrClosed
			}
		},
		CloseFunc: func() error {
			closeOnce.Do(func() { close(s.closed) })
			return nil
		},
	}, s
}

const missingPath = "/nonexistent/dockersockbridge/x.sock"

func TestAcceptGivesUpAfterRepeatedErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ln, s := scriptedListener(maxAcceptFailures * 2)
		noDial := func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("unexpected dial")
		}
		bridge := newBridge(ln, missingPath, "127.0.0.1:1", fsutil.FileID{}, noDial, testLogger(t))

		<-bridge.Done()
		if bridge.Alive() {
			t.Error("Alive() = true after the accept loop gave up")
		}
		if got := len(ln.AcceptCalls()); got != maxAcceptFailures {
			t.Errorf("Accept() was called %d times, want %d", got, maxAcceptFailures)
		}
		select {
		case <-s.closed:
		default:
			t.Error("the listener was left open")
		}
		if err := bridge.Close(); err != nil {
			t.Errorf("Close(): %v", err)
		}
	})
}

func TestAcceptRecoversFromTransientErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ln, s := scriptedListener(maxAcceptFailures - 1)
		upstreamNear, upstreamFar := net.Pipe()
		dial := func(context.Context, string, string) (net.Conn, error) {
			return upstreamNear, nil
		}
		bridge := newBridge(ln, missingPath, "127.0.0.1:1", fsutil.FileID{}, dial, testLogger(t))

		clientNear, clientFar := net.Pipe()
		s.queue <- clientFar
		if !bridge.Alive() {
			t.Fatal("Alive() = false after transient accept errors")
		}

		go func() {
			if _, err := clientNear.Write([]byte("ping")); err != nil {
				t.Errorf("writing: %v", err)
			}
		}()
		got := make([]byte, 4)
		if _, err := io.ReadFull(upstreamFar, got); err != nil {
			t.Fatalf("reading on the upstream side: %v", err)
		}
		if string(got) != "ping" {
			t.Errorf("upstream received %q, want %q", got, "ping")
		}

		if err := bridge.Close(); err != nil {
			t.Errorf("Close(): %v", err)
		}
		<-bridge.Done()
		for _, conn := range []net.Conn{clientNear, upstreamFar} {
			if err := conn.Close(); err != nil {
				t.Errorf("closing pipe: %v", err)
			}
		}
	})
}
