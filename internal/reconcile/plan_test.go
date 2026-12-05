package reconcile

import (
	"net/netip"
	"reflect"
	"testing"
	"time"

	"github.com/inn0le/dockersockbridge/internal/docker"
)

var epoch = time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)

// container builds a running container that publishes container port 5432
// (and 6379 on the next host port) on loopback.
func container(id string, startedAfter time.Duration, hostPort uint16, labels map[string]string) docker.Container {
	loopback := netip.MustParseAddr("127.0.0.1")
	return docker.Container{
		ID:          id,
		Names:       []string{"name-" + id},
		NetworkMode: "bridge",
		Bindings: []docker.PortBinding{
			{Addr: loopback, HostPort: hostPort, ContainerPort: 5432},
			{Addr: loopback, HostPort: hostPort + 1, ContainerPort: 6379},
		},
		Labels:    labels,
		StartedAt: epoch.Add(startedAfter),
	}
}

func snapshot(containers ...docker.Container) docker.Snapshot {
	return docker.Snapshot{Containers: containers}
}

func winnerPaths(claims []claim) map[string]string {
	res := make(map[string]string, len(claims))
	for _, c := range claims {
		res[c.path] = c.containerID
	}
	return res
}

func TestPlan(t *testing.T) {
	tests := []struct {
		name         string
		snap         docker.Snapshot
		wantWinners  map[string]string
		wantProblems []Problem
	}{
		{
			name: "independent paths",
			snap: snapshot(
				container("a", 0, 5000, map[string]string{"sockbridge.5432": "a/pg.sock"}),
				container("b", time.Second, 5010, map[string]string{"sockbridge.5432": "b/pg.sock,b/alias.sock"}),
				container("plain", 0, 5020, nil),
			),
			wantWinners: map[string]string{"a/pg.sock": "a", "b/pg.sock": "b", "b/alias.sock": "b"},
		},
		{
			name: "the container that started first wins regardless of snapshot order",
			snap: snapshot(
				container("late", time.Minute, 5000, map[string]string{"sockbridge.5432": "pg.sock"}),
				container("early", 0, 5010, map[string]string{"sockbridge.5432": "pg.sock"}),
			),
			wantWinners: map[string]string{"pg.sock": "early"},
			wantProblems: []Problem{{
				ContainerID: "late", Label: "sockbridge.5432", Path: "pg.sock", Kind: KindConflict,
				Detail: "pg.sock is taken by port 5432 of container name-early (the earliest claim wins)",
			}},
		},
		{
			name: "equal start times fall back to the container ID",
			snap: snapshot(
				container("b", 0, 5000, map[string]string{"sockbridge.5432": "pg.sock"}),
				container("a", 0, 5010, map[string]string{"sockbridge.5432": "pg.sock"}),
			),
			wantWinners: map[string]string{"pg.sock": "a"},
			wantProblems: []Problem{{
				ContainerID: "b", Label: "sockbridge.5432", Path: "pg.sock", Kind: KindConflict,
				Detail: "pg.sock is taken by port 5432 of container name-a (the earliest claim wins)",
			}},
		},
		{
			name: "one path twice in one container goes to the lower port",
			snap: snapshot(
				container("a", 0, 5000, map[string]string{"sockbridge.6379": "x.sock", "sockbridge.5432": "x.sock"}),
			),
			wantWinners: map[string]string{"x.sock": "a"},
			wantProblems: []Problem{{
				ContainerID: "a", Label: "sockbridge.6379", Path: "x.sock", Kind: KindConflict,
				Detail: "x.sock is taken by port 5432 of container name-a (the earliest claim wins)",
			}},
		},
		{
			name: "a socket cannot also be a directory",
			snap: snapshot(
				container("a", 0, 5000, map[string]string{"sockbridge.5432": "a"}),
				container("b", time.Second, 5010, map[string]string{"sockbridge.5432": "a/b.sock"}),
			),
			wantWinners: map[string]string{"a": "a"},
			wantProblems: []Problem{{
				ContainerID: "b", Label: "sockbridge.5432", Path: "a/b.sock", Kind: KindConflict,
				Detail: "a is taken by port 5432 of container name-a (the earliest claim wins)",
			}},
		},
		{
			name: "bad labels and unreachable ports do not hide good ones",
			snap: snapshot(
				container("a", 0, 5000, map[string]string{
					"sockbridge.5432": "ok.sock,/abs.sock",
					"sockbridge.80":   "web.sock",
					"sockbridge.pg":   "x.sock",
				}),
			),
			wantWinners: map[string]string{"ok.sock": "a"},
			wantProblems: []Problem{
				{ContainerID: "a", Label: "sockbridge.5432", Path: "/abs.sock", Kind: KindLabel,
					Detail: "path must be relative to the base directory"},
				{ContainerID: "a", Label: "sockbridge.80", Kind: KindPort,
					Detail: "container port 80: port is not published on the host"},
				{ContainerID: "a", Label: "sockbridge.pg", Kind: KindLabel,
					Detail: "label key must be sockbridge.<port> with a port between 1 and 65535"},
			},
		},
		{
			name: "snapshot problems are passed through",
			snap: docker.Snapshot{
				Containers: []docker.Container{container("a", 0, 5000, map[string]string{"sockbridge.5432": "a.sock"})},
				Problems:   []docker.Problem{{ContainerID: "a", ContainerName: "name-a", Reason: "image is gone"}},
			},
			wantWinners:  map[string]string{"a.sock": "a"},
			wantProblems: []Problem{{ContainerID: "a", Kind: KindContainer, Detail: "image is gone"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			winners, problems := plan(tt.snap)
			if got := winnerPaths(winners); !reflect.DeepEqual(got, tt.wantWinners) {
				t.Errorf("winners = %v, want %v", got, tt.wantWinners)
			}
			sortProblems(problems)
			sortProblems(tt.wantProblems)
			if !reflect.DeepEqual(problems, tt.wantProblems) {
				t.Errorf("problems = %+v\nwant %+v", problems, tt.wantProblems)
			}
		})
	}
}

func TestPlanTarget(t *testing.T) {
	winners, _ := plan(snapshot(container("a", 0, 5000, map[string]string{"sockbridge.6379": "redis.sock"})))
	if len(winners) != 1 || winners[0].target != "127.0.0.1:5001" || winners[0].port != 6379 {
		t.Errorf("winners = %+v, want one claim for port 6379 at 127.0.0.1:5001", winners)
	}
}

func TestOverlap(t *testing.T) {
	tests := []struct {
		a, b string
		want bool
	}{
		{"a/x.sock", "a/x.sock", true},
		{"a", "a/x.sock", true},
		{"a/x.sock", "a", true},
		{"a/x.sock", "a/y.sock", false},
		{"a", "ab/x.sock", false},
		{"a/x.sock", "a/x.sock2", false},
	}
	for _, tt := range tests {
		if got := overlap(tt.a, tt.b); got != tt.want {
			t.Errorf("overlap(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
		}
	}
}
