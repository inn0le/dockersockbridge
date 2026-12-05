package plist

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func defaultParams() Params {
	return Params{
		Label:        "dockersockbridge",
		Program:      "/opt/homebrew/bin/dockersockbridge",
		DockerSocket: "/Users/me/.orbstack/run/docker.sock",
		Base:         "/tmp/dockersockbridge",
		LogPath:      "/Users/me/Library/Logs/dockersockbridge.log",
	}
}

func customParams() Params {
	return Params{
		Label:        "dockersockbridge.colima",
		Program:      "/usr/local/bin/dockersockbridge",
		DockerSocket: "/Users/R&D <team>/.colima/default/docker.sock",
		Base:         "/tmp/dsb-colima",
		LogPath:      "/var/log/colima-bridge.log",
	}
}

// TestRenderGolden compares the output with the files in testdata. Run the
// test with UPDATE_GOLDEN=1 to rewrite them after an intended change.
func TestRenderGolden(t *testing.T) {
	tests := map[string]Params{
		"default.plist": defaultParams(),
		"custom.plist":  customParams(),
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := Render(params)
			if err != nil {
				t.Fatalf("Render(): %v", err)
			}
			golden := filepath.Join("testdata", name)
			if os.Getenv("UPDATE_GOLDEN") != "" {
				if err := os.WriteFile(golden, got, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("Render() differs from %s:\n%s", golden, got)
			}
			if bytes.Contains(got, []byte("RunAtLoad")) {
				t.Error("the plist sets RunAtLoad")
			}
		})
	}
}

// TestRenderPassesPlutil lets the system's own parser judge the output.
func TestRenderPassesPlutil(t *testing.T) {
	plutil, err := exec.LookPath("plutil")
	if err != nil {
		t.Skip("plutil is not available")
	}
	for name, params := range map[string]Params{"default": defaultParams(), "custom": customParams()} {
		t.Run(name, func(t *testing.T) {
			data, err := Render(params)
			if err != nil {
				t.Fatalf("Render(): %v", err)
			}
			file := filepath.Join(t.TempDir(), "agent.plist")
			if err := os.WriteFile(file, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.CommandContext(t.Context(), plutil, "-lint", file).CombinedOutput(); err != nil {
				t.Errorf("plutil -lint: %v\n%s", err, out)
			}
		})
	}
}

func TestRenderRejects(t *testing.T) {
	tests := map[string]func(p *Params){
		"empty label":     func(p *Params) { p.Label = "" },
		"relative socket": func(p *Params) { p.DockerSocket = "docker.sock" },
		"tilde in log":    func(p *Params) { p.LogPath = "~/Library/Logs/x.log" },
		"relative base":   func(p *Params) { p.Base = "tmp/base" },
		"empty program":   func(p *Params) { p.Program = "" },
		"control character in socket": func(p *Params) {
			p.DockerSocket = "/tmp/a\x01b/docker.sock"
		},
		"newline in log":      func(p *Params) { p.LogPath = "/tmp/a\nb.log" },
		"invalid UTF-8":       func(p *Params) { p.Base = "/tmp/\xff" },
		"control in the name": func(p *Params) { p.Label = "bridge\x07" },
	}
	for name, breakIt := range tests {
		t.Run(name, func(t *testing.T) {
			params := defaultParams()
			breakIt(&params)
			if out, err := Render(params); err == nil || out != nil {
				t.Errorf("Render() = %q, %v; want an error and no output", out, err)
			}
		})
	}
}

func TestCheckSocket(t *testing.T) {
	t.Run("existing file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "docker.sock")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if warning, err := CheckSocket(path); warning != "" || err != nil {
			t.Errorf("CheckSocket() = %q, %v; want no warning and no error", warning, err)
		}
	})
	t.Run("missing file is a warning", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "docker.sock")
		warning, err := CheckSocket(path)
		if err != nil {
			t.Fatalf("CheckSocket() error = %v, want nil", err)
		}
		if !strings.Contains(warning, "does not exist") {
			t.Errorf("warning = %q, want it to say the file does not exist", warning)
		}
	})
	t.Run("symlink with a target", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "real.sock")
		if err := os.WriteFile(target, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "docker.sock")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		// The hint must be the fully resolved path, and on macOS the
		// temporary directory itself sits behind a symlink.
		resolved, err := filepath.EvalSymlinks(target)
		if err != nil {
			t.Fatal(err)
		}
		expectSymlinkError(t, link, resolved)
	})
	t.Run("symlink without a target", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "stopped", "docker.sock")
		link := filepath.Join(dir, "docker.sock")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		expectSymlinkError(t, link, target)
	})
	t.Run("relative symlink without a target", func(t *testing.T) {
		dir := t.TempDir()
		link := filepath.Join(dir, "docker.sock")
		if err := os.Symlink("run/docker.sock", link); err != nil {
			t.Fatal(err)
		}
		expectSymlinkError(t, link, filepath.Join(dir, "run", "docker.sock"))
	})
}

func expectSymlinkError(t *testing.T, link, wantTarget string) {
	t.Helper()
	warning, err := CheckSocket(link)
	var symlink *SymlinkError
	if !errors.As(err, &symlink) {
		t.Fatalf("CheckSocket() error = %v, want *SymlinkError", err)
	}
	if warning != "" {
		t.Errorf("CheckSocket() returned warning %q beside an error", warning)
	}
	if symlink.Target != wantTarget {
		t.Errorf("Target = %q, want %q", symlink.Target, wantTarget)
	}
	if !strings.Contains(err.Error(), "--docker-socket "+wantTarget) {
		t.Errorf("error %q does not suggest the real path", err)
	}
}
