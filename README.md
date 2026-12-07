# dockersockbridge

Makes TCP ports of Docker containers reachable as Unix sockets on a macOS host. You put a label on a container, and a socket exists for as long as the container runs.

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

## Why

Sandboxed tools such as [Claude Code](https://code.claude.com/docs/en/sandboxing) cannot open TCP connections on macOS, not even to localhost, so their tests cannot reach a database that runs in Docker. Opening all of localhost to the sandbox is too much, and the sandbox proxy is no help for database drivers, which ignore proxies.

A Unix socket can be allowed one directory at a time, and most clients know how to connect to one. But on macOS containers live in a VM, so a socket inside a container is invisible to the host. dockersockbridge creates the sockets on the host and forwards them to the ports the containers publish.

On Linux none of this is needed: mount the service's own socket directory out of the container.

## Install

```console
$ brew install inn0le/tap/dockersockbridge
$ dockersockbridge plist --docker-socket ~/.orbstack/run/docker.sock > ~/Library/LaunchAgents/dockersockbridge.plist
$ launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/dockersockbridge.plist
```

The second command writes a launchd agent that starts when Docker starts and stops when it stops. Give it the real socket file of your engine. If you pass a symlink such as `/var/run/docker.sock`, it refuses and prints the real path.

| Engine | Socket |
|---|---|
| OrbStack | `~/.orbstack/run/docker.sock` |
| Docker Desktop | `~/.docker/run/docker.sock` |
| Colima | `~/.colima/default/docker.sock` |

Upgrades need nothing: after `brew upgrade` the agent notices the new binary and restarts itself. To remove everything, run `brew uninstall --zap dockersockbridge`.

## Labels

```yaml
labels:
  sockbridge.<container port>: <path>[,<path>...]
```

- The port is the container's port, and it has to be published. `ports: ["127.0.0.1::5432"]` publishes it on loopback with a random host port, which never clashes with anything.
- The path is relative to `/tmp/dockersockbridge`. `<project>/<service>/<file>` works well. For Postgres the file has to be named `.s.PGSQL.<port>`.
- Only labels you set on the container count; labels baked into an image are ignored. A `compose.override.yaml` kept out of version control is a good place for them.
- If two containers claim the same path, the one that started first gets it.
- A socket path can be at most 103 bytes in total. That is a macOS limit.

A mistake in a label never stops the bridge. It shows up in `~/Library/Logs/dockersockbridge.log` as `socket not available`, with the reason.

## Claude Code

Allow the project's directory in `.claude/settings.local.json`:

```json
{
  "sandbox": {
    "network": {
      "allowUnixSockets": ["/private/tmp/dockersockbridge/shop"]
    }
  }
}
```

Write the path with `/private/tmp`, not `/tmp`: only that form works when the directory does not exist yet at the moment a command starts. Clients can use either spelling.

Sandboxed commands cannot tamper with the sockets as long as the sandbox cannot write to `/tmp/dockersockbridge`. That is the case unless you move the base into the project directory or add it to `allowWrite`.

## Connecting

| Service | Connection string |
|---|---|
| Postgres | `host=/tmp/dockersockbridge/shop/postgres port=5432` |
| MySQL | `unix(/tmp/dockersockbridge/shop/mysql/mysql.sock)` |
| Redis | `unix:///tmp/dockersockbridge/shop/redis/redis.sock` |
| HTTP | `curl --unix-socket /tmp/dockersockbridge/shop/api/http.sock http://localhost/` |

The service sees connections coming from the Docker network gateway, not from localhost. Keep that in mind for `pg_hba.conf` and similar access rules.

## Good to know

- Only published TCP ports are bridged. `network_mode: service:x` and `network_mode: host` work too; UDP and containers without a published port do not.
- The bridge follows the engine. It reconnects after an engine restart, exits when Docker stops, and launchd starts it again when Docker is back.
- For a second engine, create a second agent with its own `--docker-socket`, `--base` and `--name`.
- Developed and tested with OrbStack. Docker Desktop and Colima should work but have not been tried.

Exact rules, edge cases and what was tested are in [docs/notes.md](docs/notes.md).

## License

[WTFPL](LICENSE).
