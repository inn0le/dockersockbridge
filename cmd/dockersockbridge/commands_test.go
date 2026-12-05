package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inn0le/dockersockbridge/internal/fsutil"
)

type result struct {
	code   int
	stdout string
	stderr string
}

func invoke(args ...string) result {
	var stdout, stderr bytes.Buffer
	code := dispatch(args, &stdout, &stderr)
	return result{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

func (r result) expect(t *testing.T, code int, stderrPart string) {
	t.Helper()
	if r.code != code {
		t.Errorf("exit code = %d, want %d (stderr: %s)", r.code, code, r.stderr)
	}
	if !strings.Contains(r.stderr, stderrPart) {
		t.Errorf("stderr = %q, want it to contain %q", r.stderr, stderrPart)
	}
}

// shortDir returns a temporary directory with a short path: the base
// directory counts against the 103-byte limit on socket paths.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("removing temp dir: %v", err)
		}
	})
	return dir
}

func TestRunUsageErrors(t *testing.T) {
	invoke("run").expect(t, exitUsage, "--docker-socket is required")
	invoke("run", "--no-such-flag").expect(t, exitUsage, "flag provided but not defined")
	invoke("run", "--docker-socket", "/x/docker.sock", "extra").expect(t, exitUsage, `unexpected argument "extra"`)
	invoke("run", "-h").expect(t, exitOK, "-docker-socket")
}

func TestRunWithoutDockerSocketExitsCleanly(t *testing.T) {
	dir := shortDir(t)
	base := filepath.Join(dir, "base")

	res := invoke("run", "--docker-socket", filepath.Join(dir, "docker.sock"), "--base", base)
	res.expect(t, exitOK, "docker socket does not exist")

	info, err := os.Lstat(base)
	if err != nil {
		t.Fatalf("the base directory was not created: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Errorf("the base directory has mode %04o, want 0700", got)
	}
}

func TestRunWithBusyBase(t *testing.T) {
	dir := shortDir(t)
	base := filepath.Join(dir, "base")
	if err := fsutil.CheckBase(base); err != nil {
		t.Fatal(err)
	}
	lock, err := fsutil.Acquire(base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := lock.Release(); err != nil {
			t.Errorf("Release(): %v", err)
		}
	})

	res := invoke("run", "--docker-socket", filepath.Join(dir, "docker.sock"), "--base", base)
	res.expect(t, exitFailure, "is in use by process")
}

func TestRunWithUnsafeBase(t *testing.T) {
	dir := shortDir(t)
	target := filepath.Join(dir, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(dir, "base")
	if err := os.Symlink(target, base); err != nil {
		t.Fatal(err)
	}

	res := invoke("run", "--docker-socket", filepath.Join(dir, "docker.sock"), "--base", base)
	res.expect(t, exitFailure, "symbolic link")
}

func TestPlistUsageErrors(t *testing.T) {
	invoke("plist").expect(t, exitUsage, "--docker-socket is required")
	invoke("plist", "--docker-socket", "/x/docker.sock", "--name", "../evil").expect(t, exitUsage, "--name")
	invoke("plist", "--docker-socket", "/x/docker.sock", "--name", "").expect(t, exitUsage, "--name")
}

func TestPlistDefaults(t *testing.T) {
	t.Setenv("HOME", "/Users/me")
	socket := filepath.Join(t.TempDir(), "docker.sock")
	if err := os.WriteFile(socket, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	res := invoke("plist", "--docker-socket", socket)
	res.expect(t, exitOK, "")
	if res.stderr != "" {
		t.Errorf("unexpected stderr: %q", res.stderr)
	}
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"<string>dockersockbridge</string>",
		"<string>" + program + "</string>",
		"<string>" + socket + "</string>",
		"<key>" + socket + "</key>",
		"<string>/tmp/dockersockbridge</string>",
		"<string>/Users/me/Library/Logs/dockersockbridge.log</string>",
	} {
		if !strings.Contains(res.stdout, want) {
			t.Errorf("the plist lacks %s:\n%s", want, res.stdout)
		}
	}
}

func TestPlistCustomValues(t *testing.T) {
	t.Setenv("HOME", "/Users/me")
	res := invoke("plist",
		"--docker-socket", "~/.colima/default/docker.sock",
		"--base", "/tmp/dsb-colima",
		"--name", "dockersockbridge.colima",
		"--log", "~/logs/colima.log",
	)
	// The socket does not exist: a warning, and the plist is still printed.
	res.expect(t, exitOK, "warning: /Users/me/.colima/default/docker.sock does not exist")
	for _, want := range []string{
		"<string>dockersockbridge.colima</string>",
		"<string>/Users/me/.colima/default/docker.sock</string>",
		"<string>/tmp/dsb-colima</string>",
		"<string>/Users/me/logs/colima.log</string>",
	} {
		if !strings.Contains(res.stdout, want) {
			t.Errorf("the plist lacks %s:\n%s", want, res.stdout)
		}
	}
}

func TestPlistDefaultLogFollowsName(t *testing.T) {
	t.Setenv("HOME", "/Users/me")
	res := invoke("plist", "--docker-socket", "/x/docker.sock", "--name", "bridge2")
	if want := "<string>/Users/me/Library/Logs/bridge2.log</string>"; !strings.Contains(res.stdout, want) {
		t.Errorf("the plist lacks %s:\n%s", want, res.stdout)
	}
}

func TestPlistRejectsSymlinkedSocket(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "docker.sock")
	target := filepath.Join(dir, "stopped", "docker.sock")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	res := invoke("plist", "--docker-socket", link)
	res.expect(t, exitFailure, "--docker-socket "+target)
	if res.stdout != "" {
		t.Errorf("a plist was printed for a symlinked socket:\n%s", res.stdout)
	}
}

func TestAbsolute(t *testing.T) {
	t.Setenv("HOME", "/Users/me")
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	tests := map[string]string{
		"/var/run/docker.sock": "/var/run/docker.sock",
		"~":                    "/Users/me",
		"~/x/docker.sock":      "/Users/me/x/docker.sock",
		"rel/docker.sock":      filepath.Join(cwd, "rel/docker.sock"),
		"/a/../b":              "/b",
		// "~user" is not expanded: it is a relative path like any other.
		"~other/x": filepath.Join(cwd, "~other/x"),
	}
	for in, want := range tests {
		got, err := absolute(in)
		if err != nil || got != want {
			t.Errorf("absolute(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := absolute(""); err == nil {
		t.Error(`absolute("") succeeded`)
	}
}
