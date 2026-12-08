# Notes

Details that do not fit into the README: exact rules, edge cases, and what was actually tried and seen while the tool was built.

The observations are a record, not a promise. They were made between 5 and 8 December 2026 on macOS 27.2.1 with OrbStack 2.2.5 and Claude Code 2.1.337, most of them in a single run. Where the code depends on one of them, the same reason is written as a comment next to the constant or rule.

## Why a Unix socket

How the Claude Code documentation describes the sandbox on macOS:

1. Direct TCP connections of sandboxed commands are blocked, localhost included. Network traffic goes through a filtering proxy that runs outside the sandbox.
2. `sandbox.network.allowLocalBinding` lets sandboxed commands "listen on network ports and connect to localhost": every local port at once, not just one database.
3. `127.0.0.1:5432` in `sandbox.network.allowedDomains` is enforced by the proxy, so it helps only clients that use the proxy. According to the documentation, "most database drivers" ignore the proxy variables.
4. `sandbox.network.allowUnixSockets` allows one path at a time and works for any client that can connect to a Unix socket.

Of points 1 to 3 only the first was checked (a direct TCP connection to a published port is refused). The two settings in points 2 and 3 were not tried.

On Linux a container and the host share one kernel, so the directory with the service's own socket (for Postgres, `/var/run/postgresql`) can be mounted to the host. According to the documentation the sandbox is also built differently there (bubblewrap and a network namespace instead of Seatbelt), and `allowUnixSockets` is described as a macOS setting. None of that was tried.

Users report the same restriction in the Cursor sandbox on macOS.

## Claude Code sandbox

Tested with Postgres published on `127.0.0.1:55432` and a socket at `/tmp/dockersockbridge/test/.s.PGSQL.5432`.

| Entry in `allowUnixSockets` | `psql` through `/tmp/...` | `psql` through `/private/tmp/...` |
|---|---|---|
| both forms | connects | connects |
| only `/tmp/dockersockbridge/test` | connects | connects |
| only `/private/tmp/dockersockbridge/test` | connects | connects |
| none | `Operation not permitted` | `Operation not permitted` |

- A direct TCP connection to `127.0.0.1:55432` from the sandbox: `Operation not permitted`.
- **Directory missing when the command starts.** With an entry in the `/tmp/...` form the command waited for the socket and was then denied through both forms of the path; the next command connected. With an entry in the `/private/tmp/...` form the same command connected through both forms. This is why the README tells you to write `/private/tmp`.
- An entry covers the directory with everything below it (`t4/pg/...`) and does not cover a sibling whose name merely starts the same (`t42`).
- Edits to the setting took effect without restarting the session.
- With the directory not writable for the sandbox, `touch` and `bind` of a new socket in it failed with `Operation not permitted`.
- **With the directory also listed in `sandbox.filesystem.allowWrite`,** a sandboxed command could create a file, bind a new socket, delete an existing socket and bind its own in its place (the inode changed). `psql` then got `Connection refused` at that path. So the only protection against tampering is that the sandbox cannot write to the base directory or its parents. Whether `bind` needs the `allowUnixSockets` entry or only the write permission was not separated, and nobody tried to actually accept connections with the planted socket.
- The documentation says that when the sandbox is required by an administrator, `allowUnixSockets` entries from a repository's `.claude/settings.json` and `.claude/settings.local.json` are ignored and the entry has to go into user or managed settings. Not tested.

A line about the sockets in a project's `CLAUDE.md` helps the agent find them.

## Labels

- One label per port. The port in the key is the container port, not the host port, written canonically (`5432`, not `05432`).
- The path is relative to the base directory. Rejected: absolute paths, empty elements, a trailing `/`, a NUL byte, and anything that leads out of the base with `..`. `a//x.sock` and `./a/x.sock` are the same path.
- Several comma-separated paths give several sockets for the same port.
- You choose the file name. libpq wants `.s.PGSQL.<port>`.
- The Docker API reports a container's labels merged with those of its image. A label counts as inherited, and is ignored, when the image has the same key with the same value; repeating an image's label on the container therefore changes nothing. If the image has been deleted the two cannot be told apart: all labels are used and the log says so (`container needs attention`).

## Which ports can be bridged

