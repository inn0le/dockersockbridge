package docker

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/image"
)

const testTimeout = 5 * time.Second

// engine is a minimal Docker Engine API served over a Unix socket.
type engine struct {
	socket string

	mu         sync.Mutex
	containers []container.Summary
	inspects   map[string]container.InspectResponse
	images     map[string]image.InspectResponse
	// hang lists endpoints ("ping", "list", "events") that never answer.
	hang     map[string]bool
	events   http.HandlerFunc
	requests []string

	// release unblocks hanging handlers when the test ends.
	release chan struct{}
}

var versionPrefix = regexp.MustCompile(`^/v[0-9]+\.[0-9]+`)

func startEngine(t *testing.T) *engine {
	t.Helper()
	dir, err := os.MkdirTemp("", "sb")
	if err != nil {
		t.Fatalf("creating temp dir: %v", err)
	}
	e := &engine{
		socket:   filepath.Join(dir, "docker.sock"),
		inspects: make(map[string]container.InspectResponse),
		images:   make(map[string]image.InspectResponse),
		hang:     make(map[string]bool),
		release:  make(chan struct{}),
	}
	ln, err := net.Listen("unix", e.socket)
	if err != nil {
		t.Fatalf("listening on the fake docker socket: %v", err)
	}
	srv := &http.Server{Handler: e, ReadHeaderTimeout: testTimeout}
	served := make(chan struct{})
	go func() {
		defer close(served)
		// Serve always returns an error; after Close it is ErrServerClosed.
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		close(e.release)
		if err := srv.Close(); err != nil {
			t.Errorf("closing the fake engine: %v", err)
		}
		<-served
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("removing temp dir: %v", err)
		}
	})
	return e
}

