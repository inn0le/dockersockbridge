# dockersockbridge

A background process for macOS that makes TCP ports of Docker containers reachable as Unix sockets on the host. It only touches containers that ask for it with a label.

```yaml
services:
  postgres:
    ports: ["127.0.0.1::5432"]
    labels:
      sockbridge.5432: shop/postgres/.s.PGSQL.5432
```

```console
$ psql "host=/tmp/dockersockbridge/shop/postgres port=5432 user=postgres"
```

## Motivation

The tool was written for the [Claude Code sandbox](https://code.claude.com/docs/en/sandboxing), although nothing in it is specific to Claude, to databases or to a particular Docker engine.

1. On macOS the sandbox blocks direct TCP connections made by sandboxed commands, localhost included. Network traffic goes through a filtering proxy that runs outside the sandbox.
2. One way out is `sandbox.network.allowLocalBinding`. The documentation describes it as letting sandboxed commands "listen on network ports and connect to localhost": that is every local port at once, not just your database.
3. Another is to put `127.0.0.1:5432` into `sandbox.network.allowedDomains`. The allowlist is enforced by the proxy, so it helps only clients that use the proxy; according to the documentation, "most database drivers" ignore the proxy variables and cannot connect even to an allowed host.
4. A Unix socket can be allowed one path at a time with `sandbox.network.allowUnixSockets`, and it should work for any client that can connect to a Unix socket (we tried `psql`). But on macOS containers run inside a VM, and a socket created in a container is not reachable from the host.

So something on the host has to create the socket and forward it to the port the container publishes. dockersockbridge does that, and keeps the set of sockets in step with the containers that are running.

Points 1 to 3 are how the Claude Code documentation describes the sandbox. Of these we checked only that a direct TCP connection to a published port is refused; the two settings in points 2 and 3 we did not try. What we did test is listed under [Claude Code sandbox](#claude-code-sandbox).

## Why macOS only

On Linux a container and the host share one kernel, so there is nothing to bridge: the directory with the service's own Unix socket (for Postgres, `/var/run/postgresql`) can be mounted from the container to the host. We did not need to try that ourselves.

According to its documentation, the Claude Code sandbox is also built differently there (bubblewrap and a separate network namespace instead of Seatbelt), and `allowUnixSockets` is described as a macOS setting. No Linux builds are published.

## Install

```console
$ brew install inn0le/tap/dockersockbridge
```

Then set up the launchd agent as described in [Running](#running).

## Labels

```yaml
labels:
  sockbridge.<container port>: <path>[,<path>...]
```

- One label per port. The port in the key is the **container** port, not the host port.
- The path is relative to the base directory (`/tmp/dockersockbridge` by default). Absolute paths, paths that end in `/` and paths that lead out of the base with `..` are rejected.
- `<project>/<service>/<file>` is a good layout, but it is a convention: the label decides the whole path.
- You choose the file name. libpq wants `.s.PGSQL.<port>`.
- Several comma-separated paths give several sockets for the same port.
- Only labels set on the container count (`--label`, `labels:` in compose, an override file). Labels inherited from the image (`LABEL` in a Dockerfile) are ignored. The Docker API reports both kinds together, so a label counts as inherited when the image has the same key with the same value; repeating an image's label on the container changes nothing. If the image has been deleted the two cannot be told apart: all labels are used and the log says so (`container needs attention`).

A `compose.override.yaml` kept out of version control is a convenient place:

```yaml
services:
  postgres:
    labels:
      sockbridge.5432: shop/postgres/.s.PGSQL.5432
  redis:
    labels:
      sockbridge.6379: shop/redis/redis.sock
  clickhouse:
    labels:
      sockbridge.9000: shop/clickhouse/native.sock
      sockbridge.8123: shop/clickhouse/http.sock
```

## Which ports can be bridged

The bridge connects to **published** ports, the mechanism Docker-compatible engines have in common.

| Container setup | What the bridge does |
|---|---|
| Port published on any address (`0.0.0.0`, `127.0.0.1`, IPv6, a specific IP) | Connects to that address. A wildcard address is dialled as loopback; IPv4 is preferred, `::` becomes `::1` only when there is no IPv4 binding |
| Random host port, port ranges | Reads the actual host port from the Docker API |
| `network_mode: service:x` / `container:x` | Uses the ports published by container `x` |
| `network_mode: host` | Connects to `127.0.0.1:<port>`; whether that reaches the service depends on the engine |
| Port not published | No socket; reported in the log |
| `network_mode: none`, macvlan, ipvlan | No socket: there is no published port to connect to |
| UDP, SCTP | No socket |

The table lists the rules the bridge implements. On OrbStack 2.2.5 these were tried end to end, with requests through the socket from inside the Claude Code sandbox: a port published on `127.0.0.1` and one published on `0.0.0.0` and `::`, both on random host ports, `network_mode: service:x` and `network_mode: host`. A specific IP, an IPv6-only binding and port ranges were not tried; see [Limitations](#limitations-and-what-is-not-verified) for the rest.

A port that is not published yet can be published without risking a clash, loopback only and on a random host port:

```yaml
ports: ["127.0.0.1::5432"]
```

The proxy works at layer 4: it copies bytes in both directions and passes half-closes through, without looking at the protocol.

**The server does not see the original client.** It sees a TCP connection from wherever the engine delivers published ports. On OrbStack 2.2.5 Postgres saw the address of the Docker network gateway (`192.168.215.1`). Keep that in mind for `pg_hba.conf` and similar access rules.

## Running

dockersockbridge is meant to run as a launchd agent that follows the Docker engine: launchd starts it when the Docker socket file appears, and it exits when that file is gone.

```console
$ dockersockbridge plist --docker-socket ~/.orbstack/run/docker.sock > ~/Library/LaunchAgents/dockersockbridge.plist
$ launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/dockersockbridge.plist
$ launchctl print gui/$(id -u)/dockersockbridge | grep -E 'state|runs'
```

`--docker-socket` must be the **real socket file**. `/var/run/docker.sock` is usually a symlink, and `plist` refuses one and prints the real path: when an agent was loaded while the link's target did not exist, launchd did not start it after the target appeared (observed twice on macOS 27.2.1). When `plist` fails, the shell has already created the redirected file, empty; run the command again with the right path.

| Engine | Socket |
|---|---|
| OrbStack | `~/.orbstack/run/docker.sock` |
| Docker Desktop | `~/.docker/run/docker.sock` (from its documentation, not verified) |
| Colima | `~/.colima/default/docker.sock` (from its documentation, not verified) |

Docker is never looked up automatically: `DOCKER_HOST` and docker contexts are ignored.

### `dockersockbridge plist`

Prints a LaunchAgent definition to stdout. It installs and starts nothing.

| Flag | Default | |
|---|---|---|
| `--docker-socket` | required | goes into both `KeepAlive.PathState` and the arguments of `run` |
| `--base` | `/tmp/dockersockbridge` | directory for the sockets |
| `--name` | `dockersockbridge` | launchd label |
| `--log` | `~/Library/Logs/<name>.log` | stdout and stderr of the agent |

For a second engine create a second agent with its own `--docker-socket`, `--base` and `--name`.

### `dockersockbridge run`

What the agent executes. It takes `--docker-socket` (required) and `--base`.

- It subscribes to container `start` and `die` events and rebuilds the set of sockets after each burst of them.
- Every 30 seconds it also repairs local damage (a deleted socket file or base directory) and compares the container list with what it last saw, in case the event stream died silently.
- When the engine stops answering while its socket file still exists (a restart), it keeps retrying with pauses from 1 to 30 seconds. If the connection had been up for at least 10 seconds, the first retry is immediate and the sockets stay open; otherwise the sockets are closed until Docker is back.
- When the Docker socket file is gone, it closes its sockets and exits. launchd may start it once or twice more before it registers that the file is gone (on macOS 27.2.1: at once and again 10 seconds later); those runs exit immediately, so `runs` in `launchctl print` grows by more than one per engine stop.

Exit status: 0 when the Docker socket is gone, the process was asked to stop, or its binary was replaced by an upgrade; 1 when the base directory cannot be used (it fails the checks below, or another instance holds it); 2 for a mistake on the command line.

The log is plain text on stderr, which the agent writes to the `--log` file.

### Upgrading and uninstalling

After `brew upgrade` nothing has to be done. The running agent checks every 10 seconds whether its binary was replaced; once it has seen the new file twice in a row it closes its sockets and exits, and launchd starts the new version. `brew upgrade` leaves the agent's definition alone and does not unload it. In one upgrade that we timed, the agent switched about 20 seconds after `brew upgrade`, and the sockets were away for less than half a second; connections that are open through them at that moment are dropped. To restart the agent by hand:

```console
$ launchctl kickstart -k gui/$(id -u)/dockersockbridge
```

Before `brew uninstall`, stop the agent and remove its definition:

```console
$ launchctl bootout gui/$(id -u)/dockersockbridge
$ rm ~/Library/LaunchAgents/dockersockbridge.plist
```

A plain `brew uninstall` removes only the binary. The agent stays loaded, and the process that is already running keeps serving its sockets from the deleted file; once it exits (the engine stops, you log out) launchd has nothing left to start.

`brew uninstall --zap dockersockbridge` does the cleanup for the default agent name: it unloads the agent, removes its definition and moves the log to the Trash. The base directory `/tmp/dockersockbridge` is left behind, empty of sockets; it disappears with the next reboot.

## Rules you will meet in the log

A problem with a label never stops the process. It is logged as `socket not available` when it appears or changes, not on every pass, and as `problem gone` when it no longer applies (which includes the container stopping). After the connection to Docker was lost and restored, problems that still exist are logged anew.

- **Path length.** A socket path, base included, can be at most 103 bytes (`sun_path` on macOS is 104 bytes with the terminating NUL). With the default base that leaves 81 bytes for the path in the label. The limit also applies to the path a client connects to: `/private/tmp/dockersockbridge/...` is 8 bytes longer than `/tmp/dockersockbridge/...`.
- **Conflicts.** When two ports claim the same path, the container that started first wins; the container ID and then the port number break ties. When the winner stops, the path goes to the next claimant. A path cannot be both a socket and a directory on the way to another socket (`a` and `a/b.sock`).
- **Base directory.** It must be a real directory (not a symlink) owned by you, with no write access for group or others. If it is missing it is created with mode `0700`; its parent has to exist. Directories the bridge creates below it get `0700`, sockets `0600`; a directory that already exists there has to meet the same ownership and write-access rules. Directories are never deleted.
- **Files in the way.** Before binding, an existing file at the path is removed only if it is a socket. A regular file or a directory there is reported and left alone.
- **After a crash.** Sockets left behind refuse connections (`ECONNREFUSED`). One is replaced when its path is claimed again; sockets of containers that no longer exist stay until you delete them or `/tmp` is cleared.
- **One instance per base.** A second process on the same base exits with `base directory ... is in use by process N`.

## Claude Code sandbox

Put **one** entry into the project's `.claude/settings.local.json`, in the `/private/tmp` form:

```json
{
  "sandbox": {
    "network": {
      "allowUnixSockets": ["/private/tmp/dockersockbridge/shop"]
    }
  }
}
```

What was observed on Claude Code 2.1.337 (macOS 27.2.1), each in a single run:

- With no entry, `psql` through the socket fails with `Operation not permitted`; so does a direct TCP connection to the published port.
- `/tmp` is a symlink to `/private/tmp`. When the directory already existed, an entry in either form allowed `psql` to connect through either form of the path.
- When the directory did **not** exist yet at the moment a command started, an entry in the `/tmp/...` form was denied, while with the `/private/tmp/...` form the same command connected through both forms of the path. That is why the `/private/tmp` form is the one to use.
- An entry covers the directory with everything below it (`shop/postgres/...`), and does not cover a sibling whose name merely starts the same (`shop2`).
- Edits to the setting took effect without restarting the session.

A line about the sockets in `CLAUDE.md` helps the agent find them.

The documentation says that when the sandbox is required by an administrator, `allowUnixSockets` entries from a repository's `.claude/settings.json` and `.claude/settings.local.json` are ignored, and the entry has to go into user or managed settings. We have not tested managed setups.

### Security

Sandboxed commands cannot replace the bridge's sockets as long as the sandbox cannot write to the base directory or its parents. That was the case in our test with the default base; it is not the case for a base inside the project directory or inside a path listed in `sandbox.filesystem.allowWrite`.

## Clients

The idea: production code and test code are the same, only configuration differs. Of the clients below we ran only `psql`; the rest follows the clients' own documentation.

Where the socket is just a connection string, no code changes:

| Service | Production | Tests |
|---|---|---|
| Postgres | `host=db.prod port=5432` | `host=/tmp/dockersockbridge/shop/postgres port=5432` |
| MySQL | `tcp(db.prod:3306)` | `unix(/tmp/dockersockbridge/shop/mysql/mysql.sock)` |
| Redis | `redis://cache.prod:6379` | `unix:///tmp/dockersockbridge/shop/redis/redis.sock` |
| MongoDB | `mongodb://mongo.prod` | the socket path, percent-encoded, as the host (`%2Ftmp%2F...`) |
| gRPC (Go) | `dns:///api.prod:443` | `unix:///tmp/dockersockbridge/shop/api/grpc.sock` |

**HTTP** usually does not need a socket. In the Claude Code sandbox the proxy should be enough (**not verified**, put together from the documentation): add `127.0.0.1:<port>` to `allowedDomains`, call the service as `http://127.0.0.1:<port>`, and override `NO_PROXY` for the test run. If you do want a socket: `curl --unix-socket <path> http://<host>/...`; in Go, an `http.Transport` with a `DialContext` that dials `unix` (a fresh `&http.Transport{}`, not `DefaultTransport.Clone()`, which would pick up `HTTP_PROXY`).

**Kafka** uses the address from the connection string only for metadata and then connects to whatever `advertised.listeners` says, so the client needs a custom dialer. franz-go (`kgo.Dialer`), Sarama and segmentio/kafka-go have one; librdkafka-based clients (confluent-kafka-go, kcat) and the Java clients, as far as we know, do not. To keep production code unaware of sockets, let the client constructor accept extra options, hand services a ready client, and let only a test helper install the socket dialer, switched on by an environment variable.

## Similar tools

We found no ready-made equivalent (watch Docker, read labels, create Unix sockets on a macOS host). The closest we know of, described as we understand them:

- **Lima `portForwards`** (`guestSocket` to `hostSocket`): built-in forwarding of Unix sockets from the VM to the host. A good fit for Colima, Rancher Desktop and Lima users who are fine with static configuration. We know of no such mechanism in OrbStack or Docker Desktop.
- Static TCP-to-Unix bridges: `socat`, the `socketbridge` crate, `ssh -L <socket>:<remote socket>`.
- docker-socket-proxy (Tecnativa, wollomatic and others) restricts access to the Docker API, which is a different job.
- docker-mac-net-connect gives access to Docker Desktop containers by IP; no Unix sockets.
- dockward forwards ports to containers selected by label, but TCP to TCP.
- hawse, tsbridge and docker-config-gen follow the same "labels plus Docker events" pattern for tunnels, Tailscale and nginx.
- pgsandbox takes another road: it runs a local Postgres for agents itself, without Docker.

Users report the same restriction in the Cursor sandbox on macOS, so the tool should be useful beyond Claude Code.

## Out of scope

- **`brew services`.** The Docker socket path differs per user and engine, and `PathState` needs a fixed path.
- **An `install` command and Docker auto-detection.** `plist` prints the definition; you decide where it goes and which engine it follows.
- **Testcontainers.** They need the Docker API itself from inside the sandbox.
- **Running the bridge in a container.** On macOS a socket inside the VM is not reachable from the host.
- **Connecting by container IP.** As far as we know that works only on OrbStack.
- **UDP and SCTP, unpublished ports, macvlan and ipvlan.**

## Limitations and what is not verified

Everything was developed and tried on macOS 27.2.1 with OrbStack 2.2.5.

- **Docker Desktop, Colima, Podman:** not verified. That includes their socket paths, whether they remove the socket file when stopped, the format of Podman's events, and Docker Desktop's Resource Saver (the bridge asks for a container list every 30 seconds, which may keep the engine awake or be affected by it).
- **Cost of the 30-second check:** on OrbStack it made no measurable difference. In one five-minute comparison the engine's processes used 4.84 CPU seconds with the bridge running and 4.85 without it; the bridge itself used 0.26 CPU seconds in half an hour.
- **`network_mode: host`** answered on `127.0.0.1` on OrbStack; other engines are not verified.
- **Sleep:** on OrbStack the event stream survived sleeps of 85 seconds and of two minutes: a container started right after waking got its socket through the normal event path, and no Docker call was slow or timed out. Sleeps of several hours are not verified; the 30-second check is there to catch a stream that did not survive.
- **`/tmp` cleanup:** macOS cleans `/tmp` every night with `/usr/libexec/tmp_cleaner`. On macOS 27.2.1 that script deletes regular files whose access, modification and status-change times are all more than three days old, and empty directories not modified for more than three days; it does not look at sockets. An overnight test agreed: of the samples planted in `/tmp`, only the empty directories aged 7, 14 and 30 days were gone. So the sockets and the directories that hold them are safe. An empty directory left behind by a stopped project can disappear after a few days and is created again when the project starts; the `.pid` file stays fresh because the bridge refreshes modification times every 30 seconds.
- **Changes without a `start` or `die` event** (for example disconnecting a running container from the network that publishes its port) are noticed only by the 30-second check.
- **Two spellings of one file** on a case-insensitive volume (`Shop/x.sock` and `shop/x.sock`): the path that was opened first keeps the file, regardless of which container started earlier.
- **HTTP through the sandbox proxy** and **managed Claude Code settings:** not verified.
- The binary is not signed or notarized. The Homebrew cask removes the quarantine attribute after installation, so it starts without a Gatekeeper prompt (checked with Homebrew on macOS 27.2.1). A binary downloaded by hand from the releases page keeps the attribute.

## License

[WTFPL](LICENSE).
