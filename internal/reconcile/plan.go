package reconcile

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/inn0le/dockersockbridge/internal/docker"
	"github.com/inn0le/dockersockbridge/internal/spec"
)

// Kind classifies a Problem.
type Kind string

// Problem kinds.
const (
	// KindContainer is a problem the Docker snapshot reported about a
	// container as a whole.
	KindContainer Kind = "container"
	// KindLabel is a label, or one path of a label, that failed validation.
	KindLabel Kind = "label"
	// KindPort is a container port with no route from the host.
	KindPort Kind = "port"
	// KindConflict is a path that another, earlier claim already holds.
	KindConflict Kind = "conflict"
	// KindSocket is a socket that could not be created on disk.
	KindSocket Kind = "socket"
)

// Problem is one reason why a requested socket does not exist. It is
// comparable, so that an unchanged problem can be recognized and logged only
// once.
type Problem struct {
	ContainerID string
	Label       string
	Path        string
	Kind        Kind
	Detail      string
}

func compareProblems(a, b Problem) int {
	return cmp.Or(
		cmp.Compare(a.ContainerID, b.ContainerID),
		cmp.Compare(a.Label, b.Label),
		cmp.Compare(a.Path, b.Path),
		cmp.Compare(a.Kind, b.Kind),
		cmp.Compare(a.Detail, b.Detail),
	)
}

// claim is one socket path requested by one container port.
type claim struct {
	// path is relative to the base directory.
	path          string
	containerID   string
	containerName string
	label         string
	port          uint16
	target        string
	startedAt     time.Time
}

// owner is the part of a claim that a bridge is bound to. A bridge survives
// as long as its path keeps the same owner; anything else replaces it.
type owner struct {
	containerID string
	port        uint16
	target      string
}

func (c claim) owner() owner {
	return owner{containerID: c.containerID, port: c.port, target: c.target}
}

// plan turns a snapshot into the claims that win their paths, in the order
// they must be applied, plus the problems that do not depend on the
// filesystem.
func plan(snap docker.Snapshot) ([]claim, []Problem) {
	var (
		claims   []claim
		problems []Problem
	)
	for _, p := range snap.Problems {
		problems = append(problems, Problem{ContainerID: p.ContainerID, Kind: KindContainer, Detail: p.Reason})
	}
	for _, ctr := range snap.Containers {
		parsed := spec.Parse(ctr.Labels)
		for _, p := range parsed.Problems {
			problems = append(problems, Problem{
				ContainerID: ctr.ID, Label: p.Label, Path: p.Path, Kind: KindLabel, Detail: p.Reason,
			})
		}
		for _, mapping := range parsed.Mappings {
			target, err := docker.Resolve(ctr, mapping.Port, snap.Containers)
			if err != nil {
				problems = append(problems, Problem{
					ContainerID: ctr.ID, Label: mapping.Label, Kind: KindPort, Detail: err.Error(),
				})
				continue
			}
			for _, path := range mapping.Paths {
				claims = append(claims, claim{
					path:          path,
					containerID:   ctr.ID,
					containerName: ctr.Name(),
					label:         mapping.Label,
					port:          mapping.Port,
					target:        target,
					startedAt:     ctr.StartedAt,
				})
			}
		}
	}
	winners, conflicts := settle(claims)
	return winners, append(problems, conflicts...)
}

// settle resolves competing claims. The container that started first wins a
// path; the container ID and the port break ties so that the outcome never
// depends on the order of the snapshot. When the winner stops, the next
// snapshot hands the path to the runner-up.
func settle(claims []claim) ([]claim, []Problem) {
	slices.SortStableFunc(claims, func(a, b claim) int {
		return cmp.Or(
			a.startedAt.Compare(b.startedAt),
			cmp.Compare(a.containerID, b.containerID),
			cmp.Compare(a.port, b.port),
		)
	})
	var (
		winners   []claim
		conflicts []Problem
	)
	for _, c := range claims {
		i := slices.IndexFunc(winners, func(w claim) bool { return overlap(w.path, c.path) })
		if i < 0 {
			winners = append(winners, c)
			continue
		}
		w := winners[i]
		conflicts = append(conflicts, Problem{
			ContainerID: c.containerID,
			Label:       c.label,
			Path:        c.path,
			Kind:        KindConflict,
			Detail: fmt.Sprintf("%s is taken by port %d of container %s (the earliest claim wins)",
				w.path, w.port, w.containerName),
		})
	}
	return winners, conflicts
}

// overlap reports whether two socket paths cannot coexist: they are equal, or
// one would have to be a directory on the way to the other.
func overlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}
