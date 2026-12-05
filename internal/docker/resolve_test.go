package docker

import (
	"errors"
	"net/netip"
	"reflect"
	"testing"

	"github.com/moby/moby/api/types/container"
)

func binding(addr string, hostPort, containerPort uint16) PortBinding {
	return PortBinding{Addr: netip.MustParseAddr(addr), HostPort: hostPort, ContainerPort: containerPort}
}

func TestResolve(t *testing.T) {
	web := Container{
		ID:          "aaa111",
		Names:       []string{"web"},
		NetworkMode: "bridge",
		Bindings:    []PortBinding{binding("0.0.0.0", 8080, 80), binding("::", 8080, 80)},
	}
	hostTarget := Container{ID: "bbb222", Names: []string{"onhost"}, NetworkMode: "host"}
	chained := Container{ID: "ccc333", Names: []string{"chained"}, NetworkMode: "container:aaa111"}
	running := []Container{web, hostTarget, chained}

	tests := []struct {
		name    string
		ctr     Container
		port    uint16
		want    string
		wantErr error
	}{
		{
			name: "loopback binding",
			ctr:  Container{NetworkMode: "bridge", Bindings: []PortBinding{binding("127.0.0.1", 32768, 80)}},
			port: 80,
			want: "127.0.0.1:32768",
		},
		{
			name: "wildcard IPv4 becomes loopback and wins over IPv6",
			ctr:  web,
			port: 80,
			want: "127.0.0.1:8080",
		},
		{
			name: "wildcard IPv6 alone becomes IPv6 loopback",
			ctr:  Container{NetworkMode: "bridge", Bindings: []PortBinding{binding("::", 8080, 80)}},
			port: 80,
			want: "[::1]:8080",
		},
		{
			name: "specific addresses are used as they are",
			ctr:  Container{NetworkMode: "bridge", Bindings: []PortBinding{binding("192.168.1.5", 5432, 5432)}},
			port: 5432,
			want: "192.168.1.5:5432",
		},
		{
			name: "specific IPv6 address",
			ctr:  Container{NetworkMode: "bridge", Bindings: []PortBinding{binding("fd00::5", 5432, 5432)}},
			port: 5432,
			want: "[fd00::5]:5432",
		},
		{
			name: "user-defined network",
			ctr:  Container{NetworkMode: "shop_default", Bindings: []PortBinding{binding("127.0.0.1", 5433, 5432)}},
			port: 5432,
			want: "127.0.0.1:5433",
		},
		{
			name:    "port is not published",
			ctr:     web,
			port:    443,
			wantErr: ErrNotPublished,
		},
		{
			name:    "no published ports at all",
			ctr:     Container{NetworkMode: "macvlan0"},
			port:    80,
			wantErr: ErrNotPublished,
		},
		{
			name: "host network",
			ctr:  Container{NetworkMode: "host"},
			port: 80,
			want: "127.0.0.1:80",
		},
		{
			name:    "no network",
			ctr:     Container{NetworkMode: "none"},
			port:    80,
			wantErr: ErrUnsupportedNetwork,
		},
		{
			name: "network of another container by ID",
			ctr:  Container{NetworkMode: "container:aaa111"},
			port: 80,
			want: "127.0.0.1:8080",
		},
		{
			name: "network of another container by name",
			ctr:  Container{NetworkMode: "container:web"},
			port: 80,
			want: "127.0.0.1:8080",
		},
		{
			name: "network of a container on the host network",
			ctr:  Container{NetworkMode: "container:bbb222"},
			port: 9000,
			want: "127.0.0.1:9000",
		},
		{
			name:    "network target is not running",
			ctr:     Container{NetworkMode: "container:deadbeef"},
			port:    80,
			wantErr: ErrTargetNotRunning,
		},
		{
			name:    "network target does not publish the port",
			ctr:     Container{NetworkMode: "container:aaa111"},
			port:    443,
			wantErr: ErrNotPublished,
		},
		{
			name:    "network target joins a third container",
			ctr:     Container{NetworkMode: "container:ccc333"},
			port:    80,
			wantErr: ErrUnsupportedNetwork,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Resolve(tt.ctr, tt.port, running)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Resolve() error = %v, want %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("Resolve() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestBindings(t *testing.T) {
	ports := []container.PortSummary{
		{IP: netip.MustParseAddr("::"), PrivatePort: 80, PublicPort: 32769, Type: "tcp"},
		{IP: netip.MustParseAddr("0.0.0.0"), PrivatePort: 80, PublicPort: 32769, Type: "tcp"},
		{IP: netip.MustParseAddr("127.0.0.1"), PrivatePort: 53, PublicPort: 5353, Type: "udp"},
		{PrivatePort: 443, Type: "tcp"},
		{PrivatePort: 8080, PublicPort: 8080, Type: "tcp"},
		{IP: netip.MustParseAddr("::ffff:127.0.0.1"), PrivatePort: 22, PublicPort: 2222, Type: "tcp"},
		{IP: netip.MustParseAddr("127.0.0.1"), PrivatePort: 21, PublicPort: 2121, Type: "tcp"},
	}
	want := []PortBinding{
		binding("0.0.0.0", 8080, 8080),
		binding("0.0.0.0", 32769, 80),
		binding("127.0.0.1", 2121, 21),
		binding("127.0.0.1", 2222, 22),
		binding("::", 32769, 80),
	}
	if got := bindings(ports); !reflect.DeepEqual(got, want) {
		t.Errorf("bindings() = %v, want %v", got, want)
	}
}

func TestOwnLabels(t *testing.T) {
	tests := []struct {
		name      string
		container map[string]string
		image     map[string]string
		want      map[string]string
	}{
		{
			name:      "no image labels",
			container: map[string]string{"sockbridge.80": "a.sock", "other": "x"},
			want:      map[string]string{"sockbridge.80": "a.sock"},
		},
		{
			name:      "inherited label is dropped",
			container: map[string]string{"sockbridge.80": "a.sock", "sockbridge.81": "b.sock"},
			image:     map[string]string{"sockbridge.80": "a.sock"},
			want:      map[string]string{"sockbridge.81": "b.sock"},
		},
		{
			name:      "overridden label is kept",
			container: map[string]string{"sockbridge.80": "mine.sock"},
			image:     map[string]string{"sockbridge.80": "image.sock"},
			want:      map[string]string{"sockbridge.80": "mine.sock"},
		},
		{
			name:      "everything inherited",
			container: map[string]string{"sockbridge.80": "a.sock"},
			image:     map[string]string{"sockbridge.80": "a.sock"},
			want:      map[string]string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ownLabels(tt.container, tt.image); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ownLabels() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestFingerprint(t *testing.T) {
	summary := func(status string, publicPort uint16) container.Summary {
		s := container.Summary{
			ID:     "aaa111",
			Names:  []string{"/web"},
			Status: status,
			Ports:  []container.PortSummary{{IP: netip.MustParseAddr("127.0.0.1"), PrivatePort: 80, PublicPort: publicPort, Type: "tcp"}},
		}
		s.HostConfig.NetworkMode = "bridge"
		return s
	}
	other := container.Summary{ID: "bbb222", Names: []string{"/db"}}

	base := fingerprint([]Container{convert(summary("Up 5 minutes", 8080)), convert(other)})

	if got := fingerprint([]Container{convert(summary("Up 6 minutes", 8080)), convert(other)}); got != base {
		t.Errorf("the status text changed the fingerprint:\n%s\n%s", base, got)
	}
	if got := fingerprint([]Container{convert(other), convert(summary("Up 5 minutes", 8080))}); got != base {
		t.Errorf("the container order changed the fingerprint:\n%s\n%s", base, got)
	}
	if got := fingerprint([]Container{convert(summary("Up 5 minutes", 8081)), convert(other)}); got == base {
		t.Error("a different host port left the fingerprint unchanged")
	}
	if got := fingerprint([]Container{convert(summary("Up 5 minutes", 8080))}); got == base {
		t.Error("a missing container left the fingerprint unchanged")
	}
	changedMode := summary("Up 5 minutes", 8080)
	changedMode.HostConfig.NetworkMode = "host"
	if got := fingerprint([]Container{convert(changedMode), convert(other)}); got == base {
		t.Error("a different network mode left the fingerprint unchanged")
	}
}
