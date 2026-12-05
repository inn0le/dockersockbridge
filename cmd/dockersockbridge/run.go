package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/inn0le/dockersockbridge/internal/docker"
	"github.com/inn0le/dockersockbridge/internal/fsutil"
	"github.com/inn0le/dockersockbridge/internal/reconcile"
	"github.com/inn0le/dockersockbridge/internal/supervisor"
)

// defaultBase lives in /tmp because socket paths are limited to 103 bytes
// and a home directory would use up most of that.
//
// A note for anyone who lists it in a sandbox configuration: on macOS /tmp is
// a symlink to /private/tmp, and the Claude Code sandbox entry has to be
// written in the /private/tmp form. With the /tmp form, a command that
// started before the directory existed was denied on both spellings; with
// the /private/tmp form it connected (observed on Claude Code 2.1.337).
const defaultBase = "/tmp/dockersockbridge"

// minLabelRoom is the space a base should leave for the relative path from a
// label. "shop/postgres/.s.PGSQL.5432" takes 27 bytes; below 40 a realistic
// project/service/file layout stops fitting.
const minLabelRoom = 40

func runCommand(args []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("run", flag.ContinueOnError)
	flags.SetOutput(stderr)
	socket := flags.String("docker-socket", "", "path to the Docker socket (required)")
	base := flags.String("base", defaultBase, "directory the Unix sockets are created in")
	if code, done := parseFlags(flags, args, stderr); done {
		return code
	}
	if *socket == "" {
		return usageError(flags, stderr, "--docker-socket is required")
	}
	socketPath, err := pathFlag("docker-socket", *socket)
	if err != nil {
		return usageError(flags, stderr, err.Error())
	}
	basePath, err := pathFlag("base", *base)
	if err != nil {
		return usageError(flags, stderr, err.Error())
	}

	// Every directory and socket the process creates must be private from
	// the moment it exists, before any chmod gets a chance to run.
	syscall.Umask(0o077)

	logger := slog.New(slog.NewTextHandler(stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ctx, stopWatching := restartOnUpgrade(ctx, logger)
	defer stopWatching()

	if err := serve(ctx, logger, socketPath, basePath); err != nil {
		logger.Error("dockersockbridge stopped", "error", err)
		return exitFailure
	}
	logger.Info("dockersockbridge stopped, sockets closed")
	return exitOK
}

// serve runs the bridge until the Docker socket disappears or ctx is
// cancelled (nil), or until something makes the base directory unusable (an
// error).
func serve(ctx context.Context, logger *slog.Logger, socketPath, base string) error {
	if err := fsutil.CheckBase(base); err != nil {
		return err
	}
	lock, err := fsutil.Acquire(base)
	if err != nil {
		return err
	}
	rec := reconcile.New(base, lock, logger)
	defer func() {
		if err := rec.Close(); err != nil {
			logger.Warn("releasing the base directory failed", "error", err)
		}
	}()

	if room := fsutil.MaxSocketPath - len(base) - 1; room < minLabelRoom {
		logger.Warn("the base directory path is long, little room is left for socket paths",
			"base", base, "bytes_left", room, "limit", fsutil.MaxSocketPath)
	}
	logger.Info("dockersockbridge started", "version", version, "docker_socket", socketPath, "base", base)

	sup := supervisor.New(supervisor.Config{
		NewSession:   func() (supervisor.Session, error) { return newSession(socketPath, logger) },
		Reconciler:   rec,
		SocketExists: func() bool { return exists(socketPath) },
		Logger:       logger,
	})
	return sup.Run(ctx)
}

// exists reports whether the Docker socket is there. It follows symlinks:
// /var/run/docker.sock is usually a link that stays behind when the engine
// removes the real file. Only a definite "no such file" counts as absent.
func exists(path string) bool {
	_, err := os.Stat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

// session adapts *docker.Client to supervisor.Session. Go has no covariant
// return types, so the concrete *docker.Subscription has to be turned into
// the supervisor's interface by hand.
type session struct {
	*docker.Client
}

func newSession(socketPath string, logger *slog.Logger) (supervisor.Session, error) {
	client, err := docker.New(socketPath, logger)
	if err != nil {
		return nil, err
	}
	return session{Client: client}, nil
}

func (s session) Subscribe(ctx context.Context) (supervisor.Subscription, error) {
	sub, err := s.Client.Subscribe(ctx)
	if err != nil {
		return nil, err
	}
	return sub, nil
}

// parseFlags parses args. When it reports done, the command must return the
// given exit code: help was requested or the arguments were wrong.
func parseFlags(flags *flag.FlagSet, args []string, stderr io.Writer) (code int, done bool) {
	err := flags.Parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return exitOK, true
	case err != nil:
		return exitUsage, true
	case flags.NArg() > 0:
		return usageError(flags, stderr, fmt.Sprintf("unexpected argument %q", flags.Arg(0))), true
	}
	return 0, false
}

func usageError(flags *flag.FlagSet, stderr io.Writer, message string) int {
	diag(stderr, fmt.Sprintf("dockersockbridge %s: %s\n", flags.Name(), message))
	flags.Usage()
	return exitUsage
}

// pathFlag makes the value of a path flag absolute. The error names the
// flag, so that a bad value reads as the usage error it is.
func pathFlag(name, value string) (string, error) {
	abs, err := absolute(value)
	if err != nil {
		return "", fmt.Errorf("--%s: %w", name, err)
	}
	return abs, nil
}
