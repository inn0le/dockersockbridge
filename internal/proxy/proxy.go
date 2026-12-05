// Package proxy bridges one Unix socket to one TCP address at layer 4.
package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inn0le/dockersockbridge/internal/fsutil"
)

const (
	socketMode = 0o600

	// dialTimeout bounds the connect to a published port. The target is a
	// local address, so a connect that takes longer than this is stuck.
	dialTimeout = 5 * time.Second

	// Accept errors other than "listener closed" (for example running out
	// of file descriptors) are usually transient, so the loop retries with a
	// growing pause instead of spinning.
	minAcceptBackoff = 5 * time.Millisecond
	maxAcceptBackoff = time.Second
	// maxAcceptFailures is the number of consecutive Accept errors after
	// which the bridge stops accepting and reports itself dead, so that its
	// owner can replace it.
	maxAcceptFailures = 10
)

type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// Bridge accepts connections on a Unix socket and pipes each one to a TCP
// target.
//
// Goroutines: one accept loop, one goroutine per connection (which runs two
// copy goroutines and waits for them) and one watcher that closes Done. The
// accept loop ends when the listener is closed by Retire or Close, or after
// too many Accept errors. Connection goroutines end when both directions are
// finished or when Close tears the connections down.
type Bridge struct {
	path   string
	target string
	id     fsutil.FileID
	ln     net.Listener
	dial   dialFunc
	logger *slog.Logger

	// ctx is the lifetime of the bridge's connections; Close cancels it.
	ctx    context.Context
	cancel context.CancelFunc

	accepting atomic.Bool
	// upstreamDown is set while connects to the target fail; it limits the
	// log to one line per outage.
	upstreamDown atomic.Bool

	stopOnce  sync.Once
	closeOnce sync.Once
	closeErr  error
	wg        sync.WaitGroup
	done      chan struct{}

	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{}
}

// Listen binds a Unix socket at path and starts proxying connections to
// target ("host:port"). The file must not exist. ctx bounds only the bind:
// the bridge lives until Close.
func Listen(ctx context.Context, path, target string, logger *slog.Logger) (*Bridge, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "unix", path)
	if err != nil {
		return nil, fmt.Errorf("binding socket: %w", err)
	}
	// Go would unlink the path when the listener closes, even if by then the
	// path holds somebody else's socket. The bridge removes its file itself.
	if unixLn, ok := ln.(*net.UnixListener); ok {
		unixLn.SetUnlinkOnClose(false)
	}
	id, err := prepareSocket(path)
	if err != nil {
		return nil, errors.Join(err, ln.Close(), discard(path))
	}
	var dialer net.Dialer
	return newBridge(ln, path, target, id, dialer.DialContext, logger), nil
}

// discard removes the socket file of a bind that is being abandoned. The file
// may already be gone, which is as good.
func discard(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("removing socket: %w", err)
	}
	return nil
}

func prepareSocket(path string) (fsutil.FileID, error) {
	if err := os.Chmod(path, socketMode); err != nil {
		return fsutil.FileID{}, fmt.Errorf("setting socket mode: %w", err)
	}
	id, err := fsutil.LstatID(path)
	if err != nil {
		return fsutil.FileID{}, fmt.Errorf("inspecting socket: %w", err)
	}
	return id, nil
}

func newBridge(ln net.Listener, path, target string, id fsutil.FileID, dial dialFunc, logger *slog.Logger) *Bridge {
	ctx, cancel := context.WithCancel(context.Background())
	b := &Bridge{
		path:   path,
		target: target,
		id:     id,
		ln:     ln,
		dial:   dial,
		logger: logger.With("socket", path, "target", target),
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
		conns:  make(map[net.Conn]struct{}),
	}
	b.accepting.Store(true)
	b.wg.Add(1)
	go b.acceptLoop()
	go func() {
		b.wg.Wait()
		close(b.done)
	}()
	return b
}

// Path returns the socket path given to Listen.
func (b *Bridge) Path() string { return b.path }

// Target returns the TCP address connections are forwarded to.
func (b *Bridge) Target() string { return b.target }

// FileID identifies the socket file this bridge created.
func (b *Bridge) FileID() fsutil.FileID { return b.id }

// Alive reports whether the bridge still accepts new connections.
func (b *Bridge) Alive() bool { return b.accepting.Load() }

// Done is closed once the listener is closed and no connection remains.
func (b *Bridge) Done() <-chan struct{} { return b.done }

