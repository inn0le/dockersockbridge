// Command dockersockbridge exposes published TCP ports of labelled Docker
// containers as Unix sockets on the host.
package main

import (
	"fmt"
	"io"
	"os"
)

// version is set at build time with -ldflags "-X main.version=...". Apart
// from sentinel errors it is the only package-level variable in the project:
// the linker cannot inject a value anywhere else.
var version = "dev"

// Exit codes. Zero is reserved for outcomes launchd must not treat as a
// failure: the Docker socket is gone, the process was asked to stop, or it
// is making way for an upgraded binary.
const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

const usageText = `dockersockbridge exposes published TCP ports of labelled Docker containers
as Unix sockets on the host.

Usage:
  dockersockbridge <command> [flags]

Commands:
  run      watch Docker and keep the sockets in sync with container labels
  plist    print a launchd agent definition to stdout
  version  print the version

Run "dockersockbridge <command> -h" for the flags of a command.
`

func main() {
	os.Exit(dispatch(os.Args[1:], os.Stdout, os.Stderr))
}

// dispatch runs the subcommand named by args[0] and returns the process exit
// code. It never calls os.Exit itself, so it can be tested.
func dispatch(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		diag(stderr, usageText)
		return exitUsage
	}
	switch args[0] {
	case "run":
		return runCommand(args[1:], stderr)
	case "plist":
		return plistCommand(args[1:], stdout, stderr)
	case "version":
		return emit(stdout, stderr, version+"\n")
	case "help", "-h", "-help", "--help":
		return emit(stdout, stderr, usageText)
	default:
		diag(stderr, fmt.Sprintf("dockersockbridge: unknown command %q\n\n%s", args[0], usageText))
		return exitUsage
	}
}

// emit writes the result of a command to stdout. A failed write (a full
// disk, a closed pipe) becomes a failure exit code: stdout is often
// redirected into a file that the next command is going to use.
func emit(stdout, stderr io.Writer, text string) int {
	if _, err := io.WriteString(stdout, text); err != nil {
		diag(stderr, fmt.Sprintf("dockersockbridge: writing output: %v\n", err))
		return exitFailure
	}
	return exitOK
}

// diag writes a diagnostic to stderr. When stderr itself fails there is no
// channel left to report that on, so this is the one place where a write
// error is dropped.
func diag(stderr io.Writer, text string) {
	//nolint:errcheck // see the function comment
	io.WriteString(stderr, text)
}
