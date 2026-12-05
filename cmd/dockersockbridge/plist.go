package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/inn0le/dockersockbridge/internal/plist"
)

const defaultAgentName = "dockersockbridge"

func plistCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("plist", flag.ContinueOnError)
	flags.SetOutput(stderr)
	socket := flags.String("docker-socket", "", "path to the Docker socket (required); the real file, not a symlink")
	base := flags.String("base", defaultBase, "directory the Unix sockets are created in")
	name := flags.String("name", defaultAgentName, "launchd label; use a different one per Docker engine")
	logPath := flags.String("log", "", "log file (default ~/Library/Logs/<name>.log)")
	if code, done := parseFlags(flags, args, stderr); done {
		return code
	}
	if *socket == "" {
		return usageError(flags, stderr, "--docker-socket is required")
	}
	if !validAgentName(*name) {
		return usageError(flags, stderr, fmt.Sprintf("--name %q may contain only letters, digits, dots, dashes and underscores", *name))
	}
	if *logPath == "" {
		*logPath = "~/Library/Logs/" + *name + ".log"
	}

	params := plist.Params{Label: *name}
	var err error
	if params.DockerSocket, err = pathFlag("docker-socket", *socket); err != nil {
		return usageError(flags, stderr, err.Error())
	}
	if params.Base, err = pathFlag("base", *base); err != nil {
		return usageError(flags, stderr, err.Error())
	}
	if params.LogPath, err = pathFlag("log", *logPath); err != nil {
		return usageError(flags, stderr, err.Error())
	}
	out, warning, err := renderPlist(params)
	if err != nil {
		diag(stderr, fmt.Sprintf("dockersockbridge plist: %v\n", err))
		return exitFailure
	}
	if warning != "" {
		diag(stderr, "warning: "+warning+"\n")
	}
	return emit(stdout, stderr, string(out))
}

// renderPlist fills in the program path, vets the Docker socket and renders
// the definition. The warning is for the user and does not stop anything.
func renderPlist(params plist.Params) (out []byte, warning string, err error) {
	// The path the command was started by, with symlinks left as they are:
	// after a Homebrew install that is the stable $(brew --prefix)/bin link
	// rather than a versioned directory that the next upgrade removes.
	params.Program, err = os.Executable()
	if err != nil {
		return nil, "", fmt.Errorf("finding the path of this program: %w", err)
	}
	warning, err = plist.CheckSocket(params.DockerSocket)
	if err != nil {
		return nil, "", err
	}
	out, err = plist.Render(params)
	if err != nil {
		return nil, "", err
	}
	return out, warning, nil
}

// validAgentName accepts what is safe both as a launchd label and as a file
// name: letters, digits, dots, dashes and underscores, not starting with a
// dot or a dash.
func validAgentName(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "-") {
		return false
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '.', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

// absolute expands a leading "~" and makes the path absolute. launchd does
// neither, and runs agents with "/" as the working directory.
func absolute(path string) (string, error) {
	if path == "" {
		return "", errors.New("empty path")
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expanding ~: %w", err)
		}
		path = filepath.Join(home, strings.TrimPrefix(path, "~"))
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("making %s absolute: %w", path, err)
	}
	return abs, nil
}