// Retire stops accepting new connections but lets the active ones finish.
// The socket file is left alone: by the time a bridge is retired the path may
// already belong to its replacement.
func (b *Bridge) Retire() {
	b.stopAccepting()
}

// Close stops the bridge: it closes the listener and every active connection,
// removes the socket file if it is still the one this bridge created, and
// waits for all goroutines. It is safe to call after Retire and more than
// once.
func (b *Bridge) Close() error {
	b.closeOnce.Do(func() {
		b.cancel()
		b.stopAccepting()
		for _, conn := range b.drainConns() {
			b.closeConn(conn)
		}
		b.closeErr = b.removeFile()
		b.wg.Wait()
	})
	return b.closeErr
}

func (b *Bridge) stopAccepting() {
	b.stopOnce.Do(func() {
		b.accepting.Store(false)
		if err := b.ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			b.logger.Warn("closing listener failed", "error", err)
		}
	})
}

// removeFile deletes the socket file only while its device and inode match
// the file created by this bridge. After an external delete or a Retire the
// same path can hold a newer socket, which must survive.
func (b *Bridge) removeFile() error {
	id, err := fsutil.LstatID(b.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspecting socket before removal: %w", err)
	}
	if id != b.id {
		return nil
	}
	if err := os.Remove(b.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("removing socket: %w", err)
	}
	return nil
}

func (b *Bridge) acceptLoop() {
	defer b.wg.Done()
	defer b.stopAccepting()

	failures := 0
	delay := minAcceptBackoff
	for {
		conn, err := b.ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			failures++
			if failures >= maxAcceptFailures {
				b.logger.Error("accept keeps failing, bridge stopped", "error", err)
				return
			}
			b.logger.Warn("accept failed", "error", err, "retry_in", delay)
			if !b.pause(delay) {
				return
			}
			delay = min(delay*2, maxAcceptBackoff)
			continue
		}
		failures = 0
		delay = minAcceptBackoff

		if !b.track(conn) {
			b.closeConn(conn)
			continue
		}
		b.wg.Add(1)
		go b.serve(conn)
	}
}

// pause waits for d and reports false if the bridge was closed meanwhile.
func (b *Bridge) pause(d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-b.ctx.Done():
		return false
	}
}

func (b *Bridge) serve(client net.Conn) {
	defer b.wg.Done()
	defer b.forget(client)

	dialCtx, cancel := context.WithTimeout(b.ctx, dialTimeout)
	upstream, err := b.dial(dialCtx, "tcp", b.target)
	cancel()
	if err != nil {
		// A client that polls a container which is still starting would
		// otherwise write a line per attempt.
		if b.ctx.Err() == nil && b.upstreamDown.CompareAndSwap(false, true) {
			b.logger.Warn("connecting to the container port failed; staying quiet until it answers", "error", err)
		}
		return
	}
	if b.upstreamDown.CompareAndSwap(true, false) {
		b.logger.Info("the container port answers again")
	}
	if !b.track(upstream) {
		b.closeConn(upstream)
		return
	}
	defer b.forget(upstream)

	var pipes sync.WaitGroup
	pipes.Go(func() { b.pipe(upstream, client) })
	pipes.Go(func() { b.pipe(client, upstream) })
	pipes.Wait()
}

// pipe copies src to dst. A clean end of src is passed on as a half-close so
// that the opposite direction keeps working (a client may shut down its
// write side and still wait for the reply). Any error tears down both
// connections: otherwise the opposite copy could block forever.
func (b *Bridge) pipe(dst, src net.Conn) {
	_, err := io.Copy(dst, src)
	if err == nil {
		if half, ok := dst.(interface{ CloseWrite() error }); ok && half.CloseWrite() == nil {
			return
		}
	}
	b.closeConn(dst)
	b.closeConn(src)
}

// track registers a connection so that Close can interrupt it. It reports
// false when the bridge is already closed.
func (b *Bridge) track(conn net.Conn) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return false
	}
	b.conns[conn] = struct{}{}
	return true
}

func (b *Bridge) forget(conn net.Conn) {
	b.mu.Lock()
	delete(b.conns, conn)
	b.mu.Unlock()
	b.closeConn(conn)
}

func (b *Bridge) drainConns() []net.Conn {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	conns := make([]net.Conn, 0, len(b.conns))
	for conn := range b.conns {
		conns = append(conns, conn)
	}
	return conns
}

// closeConn closes a connection that may already be closed by the other
// direction or by Close; only unexpected errors are worth a log line.
func (b *Bridge) closeConn(conn net.Conn) {
	if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		b.logger.Debug("closing connection failed", "error", err)
	}
}
