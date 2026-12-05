// Package docker wraps the Docker Engine API client. It exposes only what the
// bridge needs, in its own types: running containers with their published TCP
// ports and sockbridge labels, and a notification stream of container starts
// and stops.
package docker

import (
	"cmp"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
)

// PortBinding is one published TCP port of a container.
type PortBinding struct {
	// Addr is the host address the port is published on. It is always
	// valid: a missing address is stored as 0.0.0.0.
	Addr          netip.Addr
	HostPort      uint16
	ContainerPort uint16
}

// Container is a running container.
type Container struct {
	ID string
	// Names are the container names without the leading slash.
	Names       []string
	NetworkMode string
	// Bindings are the published TCP ports ordered by address, host port
	// and container port; IPv4 addresses sort before IPv6.
	Bindings []PortBinding
	// Labels holds the sockbridge labels set on the container itself;
	// labels inherited from the image are left out. Empty for containers
	// that do not ask for sockets.
	Labels map[string]string
	// StartedAt is set only for containers with Labels.
	StartedAt time.Time
}

// Name returns the first name of the container, or its ID if it has none.
func (c Container) Name() string {
	if len(c.Names) > 0 {
		return c.Names[0]
	}
	return c.ID
}

// Problem is something about one container that the snapshot could not
// establish with certainty.
type Problem struct {
	ContainerID   string
	ContainerName string
	Reason        string
}

// Fingerprint identifies the set of running containers and their published
// TCP ports. Two container lists with equal fingerprints need the same
// sockets, as long as no container was restarted in between.
type Fingerprint string

// Snapshot is the state of the engine at one moment. Problems concern single
// containers and never invalidate the rest.
type Snapshot struct {
	// Containers lists every running container, labelled or not: an
	// unlabelled one can still be the network target of a labelled one.
	Containers []Container
	Problems   []Problem
	// Fingerprint is taken from the container list the snapshot was built
	// from.
	Fingerprint Fingerprint
}

// fingerprint builds the Fingerprint of a container list. The human-readable
// status ("Up 5 minutes") is deliberately not part of it: it changes without
// anything happening.
func fingerprint(containers []Container) Fingerprint {
	lines := make([]string, 0, len(containers))
	for _, c := range containers {
		var b strings.Builder
		b.WriteString(c.ID)
		b.WriteByte(' ')
		b.WriteString(c.NetworkMode)
		for _, binding := range c.Bindings {
			b.WriteByte(' ')
			b.WriteString(netip.AddrPortFrom(binding.Addr, binding.HostPort).String())
			b.WriteByte('>')
			b.WriteString(strconv.Itoa(int(binding.ContainerPort)))
		}
		lines = append(lines, b.String())
	}
	slices.Sort(lines)
	return Fingerprint(strings.Join(lines, "\n"))
}

func compareBindings(a, b PortBinding) int {
	return cmp.Or(
		a.Addr.Compare(b.Addr),
		cmp.Compare(a.HostPort, b.HostPort),
		cmp.Compare(a.ContainerPort, b.ContainerPort),
	)
}