func (e *engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := versionPrefix.ReplaceAllString(r.URL.Path, "")
	e.mu.Lock()
	e.requests = append(e.requests, path)
	e.mu.Unlock()

	switch {
	case path == "/_ping":
		e.respond(w, r, "ping", func() {
			w.Header().Set("Api-Version", "1.57")
			w.WriteHeader(http.StatusOK)
		})
	case path == "/containers/json":
		e.respond(w, r, "list", func() {
			e.mu.Lock()
			defer e.mu.Unlock()
			writeJSON(w, e.containers)
		})
	case path == "/events":
		e.respond(w, r, "events", func() { e.eventsHandler()(w, r) })
	case strings.HasPrefix(path, "/containers/"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/json")
		e.respond(w, r, "inspect", func() {
			e.mu.Lock()
			defer e.mu.Unlock()
			lookup(w, e.inspects, id)
		})
	case strings.HasPrefix(path, "/images/"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/images/"), "/json")
		e.respond(w, r, "image", func() {
			e.mu.Lock()
			defer e.mu.Unlock()
			lookup(w, e.images, id)
		})
	default:
		http.NotFound(w, r)
	}
}

func (e *engine) respond(_ http.ResponseWriter, r *http.Request, endpoint string, answer func()) {
	e.mu.Lock()
	hang := e.hang[endpoint]
	e.mu.Unlock()
	if hang {
		select {
		case <-r.Context().Done():
		case <-e.release:
		}
		return
	}
	answer()
}

func (e *engine) eventsHandler() http.HandlerFunc {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.events != nil {
		return e.events
	}
	// By default the stream stays open and silent.
	return func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		flush(w)
		select {
		case <-r.Context().Done():
		case <-e.release:
		}
	}
}

func (e *engine) set(change func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	change()
}

func (e *engine) count(prefix string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, path := range e.requests {
		if strings.HasPrefix(path, prefix) {
			n++
		}
	}
	return n
}

func lookup[T any](w http.ResponseWriter, items map[string]T, id string) {
	item, ok := items[id]
	if !ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"no such object: ` + id + `"}`))
		return
	}
	writeJSON(w, item)
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		panic(err)
	}
}

func flush(w http.ResponseWriter) {
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func newTestClient(t *testing.T, socket string) *Client {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(t.Output(), nil))
	c, err := New(socket, logger)
	if err != nil {
		t.Fatalf("New(): %v", err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("Close(): %v", err)
		}
	})
	return c
}

func shortTimeouts() timeouts {
	return timeouts{
		ping:      200 * time.Millisecond,
		call:      200 * time.Millisecond,
		snapshot:  400 * time.Millisecond,
		subscribe: 200 * time.Millisecond,
	}
}

const (
	imageID     = "sha256:1111"
	startedText = "2026-12-05T09:30:00.123456789Z"
)

func labelled(id, name string, labels map[string]string) container.Summary {
	s := container.Summary{
		ID:      id,
		Names:   []string{"/" + name},
		ImageID: imageID,
		Labels:  labels,
		Status:  "Up 5 minutes",
		Created: 1_800_000_000,
		Ports: []container.PortSummary{
			{IP: netip.MustParseAddr("127.0.0.1"), PrivatePort: 5432, PublicPort: 55432, Type: "tcp"},
		},
	}
	s.HostConfig.NetworkMode = "bridge"
	return s
}

func runningInspect(id string) container.InspectResponse {
	return container.InspectResponse{ID: id, State: &container.State{Running: true, StartedAt: startedText}}
}

func imageWithLabels(labels map[string]string) image.InspectResponse {
	return image.InspectResponse{
		ID:     imageID,
		Config: &dockerspec.DockerOCIImageConfig{Labels: labels},
	}
}

func TestSnapshot(t *testing.T) {
	e := startEngine(t)
	plain := container.Summary{ID: "plain", Names: []string{"/plain"}, Labels: map[string]string{"other": "x"}}
	plain.HostConfig.NetworkMode = "host"
	e.set(func() {
		e.containers = []container.Summary{
			labelled("db", "shop-db-1", map[string]string{
				"sockbridge.5432": "shop/db/.s.PGSQL.5432",
				"sockbridge.9999": "from-image.sock",
				"maintainer":      "someone",
			}),
			plain,
		}
		e.inspects["db"] = runningInspect("db")
		e.images[imageID] = imageWithLabels(map[string]string{"sockbridge.9999": "from-image.sock"})
	})
	c := newTestClient(t, e.socket)

	snap, err := c.Snapshot(t.Context())
	if err != nil {
		t.Fatalf("Snapshot(): %v", err)
	}
	startedAt, err := time.Parse(time.RFC3339Nano, startedText)
	if err != nil {
		t.Fatal(err)
	}
	want := []Container{
		{
			ID:          "db",
			Names:       []string{"shop-db-1"},
			NetworkMode: "bridge",
			Bindings:    []PortBinding{binding("127.0.0.1", 55432, 5432)},
			Labels:      map[string]string{"sockbridge.5432": "shop/db/.s.PGSQL.5432"},
			StartedAt:   startedAt,
		},
		{ID: "plain", Names: []string{"plain"}, NetworkMode: "host"},
	}
	if !reflect.DeepEqual(snap.Containers, want) {
		t.Errorf("Containers = %+v\nwant %+v", snap.Containers, want)
	}
	if len(snap.Problems) != 0 {
		t.Errorf("Problems = %+v, want none", snap.Problems)
	}

	listed, err := c.List(t.Context())
	if err != nil {
		t.Fatalf("List(): %v", err)
	}
	if listed != snap.Fingerprint {
		t.Errorf("List() fingerprint differs from the snapshot's:\n%s\n%s", listed, snap.Fingerprint)
	}

	// The image is content-addressed, so a second snapshot must not ask again.
	if _, err := c.Snapshot(t.Context()); err != nil {
		t.Fatalf("second Snapshot(): %v", err)
	}
	if got := e.count("/images/"); got != 1 {
		t.Errorf("the image was inspected %d times, want 1", got)
	}
	// Unlabelled containers are never inspected.
	if got := e.count("/containers/plain"); got != 0 {
		t.Errorf("an unlabelled container was inspected %d times", got)
	}
}

func TestListFingerprint(t *testing.T) {
	e := startEngine(t)
	e.set(func() { e.containers = []container.Summary{labelled("db", "db", nil)} })
	c := newTestClient(t, e.socket)

	before, err := c.List(t.Context())
	if err != nil {
		t.Fatalf("List(): %v", err)
	}

	e.set(func() { e.containers[0].Status = "Up 6 minutes" })
	sameState, err := c.List(t.Context())
	if err != nil {
		t.Fatalf("List(): %v", err)
	}
	if sameState != before {
		t.Error("the status text changed the fingerprint")
	}

	e.set(func() { e.containers[0].Ports[0].PublicPort = 55433 })
	otherPort, err := c.List(t.Context())
	if err != nil {
		t.Fatalf("List(): %v", err)
	}
	if otherPort == before {
		t.Error("a different host port left the fingerprint unchanged")
	}
}

func TestSnapshotImageNotFound(t *testing.T) {
	e := startEngine(t)
	labels := map[string]string{"sockbridge.5432": "db.sock"}
	e.set(func() {
		e.containers = []container.Summary{labelled("db", "db", labels)}
		e.inspects["db"] = runningInspect("db")
	})
	c := newTestClient(t, e.socket)

	snap, err := c.Snapshot(t.Context())
	if err != nil {
		t.Fatalf("Snapshot(): %v", err)
	}
	if len(snap.Containers) != 1 || !reflect.DeepEqual(snap.Containers[0].Labels, labels) {
		t.Errorf("Containers = %+v, want one container with all its labels", snap.Containers)
	}
	if len(snap.Problems) != 1 || snap.Problems[0].ContainerID != "db" {
		t.Errorf("Problems = %+v, want one problem for the container", snap.Problems)
	}
}

func TestSnapshotContainerGone(t *testing.T) {
	e := startEngine(t)
	stopped := runningInspect("stopped")
	stopped.State.Running = false
	e.set(func() {
		e.containers = []container.Summary{
			labelled("removed", "removed", map[string]string{"sockbridge.5432": "a.sock"}),
			labelled("stopped", "stopped", map[string]string{"sockbridge.5432": "b.sock"}),
			labelled("alive", "alive", map[string]string{"sockbridge.5432": "c.sock"}),
		}
		e.inspects["stopped"] = stopped
		e.inspects["alive"] = runningInspect("alive")
		e.images[imageID] = imageWithLabels(nil)
	})
	c := newTestClient(t, e.socket)

	snap, err := c.Snapshot(t.Context())
	if err != nil {
		t.Fatalf("Snapshot(): %v", err)
	}
	if len(snap.Containers) != 1 || snap.Containers[0].ID != "alive" {
		t.Errorf("Containers = %+v, want only the container that is still running", snap.Containers)
	}
	if len(snap.Problems) != 0 {
		t.Errorf("Problems = %+v, want none", snap.Problems)
	}
}

func TestTransportError(t *testing.T) {
	c := newTestClient(t, "/nonexistent/dockersockbridge/docker.sock")

	if err := c.Ping(t.Context()); err == nil {
		t.Error("Ping() succeeded without an engine")
	}
	snap, err := c.Snapshot(t.Context())
	if err == nil {
		t.Error("Snapshot() succeeded without an engine")
	}
	if !reflect.DeepEqual(snap, Snapshot{}) {
		t.Errorf("Snapshot() returned data beside an error: %+v", snap)
	}
	if fp, err := c.List(t.Context()); err == nil || fp != "" {
		t.Errorf("List() = %q, %v; want an error and no data", fp, err)
	}
}

func TestInspectFailureFailsSnapshot(t *testing.T) {
	e := startEngine(t)
	e.set(func() {
		e.containers = []container.Summary{labelled("db", "db", map[string]string{"sockbridge.5432": "a.sock"})}
		e.hang["inspect"] = true
	})
	c := newTestClient(t, e.socket)
	c.timeouts = shortTimeouts()

	snap, err := c.Snapshot(t.Context())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Snapshot() error = %v, want context.DeadlineExceeded", err)
	}
	if !reflect.DeepEqual(snap, Snapshot{}) {
		t.Errorf("Snapshot() returned data beside an error: %+v", snap)
	}
}

func TestCallTimeout(t *testing.T) {
	t.Run("ping", func(t *testing.T) {
		e := startEngine(t)
		e.set(func() { e.hang["ping"] = true })
		c := newTestClient(t, e.socket)
		c.timeouts = shortTimeouts()

		start := time.Now()
		if err := c.Ping(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Ping() = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > testTimeout {
			t.Errorf("Ping() took %v", elapsed)
		}
	})
	t.Run("list", func(t *testing.T) {
		e := startEngine(t)
		e.set(func() { e.hang["list"] = true })
		c := newTestClient(t, e.socket)
		c.timeouts = shortTimeouts()

		if _, err := c.List(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("List() = %v, want context.DeadlineExceeded", err)
		}
		if _, err := c.Snapshot(t.Context()); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Snapshot() = %v, want context.DeadlineExceeded", err)
		}
	})
}

func TestDockerHostIsIgnored(t *testing.T) {
	// 192.0.2.0/24 is reserved for documentation: nothing answers there.
	t.Setenv("DOCKER_HOST", "tcp://192.0.2.1:2375")
	t.Setenv("DOCKER_CONTEXT", "elsewhere")
	e := startEngine(t)
	c := newTestClient(t, e.socket)

	if err := c.Ping(t.Context()); err != nil {
		t.Fatalf("Ping(): %v", err)
	}
	if got := e.count("/_ping"); got == 0 {
		t.Error("the ping did not reach the socket given to New()")
	}
}

func waitDone(t *testing.T, sub *Subscription) {
	t.Helper()
	select {
	case <-sub.Done():
	case <-time.After(testTimeout):
		t.Fatal("Done() was not closed in time")
	}
}

func TestSubscribeDeliversEvents(t *testing.T) {
	e := startEngine(t)
	finish := make(chan struct{})
	e.set(func() {
		e.events = func(w http.ResponseWriter, r *http.Request) {
			if got := r.URL.Query().Get("filters"); !strings.Contains(got, "die") || !strings.Contains(got, "start") {
				t.Errorf("event filters = %q, want start and die", got)
			}
			for range 5 {
				writeJSON(w, events.Message{Type: events.ContainerEventType, Action: events.ActionStart})
			}
			flush(w)
			select {
			case <-finish:
			case <-e.release:
			}
		}
	})
	c := newTestClient(t, e.socket)

	sub, err := c.Subscribe(t.Context())
	if err != nil {
		t.Fatalf("Subscribe(): %v", err)
	}
	if cap(sub.Events()) != 1 {
		t.Errorf("cap(Events()) = %d, want 1 so that bursts collapse", cap(sub.Events()))
	}
	select {
	case <-sub.Events():
	case <-time.After(testTimeout):
		t.Fatal("no event notification arrived")
	}
	select {
	case <-sub.Done():
		t.Fatal("Done() is closed while the stream is open")
	default:
	}

	close(finish)
	waitDone(t, sub)
	if err := sub.Err(); err != nil {
		t.Errorf("Err() = %v after a clean end of the stream, want nil", err)
	}
}

func TestSubscribeCleanEnd(t *testing.T) {
	e := startEngine(t)
	e.set(func() {
		e.events = func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}
	})
	c := newTestClient(t, e.socket)

	sub, err := c.Subscribe(t.Context())
	if err != nil {
		t.Fatalf("Subscribe(): %v", err)
	}
	waitDone(t, sub)
	if err := sub.Err(); err != nil {
		t.Errorf("Err() = %v, want nil", err)
	}
}

func TestSubscribeBrokenStream(t *testing.T) {
	e := startEngine(t)
	e.set(func() {
		e.events = func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"Type":"contai`))
			flush(w)
			// Drops the connection in the middle of a message.
			panic(http.ErrAbortHandler)
		}
	})
	c := newTestClient(t, e.socket)

	sub, err := c.Subscribe(t.Context())
	if err != nil {
		t.Fatalf("Subscribe(): %v", err)
	}
	waitDone(t, sub)
	if err := sub.Err(); err == nil {
		t.Error("Err() = nil after a broken stream")
	}
}