| Container setup | What the bridge does |
|---|---|
| Port published on any address | Connects to that address. A wildcard address is dialled as loopback; IPv4 is preferred, `::` becomes `::1` only when there is no IPv4 binding |
| Random host port, port ranges | Reads the actual host port from the Docker API |
| `network_mode: service:x` / `container:x` | Uses the ports published by container `x` |
| `network_mode: host` | Connects to `127.0.0.1:<port>` |
| Port not published | No socket; reported in the log |
| `network_mode: none`, macvlan, ipvlan | No socket: there is no published port |
| UDP, SCTP | No socket |

What the API returned on OrbStack: `-p 127.0.0.1::80` gave `127.0.0.1:32768`; `-p 80` gave `0.0.0.0:32769` and `:::32769`; with `--network host` the port list was empty and `127.0.0.1:80` answered from the host; `--network container:<name>` was reported as `container:<full ID>`.

Tried end to end, with requests through the socket from inside the sandbox: a port on `127.0.0.1`, a port on `0.0.0.0` and `::` (both on random host ports), `network_mode: service:x` and `network_mode: host`. A specific IP, an IPv6-only binding and port ranges were not tried.

The proxy works at layer 4: it copies bytes in both directions and passes half-closes through.

The server does not see the original client. On OrbStack Postgres saw the address of the Docker network gateway (`192.168.215.1`).

## How the bridge follows the engine

