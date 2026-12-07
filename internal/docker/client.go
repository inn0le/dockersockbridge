package docker

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/inn0le/dockersockbridge/internal/spec"
)

// slowCall is the duration above which a Docker call that succeeded is
// logged. The numbers show how the engine behaves after sleep and under load,
// which is what the timeouts below have to be tuned against. A call that
// failed is not logged here: its error goes to the caller, who decides how
// loudly to report it. A frozen engine would otherwise add a line per call.
const slowCall = time.Second

// timeouts bounds the calls to the engine. Every start, stop and restart of
// the engine has a window, measured at one to four seconds on OrbStack, in
// which the socket accepts connections but nobody answers. A call without a
// deadline made in that window hangs.
type timeouts struct {
	// ping is short because Ping is the probe that is retried through the
	// silent window.
	ping time.Duration
	// call bounds every other single request, with a wide margin over the
	// measured window.
	call time.Duration
	// snapshot bounds a whole Snapshot: one list plus the inspects, each of
	// which is still limited by call.
	snapshot time.Duration
	// subscribe bounds only the wait for the event stream to be
	// established; an established stream has no deadline.
	subscribe time.Duration
}

func defaultTimeouts() timeouts {
	return timeouts{
		ping:      time.Second,
		call:      10 * time.Second,
		snapshot:  20 * time.Second,
		subscribe: 10 * time.Second,
	}
}

// Client talks to one Docker engine through one Unix socket. It is meant to
// be used from a single goroutine.
type Client struct {
	api      *client.Client
	logger   *slog.Logger
	timeouts timeouts
	// images caches the labels of inspected images by image ID. The ID is
	// content-addressed, so an entry never goes stale.
	images map[string]map[string]string
}

// New creates a client for the engine listening on socketPath. Nothing else
// is consulted: DOCKER_HOST and docker contexts are ignored on purpose, the
// socket is whatever the user passed on the command line.
func New(socketPath string, logger *slog.Logger) (*Client, error) {
	api, err := client.New(client.WithHost("unix://" + socketPath))
	if err != nil {
		return nil, fmt.Errorf("creating docker client: %w", err)
	}
	return &Client{
		api:      api,
		logger:   logger,
		timeouts: defaultTimeouts(),
		images:   make(map[string]map[string]string),
	}, nil
}

// Close releases the connections held by the client.
func (c *Client) Close() error {
	if err := c.api.Close(); err != nil {
		return fmt.Errorf("closing docker client: %w", err)
	}
	return nil
}

// Ping checks that the engine answers.
func (c *Client) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeouts.ping)
	defer cancel()
	if _, err := c.api.Ping(ctx, client.PingOptions{NegotiateAPIVersion: true}); err != nil {
		return fmt.Errorf("pinging docker: %w", err)
	}
	return nil
}

// List makes a single container-list request and returns its fingerprint. It
// is the cheap way to notice a change that no event reported.
func (c *Client) List(ctx context.Context) (Fingerprint, error) {
	items, err := c.list(ctx)
	if err != nil {
		return "", err
	}
	containers := make([]Container, 0, len(items))
	for _, item := range items {
		containers = append(containers, convert(item))
	}
	return fingerprint(containers), nil
}

// Snapshot lists the running containers and, for those with sockbridge
// labels, finds out which labels are their own and when they started.
//
// A transport failure fails the whole call. A container or image that
// disappeared in the meantime does not: the container is skipped, the missing
// image is reported in Problems.
func (c *Client) Snapshot(ctx context.Context) (Snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeouts.snapshot)
	defer cancel()

	items, err := c.list(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	var (
		listed []Container
		snap   Snapshot
	)
	for _, item := range items {
		ctr := convert(item)
		listed = append(listed, ctr)
		if !spec.HasLabels(item.Labels) {
			snap.Containers = append(snap.Containers, ctr)
			continue
		}
		detailed, err := c.detail(ctx, item, ctr)
		if err != nil {
			return Snapshot{}, err
		}
		if detailed.gone {
			continue
		}
		snap.Containers = append(snap.Containers, detailed.container)
		snap.Problems = append(snap.Problems, detailed.problems...)
	}
	snap.Fingerprint = fingerprint(listed)
	return snap, nil
}

// detailed is the outcome of inspecting one labelled container.
type detailed struct {
	container Container
	problems  []Problem
	// gone is set when the container stopped after it was listed.
	gone bool
}