func TestSubscribeCancel(t *testing.T) {
	e := startEngine(t)
	c := newTestClient(t, e.socket)

	ctx, cancel := context.WithCancel(t.Context())
	sub, err := c.Subscribe(ctx)
	if err != nil {
		t.Fatalf("Subscribe(): %v", err)
	}
	cancel()
	waitDone(t, sub)
	if err := sub.Err(); !errors.Is(err, context.Canceled) {
		t.Errorf("Err() = %v, want context.Canceled", err)
	}
}

func TestSubscribeTimeout(t *testing.T) {
	e := startEngine(t)
	e.set(func() { e.hang["events"] = true })
	c := newTestClient(t, e.socket)
	c.timeouts = shortTimeouts()

	start := time.Now()
	sub, err := c.Subscribe(t.Context())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Subscribe() error = %v, want context.DeadlineExceeded", err)
	}
	if sub != nil {
		t.Error("Subscribe() returned a subscription beside an error")
	}
	if elapsed := time.Since(start); elapsed > testTimeout {
		t.Errorf("Subscribe() took %v", elapsed)
	}
}

func TestSubscribeOutlivesTimeout(t *testing.T) {
	e := startEngine(t)
	c := newTestClient(t, e.socket)
	// Generous enough for a loaded machine to establish the stream in time,
	// short enough to wait out.
	c.timeouts.subscribe = 500 * time.Millisecond

	sub, err := c.Subscribe(t.Context())
	if err != nil {
		t.Fatalf("Subscribe(): %v", err)
	}
	// The deadline covers only the establishment: an idle stream must
	// survive it.
	select {
	case <-sub.Done():
		t.Fatalf("the established stream ended after the subscribe timeout: %v", sub.Err())
	case <-time.After(3 * c.timeouts.subscribe):
	}
}
