package spec

import (
	"reflect"
	"testing"
)

func TestParse(t *testing.T) {
	tests := []struct {
		name   string
		labels map[string]string
		want   Result
	}{
		{
			name:   "no sockbridge labels",
			labels: map[string]string{"com.docker.compose.project": "shop"},
		},
		{
			name:   "single path",
			labels: map[string]string{"sockbridge.5432": "shop/postgres/.s.PGSQL.5432"},
			want: Result{Mappings: []Mapping{
				{Label: "sockbridge.5432", Port: 5432, Paths: []string{"shop/postgres/.s.PGSQL.5432"}},
			}},
		},
		{
			name: "several labels are ordered by key",
			labels: map[string]string{
				"sockbridge.9000": "shop/ch/native.sock",
				"sockbridge.8123": "shop/ch/http.sock",
			},
			want: Result{Mappings: []Mapping{
				{Label: "sockbridge.8123", Port: 8123, Paths: []string{"shop/ch/http.sock"}},
				{Label: "sockbridge.9000", Port: 9000, Paths: []string{"shop/ch/native.sock"}},
			}},
		},
		{
			name:   "several paths with spaces",
			labels: map[string]string{"sockbridge.6379": "a/redis.sock, b/redis.sock"},
			want: Result{Mappings: []Mapping{
				{Label: "sockbridge.6379", Port: 6379, Paths: []string{"a/redis.sock", "b/redis.sock"}},
			}},
		},
		{
			name:   "different spellings collapse into one path",
			labels: map[string]string{"sockbridge.80": "a//x.sock,./a/x.sock,a/b/../x.sock"},
			want: Result{Mappings: []Mapping{
				{Label: "sockbridge.80", Port: 80, Paths: []string{"a/x.sock"}},
			}},
		},
		{
			name:   "port boundaries",
			labels: map[string]string{"sockbridge.1": "one.sock", "sockbridge.65535": "max.sock"},
			want: Result{Mappings: []Mapping{
				{Label: "sockbridge.1", Port: 1, Paths: []string{"one.sock"}},
				{Label: "sockbridge.65535", Port: 65535, Paths: []string{"max.sock"}},
			}},
		},
		{
			name:   "a bad path does not hide a good one",
			labels: map[string]string{"sockbridge.80": "/abs.sock,ok.sock"},
			want: Result{
				Mappings: []Mapping{{Label: "sockbridge.80", Port: 80, Paths: []string{"ok.sock"}}},
				Problems: []Problem{{Label: "sockbridge.80", Path: "/abs.sock", Reason: "path must be relative to the base directory"}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Parse(tt.labels); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Parse() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestParseRejects(t *testing.T) {
	tests := []struct {
		name     string
		key      string
		value    string
		wantPath string
	}{
		{name: "non-numeric port", key: "sockbridge.pg", value: "x.sock"},
		{name: "empty port", key: "sockbridge.", value: "x.sock"},
		{name: "port zero", key: "sockbridge.0", value: "x.sock"},
		{name: "port above range", key: "sockbridge.65536", value: "x.sock"},
		{name: "negative port", key: "sockbridge.-1", value: "x.sock"},
		{name: "leading zero", key: "sockbridge.05432", value: "x.sock"},
		{name: "protocol suffix", key: "sockbridge.5432/tcp", value: "x.sock"},
		{name: "absolute path", key: "sockbridge.80", value: "/tmp/x.sock", wantPath: "/tmp/x.sock"},
		{name: "parent directory", key: "sockbridge.80", value: "../x.sock", wantPath: "../x.sock"},
		{name: "parent directory after clean", key: "sockbridge.80", value: "a/../../x.sock", wantPath: "a/../../x.sock"},
		{name: "bare parent directory", key: "sockbridge.80", value: "..", wantPath: ".."},
		{name: "empty value", key: "sockbridge.80", value: ""},
		{name: "current directory", key: "sockbridge.80", value: ".", wantPath: "."},
		{name: "trailing slash", key: "sockbridge.80", value: "shop/pg/", wantPath: "shop/pg/"},
		{name: "NUL byte", key: "sockbridge.80", value: "a\x00b", wantPath: "a\x00b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Parse(map[string]string{tt.key: tt.value})
			if len(got.Mappings) != 0 {
				t.Errorf("Mappings = %+v, want none", got.Mappings)
			}
			if len(got.Problems) != 1 {
				t.Fatalf("Problems = %+v, want exactly one", got.Problems)
			}
			problem := got.Problems[0]
			if problem.Label != tt.key || problem.Path != tt.wantPath || problem.Reason == "" {
				t.Errorf("Problem = %+v, want label %q, path %q and a reason", problem, tt.key, tt.wantPath)
			}
		})
	}
}

func TestParseEmptyElement(t *testing.T) {
	got := Parse(map[string]string{"sockbridge.80": "a.sock,,b.sock,"})
	wantMappings := []Mapping{{Label: "sockbridge.80", Port: 80, Paths: []string{"a.sock", "b.sock"}}}
	if !reflect.DeepEqual(got.Mappings, wantMappings) {
		t.Errorf("Mappings = %+v, want %+v", got.Mappings, wantMappings)
	}
	if len(got.Problems) != 2 {
		t.Errorf("Problems = %+v, want two empty-path problems", got.Problems)
	}
}

func TestHasLabels(t *testing.T) {
	if HasLabels(map[string]string{"other": "x"}) {
		t.Error("HasLabels() = true for labels without the prefix")
	}
	if !HasLabels(map[string]string{"other": "x", "sockbridge.bogus": ""}) {
		t.Error("HasLabels() = false for a label with the prefix")
	}
}