func (c *Client) detail(ctx context.Context, item container.Summary, ctr Container) (detailed, error) {
	started, err := c.startedAt(ctx, item)
	if err != nil {
		return detailed{}, err
	}
	if !started.running {
		return detailed{gone: true}, nil
	}
	image, err := c.imageLabels(ctx, item.ImageID)
	if err != nil {
		return detailed{}, err
	}
	ctr.StartedAt = started.at
	ctr.Labels = ownLabels(item.Labels, image.labels)
	res := detailed{container: ctr}
	if !image.found {
		// Without the image there is no telling which labels it carried,
		// so all of them are taken as the container's own.
		res.problems = append(res.problems, Problem{
			ContainerID:   ctr.ID,
			ContainerName: ctr.Name(),
			Reason:        "image " + item.ImageID + " no longer exists: labels inherited from it cannot be told apart and are all used",
		})
	}
	return res, nil
}

func (c *Client) list(ctx context.Context) ([]container.Summary, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeouts.call)
	defer cancel()

	start := time.Now()
	res, err := c.api.ContainerList(ctx, client.ContainerListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}
	c.observe("container list", start)
	return res.Items, nil
}

type startTime struct {
	at      time.Time
	running bool
}

func (c *Client) startedAt(ctx context.Context, item container.Summary) (startTime, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeouts.call)
	defer cancel()

	start := time.Now()
	res, err := c.api.ContainerInspect(ctx, item.ID, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return startTime{}, nil
	}
	if err != nil {
		return startTime{}, fmt.Errorf("inspecting container %s: %w", item.ID, err)
	}
	c.observe("container inspect", start)
	state := res.Container.State
	if state == nil || !state.Running {
		return startTime{}, nil
	}
	at, err := time.Parse(time.RFC3339Nano, state.StartedAt)
	if err != nil {
		// The start time only orders containers that compete for a path.
		// The creation time from the list is a sound substitute.
		c.logger.Warn("unreadable container start time, using the creation time",
			"container", item.ID, "started_at", state.StartedAt)
		at = time.Unix(item.Created, 0)
	}
	return startTime{at: at, running: true}, nil
}

type imageLabels struct {
	labels map[string]string
	found  bool
}

func (c *Client) imageLabels(ctx context.Context, imageID string) (imageLabels, error) {
	if labels, ok := c.images[imageID]; ok {
		return imageLabels{labels: labels, found: true}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeouts.call)
	defer cancel()

	start := time.Now()
	res, err := c.api.ImageInspect(ctx, imageID)
	if cerrdefs.IsNotFound(err) {
		return imageLabels{}, nil
	}
	if err != nil {
		return imageLabels{}, fmt.Errorf("inspecting image %s: %w", imageID, err)
	}
	c.observe("image inspect", start)
	var labels map[string]string
	if res.Config != nil {
		labels = res.Config.Labels
	}
	c.images[imageID] = labels
	return imageLabels{labels: labels, found: true}, nil
}

func (c *Client) observe(call string, start time.Time) {
	if elapsed := time.Since(start); elapsed > slowCall {
		c.logger.Warn("slow docker call", "call", call, "duration", elapsed)
	}
}

// ownLabels returns the sockbridge labels of a container that do not come
// from its image. The API merges both sets, so a label counts as inherited
// when the image has the same key with the same value.
func ownLabels(containerLabels, imageLabels map[string]string) map[string]string {
	own := make(map[string]string)
	for key, value := range containerLabels {
		if !strings.HasPrefix(key, spec.LabelPrefix) {
			continue
		}
		if inherited, ok := imageLabels[key]; ok && inherited == value {
			continue
		}
		own[key] = value
	}
	return own
}

func convert(item container.Summary) Container {
	names := make([]string, 0, len(item.Names))
	for _, name := range item.Names {
		names = append(names, strings.TrimPrefix(name, "/"))
	}
	return Container{
		ID:          item.ID,
		Names:       names,
		NetworkMode: item.HostConfig.NetworkMode,
		Bindings:    bindings(item.Ports),
	}
}

// bindings keeps the published TCP ports. The address is unmapped so that
// "::ffff:127.0.0.1" counts as IPv4; a missing address means all interfaces.
func bindings(ports []container.PortSummary) []PortBinding {
	var res []PortBinding
	for _, port := range ports {
		if port.Type != "tcp" || port.PublicPort == 0 {
			continue
		}
		addr := port.IP.Unmap()
		if !addr.IsValid() {
			addr = netip.IPv4Unspecified()
		}
		res = append(res, PortBinding{Addr: addr, HostPort: port.PublicPort, ContainerPort: port.PrivatePort})
	}
	slices.SortFunc(res, compareBindings)
	return res
}
