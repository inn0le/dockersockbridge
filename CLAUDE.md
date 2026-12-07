# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

`dockersockbridge` is a macOS-only daemon, run as a launchd agent. It reads `sockbridge.<container port>: <path>` labels on Docker containers and keeps Unix sockets under a base directory (`/tmp/dockersockbridge`) that proxy to the containers' published TCP ports. It exists so that sandboxed tools, which cannot open TCP connections to localhost, can reach services in containers.

## Commands

```
make build    # bin/dockersockbridge, version from git describe
make test     # go test -race ./...
make lint     # golangci-lint run (v2 config; includes gofmt and goimports)
make fix      # go fix -diff ./...  (prints a patch, must be empty)
make mocks    # mockery, regenerates */mocks_test.go from .mockery.yaml
go test -race ./internal/supervisor -run TestListTimeoutsNeverEndTheSession
goreleaser check
HOMEBREW_TAP_TOKEN=dummy goreleaser release --snapshot --clean   # local build, cask lands in dist/
```

Tests in `internal/docker`, `internal/fsutil`, `internal/proxy` and `internal/reconcile` bind Unix sockets and TCP ports. Inside the Claude Code sandbox they fail with `bind: operation not permitted`; that is the sandbox, not a bug. Ask the user to run `make test` with `!`. `internal/spec`, `internal/supervisor`, `internal/plist` and `cmd/dockersockbridge` run inside the sandbox.

`vendor/` is local only (in `.gitignore`). Run `go get`, `go mod tidy` and `go mod vendor` as bare commands, one per Bash call.

A release is a pushed `v*` tag: `.github/workflows/release.yml` runs GoReleaser, which publishes the archives and commits the cask to `inn0le/homebrew-tap`. The user does commits, pushes and tags.

## Architecture

Data flows one way: `docker` produces a `Snapshot`, `reconcile` turns it into sockets, `supervisor` decides when.

- **`internal/docker`** wraps the moby client and exposes its own types. `Snapshot` lists all running containers (unlabelled ones too: they can be the target of `network_mode: container:x`), with image-inherited labels subtracted. `List` returns only a `Fingerprint` of IDs, network modes and TCP bindings. `Subscribe` reduces start/die events to a coalesced signal. `Resolve` is the pure function from (container, port) to the host address to dial. The client is built from the socket path alone; `DOCKER_HOST` and contexts are ignored on purpose.
- **`internal/spec`** parses labels into mappings and problems.
- **`internal/reconcile`** owns every bridge. `plan` settles competing claims (earliest `StartedAt`, then container ID, then port). `Apply` syncs to a snapshot; `Heal` repairs local damage without Docker (missing socket file, replaced inode, dead accept loop, deleted base) and refreshes mtimes. Problems are comparable values kept in a journal so that each is logged once, when it appears or goes away.
- **`internal/proxy`** is one Unix listener piped to one TCP target. `Close` drops connections and removes the socket file only if its inode is still the bridge's own; `Retire` stops accepting but lets connections finish, which is how a damaged bridge is replaced without cutting anyone off.
- **`internal/fsutil`** holds the filesystem rules: base directory checks, symlink-free mkdir, the 103-byte `sun_path` limit, the flock-based single-instance lock.
- **`internal/supervisor`** is the state machine, on one goroutine with one `select` (`watch.go`): subscription, debounce/retry timer, 30 s ticker, 2 s grace timer. A session is Ping, Subscribe, Snapshot, Apply, in that order. The outer loop in `supervisor.go` handles loss: exit 0 if the Docker socket file is gone (launchd's `KeepAlive.PathState` starts the agent again), one immediate reconnect with sockets kept if the session lived 10 s, otherwise `CloseAll` and a 1 to 30 s backoff.
- **`cmd/dockersockbridge`** has the `run`, `plist` and `version` subcommands on stdlib `flag`. `upgrade.go` watches the process's own binary by content hash and exits when it was replaced, so that launchd starts the new version after `brew upgrade`.

Things that are easy to break:

- While the event stream is open, a timeout of List, Snapshot or a re-subscription never ends the session (`callFailed` in `watch.go`). A sleeping Mac's engine does not answer during dark wakes, and ending the session there closed all sockets for the night. The strict opening sequence of a session forgives nothing.
- Exit codes: 0 only for "Docker socket gone", a signal, or an upgraded binary; 2 for CLI usage; 1 otherwise. Only `main` exits; libraries return errors.
- Under launchd the process restarts instantly after exit 0 while the Docker socket exists. Do not add an exit path that can loop.
- Homebrew runs a cask's `uninstall` on every upgrade, so `launchctl` lives under `zap` in `.goreleaser.yaml`. `zap delete` runs through sudo and must not be used.

## Conventions specific to this repository

- Interfaces are declared by the consumer. Mocks are generated by mockery with the `matryer` template into `mocks_test.go` next to the tests; add interfaces to `.mockery.yaml` rather than writing fakes by hand.
- `supervisor` and `upgrade` tests run in `testing/synctest` bubbles against mocks; real sockets cannot be used there because fake time would not advance. `reconcile` and `proxy` are tested against real sockets and a real `fsutil`.
- Tests that create sockets use `os.MkdirTemp("", "sb")`, not `t.TempDir()`: the path has to fit into 103 bytes.
- There is no design document. The reason for every constant and non-obvious rule is a comment next to it; keep it that way when changing one.
- Comments, log messages, CLI text, the README and `docs/` are in English. The README is short and written for users: no experiment logs, measured numbers or verification status.
- `docs/notes.md` holds what the README leaves out: exact rules, edge cases, and what was tried on which versions. A new observation goes there, with its date and versions; a change of behaviour described there is updated in the same change.
- `test/manual/` (compose file and scripts for checks against a real engine) is local only, listed in `.git/info/exclude`.
