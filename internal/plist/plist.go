// Package plist renders the launchd agent definition for the bridge.
package plist

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"text/template"
	"unicode"
	"unicode/utf8"
)

// Params are the values of one agent definition. All paths must be absolute:
// launchd does not expand "~" and runs agents with "/" as working directory.
type Params struct {
	// Label is the launchd job label.
	Label string
	// Program is the path of the dockersockbridge binary.
	Program      string
	DockerSocket string
	Base         string
	// LogPath receives both stdout and stderr.
	LogPath string
}

// The job is driven by KeepAlive/PathState alone: launchd starts it when the
// Docker socket appears and restarts it for as long as the file exists.
// RunAtLoad is left out on purpose, it would start the job with no engine to
// talk to.
const definition = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>{{xml .Label}}</string>
	<key>ProgramArguments</key>
	<array>
		<string>{{xml .Program}}</string>
		<string>run</string>
		<string>--docker-socket</string>
		<string>{{xml .DockerSocket}}</string>
		<string>--base</string>
		<string>{{xml .Base}}</string>
	</array>
	<key>KeepAlive</key>
	<dict>
		<key>PathState</key>
		<dict>
			<key>{{xml .DockerSocket}}</key>
			<true/>
		</dict>
	</dict>
	<key>StandardOutPath</key>
	<string>{{xml .LogPath}}</string>
	<key>StandardErrorPath</key>
	<string>{{xml .LogPath}}</string>
</dict>
</plist>
`

// Render returns the property list for p.
func Render(p Params) ([]byte, error) {
	if err := p.validate(); err != nil {
		return nil, err
	}
	tmpl, err := template.New("plist").Funcs(template.FuncMap{"xml": escape}).Parse(definition)
	if err != nil {
		return nil, fmt.Errorf("parsing plist template: %w", err)
	}
	var out bytes.Buffer
	if err := tmpl.Execute(&out, p); err != nil {
		return nil, fmt.Errorf("rendering plist: %w", err)
	}
	return out.Bytes(), nil
}

func (p Params) validate() error {
	if p.Label == "" {
		return errors.New("plist: empty label")
	}
	paths := map[string]string{
		"program":       p.Program,
		"docker socket": p.DockerSocket,
		"base":          p.Base,
		"log":           p.LogPath,
	}
	for name, path := range paths {
		if !filepath.IsAbs(path) {
			return fmt.Errorf("plist: %s path %q is not absolute", name, path)
		}
		if !representable(path) {
			return fmt.Errorf("plist: %s path %q contains characters a property list cannot hold", name, path)
		}
	}
	if !representable(p.Label) {
		return fmt.Errorf("plist: label %q contains characters a property list cannot hold", p.Label)
	}
	return nil
}

// representable reports whether s survives XML escaping unchanged in meaning.
// The escaper replaces control characters and invalid UTF-8 with U+FFFD, and
// the plist would then quietly name a different path.
func representable(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	return !strings.ContainsFunc(s, unicode.IsControl)
}

func escape(s string) (string, error) {
	var out strings.Builder
	if err := xml.EscapeText(&out, []byte(s)); err != nil {
		return "", fmt.Errorf("escaping %q: %w", s, err)
	}
	return out.String(), nil
}

// SymlinkError reports a Docker socket path that is a symbolic link.
type SymlinkError struct {
	Path string
	// Target is the real path to use instead.
	Target string
}

func (e *SymlinkError) Error() string {
	return fmt.Sprintf("%s is a symbolic link; launchd needs the real file, use --docker-socket %s", e.Path, e.Target)
}

// CheckSocket vets a Docker socket path for use in PathState.
//
// A symlink is an error (*SymlinkError naming the real path). launchd watches
// the link itself: when the agent is loaded while the link's target does not
// exist, the job is not started after the target appears. That was observed
// twice on macOS 27.2.1 and would mean the bridge silently never runs after a
// reboot.
//
// A missing file is fine, the engine may simply be stopped; it is returned as
// a warning for the user.
func CheckSocket(path string) (warning string, err error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return path + " does not exist right now; the agent will start when it appears", nil
	}
	if err != nil {
		return "", fmt.Errorf("inspecting docker socket: %w", err)
	}
	if info.Mode()&fs.ModeSymlink == 0 {
		return "", nil
	}
	return "", &SymlinkError{Path: path, Target: linkTarget(path)}
}

// linkTarget returns where a symlink finally points. When the chain cannot
// be followed to the end, typically because the target does not exist, the
// link's own destination is the best hint available.
func linkTarget(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	dest, err := os.Readlink(path)
	if err != nil {
		return "<the path the link points to>"
	}
	if !filepath.IsAbs(dest) {
		dest = filepath.Join(filepath.Dir(path), dest)
	}
	return dest
}
