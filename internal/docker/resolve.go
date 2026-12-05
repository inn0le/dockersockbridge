package docker

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

const (
	networkHost            = "host"
	networkNone            = "none"
	networkContainerPrefix = "container:"
)

var (
	// ErrNotPublished reports a container port without a published TCP
	// host port. Networks without published ports (macvlan, ipvlan) end up
	// here as well.
	ErrNotPublished = errors.New("port is not published on the host")
	// ErrUnsupportedNetwork reports a network mode with no way in from the
	// host.
	ErrUnsupportedNetwork = errors.New("network mode is not supported")
	// ErrTargetNotRunning reports a "container:<x>" network mode whose
	// target is not among the running containers.
	ErrTargetNotRunning = errors.New("network target container is not running")
)

// Resolve returns the host address ("ip:port") that reaches the TCP port of
// container c. running must list all running containers: with the network
// mode "container:<x>" the ports are published by x, not by c.
func Resolve(c Container, port uint16, running []Container) (string, error) {
	ref, shared := strings.CutPrefix(c.NetworkMode, networkContainerPrefix)
	if !shared {
		return resolveOwn(c, port)
	}
	target, ok := findContainer(running, ref)
	if !ok {
		return "", fmt.Errorf("%s: %w", c.NetworkMode, ErrTargetNotRunning)
	}
	if strings.HasPrefix(target.NetworkMode, networkContainerPrefix) {
		return "", fmt.Errorf("%s joins yet another container: %w", c.NetworkMode, ErrUnsupportedNetwork)
	}
	return resolveOwn(target, port)
}

func resolveOwn(c Container, port uint16) (string, error) {
	switch c.NetworkMode {
	case networkHost:
		// The container shares the network stack of the engine's host.
		// Whether that is reachable as loopback from macOS is up to the
		// engine.
		return netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), port).String(), nil
	case networkNone:
		return "", fmt.Errorf("network mode %q: %w", networkNone, ErrUnsupportedNetwork)
	}
	// Bindings are sorted with IPv4 first, so the first match prefers IPv4
	// and makes the choice between several bindings stable.
	i := slices.IndexFunc(c.Bindings, func(b PortBinding) bool { return b.ContainerPort == port })
	if i < 0 {
		return "", fmt.Errorf("container port %d: %w", port, ErrNotPublished)
	}
	binding := c.Bindings[i]
	return netip.AddrPortFrom(dialAddr(binding.Addr), binding.HostPort).String(), nil
}

// dialAddr turns a wildcard listen address into the loopback address of the
// same family: a wildcard can be bound but not dialled.
func dialAddr(addr netip.Addr) netip.Addr {
	switch {
	case !addr.IsUnspecified():
		return addr
	case addr.Is4():
		return netip.AddrFrom4([4]byte{127, 0, 0, 1})
	default:
		return netip.IPv6Loopback()
	}
}

// findContainer looks ref up by full ID, which is how the API reports the
// target of "container:<x>", and falls back to the name.
func findContainer(containers []Container, ref string) (Container, bool) {
	if i := slices.IndexFunc(containers, func(c Container) bool { return c.ID == ref }); i >= 0 {
		return containers[i], true
	}
	if i := slices.IndexFunc(containers, func(c Container) bool { return slices.Contains(c.Names, ref) }); i >= 0 {
		return containers[i], true
	}
	return Container{}, false
}
