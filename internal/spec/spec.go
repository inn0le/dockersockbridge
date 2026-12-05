// Package spec parses sockbridge.* container labels into socket mappings.
package spec

import (
	"path"
	"slices"
	"strconv"
	"strings"
)

// LabelPrefix starts every label the bridge reads. The part after it is the
// container port.
const LabelPrefix = "sockbridge."

// Mapping asks for one container port to be reachable through each of Paths.
type Mapping struct {
	// Label is the label key the mapping came from.
	Label string
	// Port is the container port, not the host port.
	Port uint16
	// Paths are cleaned socket paths relative to the base directory.
	Paths []string
}

// Problem describes a label, or one path of a label, that was rejected.
type Problem struct {
	Label string
	// Path is the offending path as written in the label; empty when the
	// label key itself is invalid.
	Path   string
	Reason string
}

// Result is the outcome of parsing one container's labels. A bad label never
// hides the good ones: both lists can be non-empty.
type Result struct {
	Mappings []Mapping
	Problems []Problem
}

// HasLabels reports whether any label uses the sockbridge prefix.
func HasLabels(labels map[string]string) bool {
	for key := range labels {
		if strings.HasPrefix(key, LabelPrefix) {
			return true
		}
	}
	return false
}

// Parse extracts mappings from container labels. Labels without the
// sockbridge prefix are ignored. The result is ordered by label key.
func Parse(labels map[string]string) Result {
	keys := make([]string, 0, len(labels))
	for key := range labels {
		if strings.HasPrefix(key, LabelPrefix) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)

	var res Result
	for _, key := range keys {
		port, ok := parsePort(strings.TrimPrefix(key, LabelPrefix))
		if !ok {
			res.Problems = append(res.Problems, Problem{
				Label:  key,
				Reason: "label key must be sockbridge.<port> with a port between 1 and 65535",
			})
			continue
		}
		paths, problems := parsePaths(key, labels[key])
		res.Problems = append(res.Problems, problems...)
		if len(paths) > 0 {
			res.Mappings = append(res.Mappings, Mapping{Label: key, Port: port, Paths: paths})
		}
	}
	return res
}

// parsePort accepts only the canonical decimal form, so that "5432" and
// "05432" cannot both claim the same port from two different labels.
func parsePort(s string) (uint16, bool) {
	port, err := strconv.ParseUint(s, 10, 16)
	if err != nil || port == 0 || strconv.FormatUint(port, 10) != s {
		return 0, false
	}
	return uint16(port), true
}

func parsePaths(label, value string) ([]string, []Problem) {
	var (
		paths    []string
		problems []Problem
	)
	for raw := range strings.SplitSeq(value, ",") {
		raw = strings.TrimSpace(raw)
		cleaned, reason := cleanPath(raw)
		if reason != "" {
			problems = append(problems, Problem{Label: label, Path: raw, Reason: reason})
			continue
		}
		if !slices.Contains(paths, cleaned) {
			paths = append(paths, cleaned)
		}
	}
	return paths, problems
}

// cleanPath normalizes one path from a label so that different spellings of
// the same file ("a//x.sock", "./a/x.sock") compare equal. It returns a
// non-empty reason when the path is rejected.
func cleanPath(raw string) (cleaned, reason string) {
	switch {
	case raw == "":
		return "", "empty path"
	case strings.ContainsRune(raw, 0):
		return "", "path contains a NUL byte"
	case path.IsAbs(raw):
		return "", "path must be relative to the base directory"
	case strings.HasSuffix(raw, "/"):
		// Cleaning would silently turn "shop/pg/" into a socket named
		// "shop/pg", which is unlikely to be what was meant.
		return "", "path must name a socket file, not a directory"
	}
	cleaned = path.Clean(raw)
	switch {
	case cleaned == ".":
		return "", "path does not name a file"
	case cleaned == ".." || strings.HasPrefix(cleaned, "../"):
		return "", "path must not leave the base directory"
	}
	return cleaned, ""
}