- It subscribes to container `start` and `die` events and rebuilds the set of sockets after each burst (200 ms of quiet, at most 1 s).
- Every 30 seconds it repairs local damage (a deleted socket file or base directory, a dead accept loop), refreshes modification times and compares the container list with what it last saw. If the list changed and no event explains it within 2 seconds, it subscribes again: the event stream may have died silently.
- A change that emits neither `start` nor `die` (for example disconnecting a running container from the network that publishes its port) is noticed only by this check.
- When the event stream ends while the Docker socket file still exists, it reconnects with pauses from 1 to 30 seconds. If the session had lived for at least 10 seconds, the first attempt is immediate and the sockets stay open; otherwise they are closed until Docker is back.
- When the Docker socket file is gone, it closes its sockets and exits with status 0. launchd starts it again when the file reappears.
- While the event stream is open, a Docker call that times out never ends the session; see [Sleep](#sleep).
- A socket file deleted by somebody else is replaced within 30 seconds. Connections that were open through the old one keep working.

Exit status: 0 when the Docker socket is gone, the process was asked to stop, or its binary was replaced by an upgrade; 1 when the base directory cannot be used; 2 for a mistake on the command line.

## Rules you will meet in the log

A problem with a label never stops the process. It is logged as `socket not available` when it appears or changes, not on every pass, and as `problem gone` when it no longer applies. After the connection to Docker was lost and restored, problems that still exist are logged anew.

- **Path length.** A socket path, base included, can be at most 103 bytes (`sun_path` on macOS is 104 bytes with the terminating NUL). With the default base that leaves 81 bytes for the path in the label. The limit also applies to the path a client connects to: `/private/tmp/dockersockbridge/...` is 8 bytes longer than `/tmp/dockersockbridge/...`.
- **Conflicts.** When two ports claim the same path, the container that started first wins; the container ID and then the port number break ties. When the winner stops, the path goes to the next claimant. A path cannot be both a socket and a directory on the way to another socket (`a` and `a/b.sock`).
- **Two spellings of one file** on a case-insensitive volume (`Shop/x.sock` and `shop/x.sock`): the path that was opened first keeps the file, regardless of which container started earlier.
- **Base directory.** It must be a real directory (not a symlink) owned by you, with no write access for group or others. If it is missing it is created with mode `0700`; its parent has to exist. Directories the bridge creates below it get `0700`, sockets `0600`; a directory that already exists there has to meet the same rules. Directories are never deleted.
- **Files in the way.** Before binding, an existing file at the path is removed only if it is a socket. A regular file or a directory there is reported and left alone; once it is gone the socket appears within 30 seconds.
- **After a crash.** Sockets left behind refuse connections (`ECONNREFUSED`). One is replaced when its path is claimed again; sockets of containers that no longer exist stay until you delete them or `/tmp` is cleared.
- **One instance per base.** A second process on the same base exits with `base directory ... is in use by process N`.

## OrbStack

- The real socket file is `~/.orbstack/run/docker.sock`; `/var/run/docker.sock` is a symlink to it.
- `orb restart docker`: the socket file and its inode did not change. The event stream ended cleanly right after the `kill`, `stop` and `die` events of the containers.
- `orb stop` and quitting the app: the stream closed in the same second, the file disappeared 2 to 3 seconds later. On start the file appeared in the same second, with a new inode.
- Around every start, stop and restart there is a window of 1 to 4 seconds in which the socket accepts connections and nobody answers (polled with `_ping` every 200 ms, 1 s timeout). A request without a deadline made in that window hangs. The timeouts in `internal/docker` and the ten one-second probes at the start of a session are sized against this window.

## launchd

The agent is driven by `KeepAlive.PathState` on the Docker socket file alone; there is no `RunAtLoad`.

- File present at load: the job started at once. After the process exited, launchd restarted it in the same second.
- File removed: the job was not killed and not restarted. File back: the job started within a second.
- Loaded while the file was missing: no start until the file appeared.
- **Symlink.** When the agent was loaded while the link's target did not exist, launchd did not start it after the target appeared (`runs = 0` after two minutes; reproduced twice). This is why `plist` refuses a symlink and prints the real path. When `plist` fails, the shell has already created the redirected file, empty.
- After the engine stops, launchd may start the process once or twice more before it registers that the file is gone (seen: at once and again 10 seconds later). Those runs exit immediately, so `runs` in `launchctl print` grows by more than one per engine stop.
- After a reboot and login the agent came up by itself.

## Sleep

- Short sleeps (85 seconds, two minutes) with the lid closed: the event stream survived, a container started right after waking got its socket through the normal event path, and no Docker call was slow or timed out.
- A first overnight test was worthless: a keep-awake utility was running, so the Mac never slept.
- A real night (v0.1.0): during its brief wake-ups ("dark wakes") the Mac lets the engine VM run too little to answer. Calls timed out although the event stream stayed open. The rule at the time, "a second timeout in a row means the connection is lost", closed every socket for more than six hours and wrote 39 log lines.
- The rule since then: while the event stream is open, a timeout of a list, a snapshot or a re-subscription never ends the session. The sockets stay as they are, a snapshot that timed out is retried with pauses growing from 1 to 30 seconds, and the log gets one line when the silence begins (`docker does not answer in time; ...`) and one when it ends (`docker answers again`). A real stop of the engine ends the event stream or fails with a transport error, and both still end the session.
- What the rule costs: if an engine hangs for good while keeping the event stream open, the sockets stay stale for as long as it does.
- A night with the new rule (v0.1.1, about eight hours asleep, a dark wake roughly every quarter of an hour, the longest three minutes): the log got one `docker does not answer in time` line when the Mac fell asleep and one `docker answers again` when it woke up. No socket was closed and the process was not restarted. The first container list after waking took 8 seconds.

## `/tmp` cleanup

macOS cleans `/tmp` every night with `/usr/libexec/tmp_cleaner` (launchd job `com.apple.tmp_cleaner`). On macOS 27.2.1 the script deletes regular files whose access, modification and status-change times are all more than three days old, and empty directories not modified for more than three days. It does not look at sockets.

An overnight test agreed. Samples aged 1, 2, 3, 7, 14 and 30 days were planted in `/tmp`: a regular file, a dead socket, a live socket, an empty and a non-empty directory. Only the empty directories aged 7, 14 and 30 days were gone.

So the sockets and the directories that hold them are safe. An empty directory left behind by a stopped project can disappear after a few days and is created again when the project starts. The `.pid` file stays fresh because the bridge refreshes modification times every 30 seconds.

## Cost of the 30-second check

On OrbStack it made no measurable difference. In one five-minute comparison the engine's processes used 4.84 CPU seconds with the bridge running and 4.85 without it. The bridge itself used 0.26 CPU seconds in half an hour.

## Homebrew

- The binary is not signed or notarized. The cask removes the quarantine attribute after installation, so the binary starts without a Gatekeeper prompt. A binary downloaded by hand from the releases page keeps the attribute.
- `dockersockbridge plist` writes the path the command was started as, without resolving symlinks: `/opt/homebrew/bin/dockersockbridge`, which survives upgrades.
- **Upgrade.** Homebrew runs a cask's `uninstall` on every upgrade, so the cask has no `uninstall` step that touches launchd; `brew upgrade` leaves the agent's definition alone and does not unload it. The running agent checks every 10 seconds whether its binary was replaced, by content hash. Once it has seen the new file twice in a row it closes its sockets and exits, and launchd starts the new version. In one upgrade that was timed, the switch came about 20 seconds after `brew upgrade` and the sockets were away for less than half a second. Connections open at that moment are dropped. To restart by hand: `launchctl kickstart -k gui/$(id -u)/dockersockbridge`.
- **Plain `brew uninstall`** removes only the binary. The agent stays loaded, and the process that is already running keeps serving its sockets from the deleted file; once it exits, launchd has nothing left to start. To clean up by hand:

  ```console
  $ launchctl bootout gui/$(id -u)/dockersockbridge
  $ rm ~/Library/LaunchAgents/dockersockbridge.plist
  ```

- **`brew uninstall --zap`** does that for the default agent name and moves the log to the Trash. The base directory is left behind, empty of sockets, and disappears with the next reboot: Homebrew runs `zap delete` through sudo, which asks for a password and aborts the zap halfway, so the cask does not use it.

## Clients

Only `psql` was actually run. The rest follows the clients' own documentation.

| Service | Connection string |
|---|---|
| Postgres | `host=/tmp/dockersockbridge/shop/postgres port=5432` |
| MySQL | `unix(/tmp/dockersockbridge/shop/mysql/mysql.sock)` |
| Redis | `unix:///tmp/dockersockbridge/shop/redis/redis.sock` |
| MongoDB | the socket path, percent-encoded, as the host (`%2Ftmp%2F...`) |
| gRPC (Go) | `unix:///tmp/dockersockbridge/shop/api/grpc.sock` |

**HTTP** may not need a socket. In the Claude Code sandbox the proxy should be enough (put together from the documentation, not tried): add `127.0.0.1:<port>` to `allowedDomains`, call the service as `http://127.0.0.1:<port>`, and override `NO_PROXY` for the test run. With a socket: `curl --unix-socket <path> http://<host>/...`; in Go, an `http.Transport` with a `DialContext` that dials `unix` (a fresh `&http.Transport{}`, not `DefaultTransport.Clone()`, which would pick up `HTTP_PROXY`).

**Kafka** uses the address from the connection string only for metadata and then connects to whatever `advertised.listeners` says, so the client needs a custom dialer. franz-go (`kgo.Dialer`), Sarama and segmentio/kafka-go have one; librdkafka-based clients (confluent-kafka-go, kcat) and the Java clients, as far as we know, do not. To keep production code unaware of sockets, let the client constructor accept extra options and let only a test helper install the socket dialer.

## Similar tools

No ready-made equivalent was found (watch Docker, read labels, create Unix sockets on a macOS host). The closest, described as we understand them:

- **Lima `portForwards`** (`guestSocket` to `hostSocket`): built-in forwarding of Unix sockets from the VM to the host. A good fit for Colima, Rancher Desktop and Lima users who are fine with static configuration. We know of no such mechanism in OrbStack or Docker Desktop.
- Static TCP-to-Unix bridges: `socat`, the `socketbridge` crate, `ssh -L <socket>:<remote socket>`.
- docker-socket-proxy (Tecnativa, wollomatic and others) restricts access to the Docker API, which is a different job.
- docker-mac-net-connect gives access to Docker Desktop containers by IP; no Unix sockets.
- dockward forwards ports to containers selected by label, but TCP to TCP.
- hawse, tsbridge and docker-config-gen follow the same "labels plus Docker events" pattern for tunnels, Tailscale and nginx.
- pgsandbox runs a local Postgres for agents itself, without Docker.

## Out of scope

- **`brew services`.** The Docker socket path differs per user and engine, and `PathState` needs a fixed path.
- **An `install` command and Docker auto-detection.** `plist` prints the definition; you decide where it goes and which engine it follows. `DOCKER_HOST` and docker contexts are ignored.
- **Testcontainers.** They need the Docker API itself from inside the sandbox.
- **Running the bridge in a container.** On macOS a socket inside the VM is not reachable from the host.
- **Connecting by container IP.** As far as we know that works only on OrbStack.
- **UDP and SCTP, unpublished ports, macvlan and ipvlan.**

## Not verified

- Docker Desktop, Colima, Podman: their socket paths (taken from their documentation), whether they remove the socket file when stopped, the format of Podman's events, and Docker Desktop's Resource Saver, which the 30-second container list may keep awake or be affected by.
- `network_mode: host` on engines other than OrbStack.
- HTTP through the sandbox proxy, and Claude Code with managed settings.
