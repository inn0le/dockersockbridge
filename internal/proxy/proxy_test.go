package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const testTimeout = 5 * time.Second

func testLogger(t *testing.T) *slog.Logger {
	t.Helper()
	return slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// socketPath returns a short path for a socket. t.TempDir() is too long for
// the 103-byte limit on socket paths.
func socketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sb")
	if err != nil {
		t.Fatalf("creating temp dir: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("removing temp dir: %v", err)
		}
	})
	return filepath.Join(dir, "x.sock")
}

// upstream starts a TCP server that hands every accepted connection to
// handle, and returns its address.
func upstream(t *testing.T, handle func(conn *net.TCPConn)) string {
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
			go handle(conn.(*net.TCPConn))
		}
	}()
	t.Cleanup(func() {
		if err := ln.Close(); err != nil {
			t.Errorf("closing upstream: %v", err)
		}
		<-done
	})
	return ln.Addr().String()
}

func echo(conn *net.TCPConn) {
	defer conn.Close() //nolint:errcheck // test helper
	_, _ = io.Copy(conn, conn)
}

func listen(t *testing.T, path, target string) *Bridge {
	t.Helper()
	bridge, err := Listen(t.Context(), path, target, testLogger(t))
	if err != nil {
		t.Fatalf("Listen(): %v", err)
	}
	t.Cleanup(func() {
		if err := bridge.Close(); err != nil {
			t.Errorf("Close(): %v", err)
		}
	})
	return bridge
}

func dial(t *testing.T, path string) *net.UnixConn {
	t.Helper()
	conn, err := net.DialTimeout("unix", path, testTimeout)
	if err != nil {
		t.Fatalf("connecting to the socket: %v", err)
	}
	t.Cleanup(func() {
		if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Errorf("closing client connection: %v", err)
		}
	})
	if err := conn.SetDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatalf("setting deadline: %v", err)
	}
	return conn.(*net.UnixConn)
}

func roundTrip(t *testing.T, conn net.Conn, message string) {
	t.Helper()
	if _, err := conn.Write([]byte(message)); err != nil {
		t.Fatalf("writing: %v", err)
	}
	got := make([]byte, len(message))
	if _, err := io.ReadFull(conn, got); err != nil {
		t.Fatalf("reading: %v", err)
	}
	if string(got) != message {
		t.Fatalf("read %q, want %q", got, message)
	}
}

func waitDone(t *testing.T, bridge *Bridge) {
	t.Helper()
	select {
	case <-bridge.Done():
	case <-time.After(testTimeout):
		t.Fatal("Done() was not closed in time")
	}
}

func TestEcho(t *testing.T) {
	path := socketPath(t)
	bridge := listen(t, path, upstream(t, echo))

	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	if info.Mode()&fs.ModeSocket == 0 || info.Mode().Perm() != 0o600 {
		t.Errorf("socket has mode %v, want a socket with 0600", info.Mode())
	}
	if !bridge.Alive() {
		t.Error("Alive() = false for a fresh bridge")
	}

	roundTrip(t, dial(t, path), "hello")
	roundTrip(t, dial(t, path), "again")
}

func TestHalfClose(t *testing.T) {
	path := socketPath(t)
	// The upstream answers only after it has seen the end of the request, so
	// the reply arrives only if the half-close is passed through and the
	// opposite direction stays open.
	target := upstream(t, func(conn *net.TCPConn) {
		defer conn.Close() //nolint:errcheck // test helper
		request, err := io.ReadAll(conn)
		if err != nil {
			return
		}
		_, _ = conn.Write(bytes.ToUpper(request))
	})
	listen(t, path, target)

	conn := dial(t, path)
	if _, err := conn.Write([]byte("request")); err != nil {
		t.Fatalf("writing: %v", err)
	}
	if err := conn.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite(): %v", err)
	}
	reply, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("reading the reply: %v", err)
	}
	if string(reply) != "REQUEST" {
		t.Errorf("reply = %q, want %q", reply, "REQUEST")
	}
}

func TestUpstreamRefused(t *testing.T) {
	// Reserve a port and release it, so that nothing listens there.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	target := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}

	path := socketPath(t)
	bridge := listen(t, path, target)

	conn := dial(t, path)
	if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("Read() = %v, want io.EOF", err)
	}
	if !bridge.Alive() {
		t.Error("a refused upstream stopped the bridge")
	}
}

func TestCloseWithActiveConnection(t *testing.T) {
	path := socketPath(t)
	bridge := listen(t, path, upstream(t, echo))

	conn := dial(t, path)
	roundTrip(t, conn, "hello")

	if err := bridge.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Error("the connection survived Close()")
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the socket file is still there: %v", err)
	}
	if bridge.Alive() {
		t.Error("Alive() = true after Close()")
	}
	waitDone(t, bridge)
}

func TestRetire(t *testing.T) {
	path := socketPath(t)
	bridge := listen(t, path, upstream(t, echo))

	conn := dial(t, path)
	roundTrip(t, conn, "before")

	bridge.Retire()
	if bridge.Alive() {
		t.Error("Alive() = true after Retire()")
	}
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("Retire() removed the socket file: %v", err)
	}
	if late, err := net.DialTimeout("unix", path, testTimeout); err == nil {
		t.Errorf("a new connection was accepted after Retire(): %v", late.Close())
	}

	roundTrip(t, conn, "after")
	select {
	case <-bridge.Done():
		t.Fatal("Done() is closed while a connection is active")
	default:
	}

	if err := conn.Close(); err != nil {
		t.Fatalf("closing the connection: %v", err)
	}
	waitDone(t, bridge)
}

func TestCloseAfterRetireDropsConnections(t *testing.T) {
	path := socketPath(t)
	bridge := listen(t, path, upstream(t, echo))

	conn := dial(t, path)
	roundTrip(t, conn, "hello")
	bridge.Retire()

	if err := bridge.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Error("the connection survived Close()")
	}
	waitDone(t, bridge)
}

func TestCloseKeepsForeignFile(t *testing.T) {
	t.Run("regular file", func(t *testing.T) {
		path := socketPath(t)
		bridge := listen(t, path, upstream(t, echo))

		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("not ours"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := bridge.Close(); err != nil {
			t.Fatalf("Close(): %v", err)
		}
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("Close() removed a file it did not create: %v", err)
		}
	})
	t.Run("socket of the replacement", func(t *testing.T) {
		path := socketPath(t)
		target := upstream(t, echo)
		old := listen(t, path, target)

		old.Retire()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		listen(t, path, target)

		if err := old.Close(); err != nil {
			t.Fatalf("Close(): %v", err)
		}
		roundTrip(t, dial(t, path), "still served")
	})
}

func TestListenFailsOnExistingFile(t *testing.T) {
	path := socketPath(t)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	bridge, err := Listen(context.Background(), path, "127.0.0.1:1", testLogger(t))
	if err == nil {
		t.Fatalf("Listen() on an existing file succeeded: %v", bridge.Close())
	}
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("a failed Listen() removed the existing file: %v", err)
	}
}
