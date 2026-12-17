# CairnOS

A self-hosted agent runtime in one static Go binary. Workflows are TOML files
describing a DAG of actions; the engine runs them with retries and circuit
breakers, under budget caps. On top of that sit a bounded agent loop for
self-planning tasks, a durable schedule queue, memory and a document vault,
chat with a confirmation gate, and an MCP server and client. gRPC is the API
core, with a JSON/HTTP gateway generated from the same protos. The React web UI
for building workflows and watching runs is not in the binary: it is a separate
build in [`web/`](./web/README.md) that talks to that gateway.

## Install

You need:

- Go 1.27.2 or newer, the floor `go.mod` sets.
- Node 22.22.2 or a later 22, 24.15.0 or a later 24, or 26 and up, only to
  build the web UI in `web/`.
- Docker or Podman, only for the integration tests (`make test-integration`)
  and on a host that runs `sandbox_exec` actions.

From a clone (also what `make build` wraps):

```sh
go install ./cmd/cairnos    # installs cairnos into $GOBIN (default ~/go/bin)
```

Or straight from the module path, no clone needed:

```sh
go install github.com/chadit/CairnOS/cmd/cairnos@latest
```

Either way you get the full binary: engine, CLI, serve, chat, MCP. The web UI is
not part of it. Build it from `web/` and serve the static bundle beside the
gateway, as [web/README.md](./web/README.md) describes. Check the binary landed
with `cairnos help`.

## Initialize and run your first workflow

```sh
cairnos init      # writes a starter config and examples/ under ~/.cairnos
cairnos validate ~/.cairnos/examples/hello.toml
cairnos run ~/.cairnos/examples/hello.toml
```

The run prints a table like this:

```text
ACTION  RUNNER  STATUS     ATTEMPT  COST     OUTPUT              ERROR
echo    mock    succeeded  1        $0.0000  echo: hello, world
greet   mock    succeeded  1        $0.0000  hello, world

run 01M78QKJGN998AS3DXQYAHG0BP (hello): succeeded
```

`hello.toml` runs two actions on the built-in `mock` runner, so it needs no
model, API key, or logged-in CLI, and it works the same from a clone or a
module path install. Two `succeeded` rows mean the install works.
`cairnos init --dir <path>` picks a different home; pass the same `--dir` to
`run`.

To send a real prompt next, the
[quickstart workflow](./examples/agents/quickstart/README.md) runs one through
a CLI tool you have already logged into on this machine, such as `codex` or
`claude`.

`cairnos help` lists every command. These are the ones the rest of this README
doesn't walk through; `cairnos <command> -h` gives each one's flags.

| Command     | What it does                                                                                                                                                                |
| ----------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `runs`      | Inspect stored runs: `list`, `show <run-id>`, `steps <run-id> <action>`, `replay <run-id>`, `approve <run-id> [<action>]`.                                                  |
| `memory`    | Manage memory entries: `add`, `get <id>`, `rm <id>`, `search`, `export`, `import`.                                                                                          |
| `vault`     | Manage vault documents: `put`, `get <id>`, `query`.                                                                                                                         |
| `rules`     | Manage language rules: `set <lang> [<project>] <key> <value>`, `get <lang> [<project>]`, `import <dir>`.                                                                    |
| `keys`      | Manage API access keys: `add`, `list`, `enable <id>`, `disable <id>`.                                                                                                       |
| `workspace` | Manage workspaces and members: `create <name>`, `list`, `add-member`, `members`.                                                                                            |
| `auth`      | Revoke one token with `revoke --jti X`, or every live token of a key with `revoke --key K`.                                                                                 |
| `webhook`   | Manage webhook triggers: `add <file>`, `list`, `rotate <workflow>`, `remove <workflow>`.                                                                                    |
| `a2a`       | Agent-to-Agent protocol: `card` prints this node's signed agent card.                                                                                                       |
| `mcp`       | `serve` runs CairnOS as a stdio MCP server for an external client; `publish` and `import` work with an MCP registry.                                                        |
| `hive`      | Hive network: `subscribe` pulls shared tips into the suggestion queue, `publish <id>` shares an approved suggestion when publishing is on, `status` prints the hive config. |
| `cost`      | Aggregate per-workflow usage and cost from run history.                                                                                                                     |
| `pause`     | Pause a workflow so it starts no new runs until resumed.                                                                                                                    |
| `resume`    | Resume a paused workflow.                                                                                                                                                   |
| `budget`    | Show a workflow's budget spend, limit, and pause state.                                                                                                                     |
| `audit`     | List governance audit actions: pause, resume, terminate.                                                                                                                    |
| `prune`     | Delete runs and outputs past the retention window.                                                                                                                          |
| `health`    | Exit 0 when the config loads and the store answers.                                                                                                                         |

### Vault document ids belong to a workspace

A vault document id is unique within its workspace. Two workspaces can each
keep a document with the id `notes`, and neither one sees the other's.

Earlier releases kept one id space for every workspace. The first time this
release opens a vault database written by one of them, it moves the
`documents` table onto the per-workspace key:

- SQLite rebuilds the table in one transaction and keeps every row's entry in
  the keyword index. Once rebuilt, the table carries a stable integer key, as
  a new one does, so a SQL dump taken after the upgrade and then restored
  keeps keyword search working. If the open is stopped partway, the database
  stays as it was and the next open tries again. A second process that opens
  the vault while a very large migration is still running can fail with
  "database is locked", and it opens cleanly when you start it again. In
  testing, 200,000 documents migrated in about one second, and this failure
  showed up at 2,000,000 documents.
- Postgres replaces the primary key in one transaction while it holds an
  exclusive lock on the table, so vault reads and writes wait until it
  finishes. The open waits up to 10 seconds for that lock. While it waits, its
  queued lock request also holds up every vault query that arrives after it.
  If the wait runs out, the open fails. A second node on this release that
  starts while the migration runs waits behind it with no time limit.
- Both remove link rows whose source document is not in the link's own
  workspace. An earlier release let one workspace overwrite another's document
  and keep its own links for it. The text that overwrite replaced cannot be
  recovered.

The change is one-way. Once this release has opened the database, an earlier
release can still delete vault documents but can no longer put them, because
its writes no longer match the table's key. Back up the vault database first
if you might roll back. On SQLite, take that backup by copying the database
file, with its `-wal` file if there is one, while CairnOS is stopped, or with
`sqlite3 .dump --preserve-rowids`, and not with a plain `.dump`, because the
table before the upgrade keeps its row numbers in no column, so a plain dump
renumbers the rows on restore and keyword search then returns the wrong
documents with no error. On Postgres, stop every node that
runs an earlier release before you upgrade. The first node to start on this
release migrates the table for all of them.

### Link directories under the CairnOS home, not files

CairnOS reads a file it keeps under `~/.cairnos` only when it is a regular file
or a symlink with a relative target that stays in the same directory. A target
that goes through `..` is refused even when it comes back inside. That covers
context docs, skills, rule files, and the update and model records. A
symlink with an absolute target or one that leads out of its directory is
refused, and so is a named pipe or a directory. To keep these files somewhere
else, such as a dotfiles repo, link the directory instead of each file.
`cairnos memory import --from` and `cairnos rules import` read their
directory the same way, so a cloned directory cannot pull in a file from
elsewhere on the machine. `config.toml` and the cached model files follow a
symlink wherever it leads. `cairnos update` reads `secrets.env`, or the file
`env_file` names, through a symlink, but the pull it runs replaces the link
with a regular file and leaves the linked file as it was.

## Deploy it as a service, not an installed CLI

Don't `go install` the binary onto your PATH and call that a deployment. The
long-lived process is `cairnos serve`: it owns the scheduler and its work
queue, the chat backend, the MCP server, the gRPC API and the HTTP gateway the
web UI talks to, and the metrics endpoint. A bare CLI install gives you one-shot
runs and nothing durable.

The same binary is also the client. `cairnos chat` talks to a running serve,
and `cairnos schedule` and `cairnos runs` open the service's store directly, so
keep the binary where the service runs and use it from there (or over SSH).

### One command

```sh
./bin/cairnos service setup                  # user service (systemd or launchd)
sudo ./bin/cairnos service setup --system    # machine-wide (Linux, for now)
```

`setup` detects the supervisor, writes the unit, seeds a `0600` env file for
secrets, and starts the service. `--dry-run` prints exactly what it would do
first. `cairnos service status` asks the supervisor how the service is doing,
and `cairnos service uninstall` removes the unit while keeping config, data,
and the env file.

User mode is the default and covers everything an agent normally does. Reach
for `--system` only when workflows must control the machine itself (packages,
other services, other users' files); it creates a dedicated `cairnos` account
and keeps root as the installer, never the runtime. On Linux, user services
keep running after logout once linger is on; setup tries to enable it and
prints the one sudo command when it can't. Supported today: systemd (user or
system) and launchd (user). runit and Windows still need the manual path.

Prefer to write the unit yourself? The equivalents:

### systemd

```ini
[Unit]
Description=CairnOS runtime
After=network-online.target
Wants=network-online.target

[Service]
User=cairnos
ExecStart=/opt/cairnos/cairnos serve --dir /var/lib/cairnos
Restart=on-failure
# Secrets (API keys, webhook URLs) come from the environment, never the
# config file.
EnvironmentFile=/etc/cairnos/env

[Install]
WantedBy=multi-user.target
```

### Container

```sh
docker build -t cairnos .
export CAIRNOS_AUTH_HS256_SECRET="$(openssl rand -hex 32)"
docker run -d --name cairnos \
  -v cairnos-data:/data \
  -e CAIRNOS_API_GRPC=0.0.0.0:7777 \
  -e CAIRNOS_API_HTTP=0.0.0.0:8080 \
  -e CAIRNOS_AUTH_ENABLED=true \
  -e CAIRNOS_AUTH_TLS_TERMINATED=true \
  -e CAIRNOS_AUTH_HS256_SECRET \
  -p 127.0.0.1:7777:7777 -p 127.0.0.1:8080:8080 -p 127.0.0.1:9090:9090 \
  cairnos
```

The image's default command is `serve --dir /data`. Ports: gRPC on 7777, the
JSON/HTTP gateway on 8080, Prometheus metrics on 9090. The runtime stage is one
alpine release pinned by digest, and the binary runs as the nonroot account,
uid and gid 65532, with its home at /home/nonroot.

Serve binds `127.0.0.1` when an address has no host, and a loopback bind inside
the container cannot be reached through a published port, so the recipe binds
`0.0.0.0`. Serve refuses a non-loopback bind unless auth is on and
`tls_terminated` says a TLS proxy fronts every connection. The
`127.0.0.1:` publish prefixes keep every port on the host's loopback, so that
holds as long as anything reaching CairnOS from another machine comes through a
TLS-terminating reverse proxy. The metrics port has no auth, which is one more
reason to keep it on the host's loopback. Those prefixes limit only the host
side, so any container on the same Docker network can still reach 7777 and 8080
in plaintext and 9090 with no auth. Run CairnOS on its own Docker network, or
keep containers you do not trust off its network. The signing secret must be at least 32 bytes;
keep it somewhere durable, since a new secret invalidates every issued token.

With auth off, `auth.serve_without_auth_on_network = true` also gets past the
bind check. It does nothing with auth on, so it cannot stand in for
`tls_terminated`, and it opens the API to anything that can reach the ports,
other containers on the same network included. Keep auth on.

Mint an access key inside the container, then trade it for a token:

```sh
docker exec cairnos cairnos keys add --dir /data --label me --scopes read:run
curl -s -X POST http://127.0.0.1:8080/v1/login -d '{"key":"<key>"}'
```

Send the token as `Authorization: Bearer <token>`. By default only health,
login, `/openapi.json`, and `/routes` answer without one, and any other gateway
call without a token gets a 401. Turning on A2A adds the public
`/.well-known/agent.json` card, OAuth/OIDC login adds `/v1/oauth/login` and
`/v1/oauth/callback`, and webhooks add `POST /v1/hooks/{token}` and
`/v1/hooks/test/{token}`, which take the token in the path instead.

## Keeping a host current

A host that runs CairnOS as a service and does no development has two moving
parts, and they move for different reasons.

**Workflows move on their own.** A `[source.<name>]` checkout is fetched and
reset by whatever schedule you gave the `source` runner, so a workflow file or a
script living in that repository reaches the host without anyone logging in.
Push it, wait for the next sync, and it is there. When the source sets
[`workflows`](#finding-workflows-in-a-source), a new workflow file with a
`schedule` key is scheduled after the next sync, and one deleted from the
repository is unscheduled, so nobody runs `cairnos schedule add` on the host.

**CairnOS does not.** The binary the service runs is the one someone built from
a clone on that host. It changes when someone runs `cairnos update` or deploys
the clone, or on its own once [`[update] auto`](#letting-serve-update-itself) is
on.

### Update CairnOS before the workflow that needs it

That split comes with one rule. When a change in a synced source needs a newer
CairnOS, update the host first and let the source change land after.

Say a workflow starts using the six-field cron with a seconds field:

```toml
[workflow]
name     = "heartbeat"
schedule = "*/30 * * * * *"
```

A CairnOS built before that field existed reads the file and rejects it. The
stored schedule keeps firing on the cadence it was added with, the daemon loads
the file again at every fire, and every fire fails at the load:

```text
level=ERROR msg="scheduled run failed" schedule=sch_01J... workflow=heartbeat
  error="load /srv/team-workflows/workflows/heartbeat.toml: 1 error(s): workflow.invalid:
  schedule \"*/30 * * * * *\" must be a 5-field cron expression or an @-shorthand"
```

Nothing in the repository looks wrong, because nothing in it is wrong. The file
is fine and the binary reading it is old, and it stays that way until the binary
changes. The recovery is the deploy that should have come first:

```sh
cairnos update                # sync the clone, rebuild, pull secrets, restart on change
journalctl --user -u cairnos -n 50
```

The next fire loads the same file against the new binary and runs it. No run was
queued while it was failing, so there is no backlog to drain and nothing to
replay by hand.

`cairnos update` does the whole sequence in the order that matters, and it has
two ways to get a new binary. Which one it takes depends on where the running
binary lives.

**A binary built from a clone follows that clone.** The binary lives at
`<clone>/bin/cairnos`, so the clone is one directory up. The update fetches the
clone's remote, the one its branch tracks or `origin`, and puts the clone on
that remote's default branch as `git clone` recorded it in
`refs/remotes/<remote>/HEAD`. Then it rebuilds. A clean clone already on that
branch is fast-forwarded, which is the normal case.

Anything else is reset onto the default branch. Uncommitted changes and
untracked files git doesn't ignore are thrown away, and so are local commits. A
detached HEAD or another checked-out branch goes back to the default branch,
whose local copy is recreated at the fetched tip. One WARN line names the reason,
every discarded path as a `git status --short` line, and every dropped commit by
short sha and subject, so the journal shows what went. Ignored files stay, `bin/`
and the running binary included. Treat the clone as the host's copy of upstream
rather than somewhere to work: `scripts/deploy.sh` and `make deploy` pass
`--no-fetch`, which leaves the clone alone. A remote with no recorded default
branch falls back to the branch's own upstream, and a clone that tracks nothing
is built as it is.

A published release is never consulted for a clone, so a host tracking main is
never moved back onto an older tag.

**A binary with no clone around it installs the latest GitHub release.** The
latest release is asked for the asset matching this host's `GOOS` and `GOARCH`,
that file and the release's `checksums.txt` are downloaded to a temporary
directory, and the sha256 is checked before anything else touches the file.
Then the binary is written over the running one and the rest of the sequence
carries on from there. A release has to carry `cairnos_<goos>_<goarch>` (with
`.exe` on Windows) for your platform plus `checksums.txt` in `sha256sum`
format. No binary for your platform means there is nothing to install, and the
update says so. A binary with no `checksums.txt` beside it is a broken release,
and the update stops there.

Two things have to agree before a release binary is installed. The tag is
resolved to the commit it points at, following an annotated tag through its own
object, and the asset's embedded `vcs.revision` has to be exactly that commit.
An asset with no stamp, a `+dirty` stamp, or a different commit is refused, so a
release built from a scratch tree or a working copy with edits in it never lands
on a host. When the commit the service already runs is the release's commit,
nothing is downloaded and the secrets pull still runs, because a vault value can
move without the code moving.

Set `GITHUB_TOKEN` or `GH_TOKEN` in the environment to authenticate the lookup,
which lifts GitHub's unauthenticated API rate limit of 60 requests an hour per
IP address. `--source <dir>` names a clone to build instead.

Either way, the new build runs its own `secrets pull` and only then does the
service restart. Secrets before the restart is the part worth keeping straight:
the service reads both environment files once, at startup, so a pull after the
restart would leave the new process on the old values until the next one.

**The restart lets running jobs finish.** Instead of stopping the service under
whatever it was doing, the update asks it to drain: the scheduler stops firing,
the runs already going carry on to their end, and only then does the process
exit and systemd start it on the new binary. A webhook that lands mid-drain
still runs, and the update waits for it. The wait is bounded at 15 minutes, so
one stuck run cannot hold a deploy open; past that the process exits with the
run still going, the same as a plain restart would. `--restart-now` skips the
drain and restarts immediately, which is what you want when the running build
is the thing that is broken. An older service that predates the drain endpoint
is restarted the old way, and the update says so.

Three flags steer that choice. `--source <dir>` builds a named clone, which is
how a binary with no clone around it builds one. `--no-fetch` builds what is
already checked out without fetching or asking for a release. `--no-release`
skips the release lookup a binary outside a clone would make, which leaves
`--source` to name what to build. `scripts/deploy.sh` and `make deploy` pass
`--no-fetch`, so deploying a tree you are working in builds exactly that tree.

On the way out it points `~/.local/bin/cairnos` at the build it just made, so a
login shell runs the same binary the service does. It replaces a symlink aimed
somewhere else, refuses to touch a regular file sitting in that spot, and warns
when `~/.local/bin` is not on your PATH. When it has to create `~/.local` or
`~/.local/bin`, it creates them with mode 0750, so only you and your group can
list them. `--no-link` skips the step.

### Letting serve update itself

`cairnos update` runs when someone runs it. To have the service keep itself
current instead, turn on the `[update]` block in `config.toml`:

```toml
[update]
auto     = true    # default false
interval = "15m"   # default 15m, how often serve checks
```

Every interval, serve works out the wanted revision the same way
`cairnos update` does. For a binary built from a clone that's the commit the
remote's default branch sits on, read after a `git fetch` that moves only
remote-tracking refs. For a binary with no clone around it, it's the
commit the latest release's tag points at. When it matches the revision stamped into the running
binary, nothing happens. When it doesn't, serve logs one line naming both
revisions and runs the sequence the command runs: install the release, or
fast-forward or reset the clone and `make build`, then `secrets pull` and the link. It
checks the new binary carries the wanted stamp, then drains itself the way
`cairnos update` drains it. In-flight runs finish, bounded at 15 minutes, and
the process exits for systemd to start the new binary.

A few things differ from running the command by hand:

- The loop only starts when serve is the main process of the systemd service
  `cairnos service setup` installs, whose `Restart=always` brings a cleanly
  exited serve back. The launchd agent restarts a crash only, and a serve run by
  hand has nothing behind it, so serve logs one warning at startup and leaves
  the loop off.
- A clone with uncommitted changes or local commits is reset onto the upstream
  before the build, the same way `cairnos update` resets it, and the WARN line
  lands in the journal. The loop only acts when the wanted revision differs from
  the running one, so a clone dirtied under a current build waits for the next
  upstream commit. A clone that tracks no upstream wants its own HEAD, as it
  does for `cairnos update`. With uncommitted changes it isn't built, because
  there's nothing to reset it onto and a `+dirty` build would look stale again
  right after the restart.
- The command and the loop take the same lock, `update.lock` in the CairnOS
  home, around an install. A `cairnos update` started while the loop is
  installing stops at once with "another update is already running on this
  host", and the loop waits for the next interval while the command holds it.
- A failed step (a dirty clone with no upstream, a failed reset, a build
  failure, a bad checksum, a failed secrets pull) is logged at ERROR with the
  step and the wanted revision, and the running build keeps serving. That revision isn't tried
  again until the wanted revision moves, so a broken build costs one attempt
  rather than one per interval.
- The revision is written to `auto-update-attempt` in the CairnOS home before
  each attempt starts and cleared once it succeeds, so a serve that dies
  mid-build (the host running out of memory, say) doesn't build it again once
  systemd brings it back. To retry sooner, fix what broke and run
  `cairnos update`, or delete that file and restart the service.
- The source follows the same rule as `cairnos update`: a binary in a clone
  follows that clone's upstream, and only a binary with no clone around it
  follows releases.
- The first check waits one interval after serve starts. `CAIRNOS_UPDATE_AUTO`
  and `CAIRNOS_UPDATE_INTERVAL` override the two keys from the environment.

### Telling whether a host is behind

`cairnos update --check` compares the build the service is running against what
an update would put there: what the clone would build once the update
fast-forwards or resets it, and the commit the latest release's tag points at for a
binary with no clone around it. It reads the revision Go stamps into every binary,
through `/proc`, so a file replaced on disk is not mistaken for the process in
memory:

```sh
cairnos update --check
running: 7929e3e8a1...
wanted:  625fb2e4c9...
```

It exits 3 when the two differ and 0 when they match. A clone the update would
reset also exits 3, even when the revisions match, and a third line says why:

```sh
running: 625fb2e4c9...
wanted:  625fb2e4c9...
reset:   2 changed or untracked path(s); 1 commit(s) not on origin/main
```

On the clone path it
fetches the tracked remote first, which moves only remote-tracking refs, so a
clone nobody has fetched in days still reports the commits waiting upstream. `--no-fetch`
skips the fetch and compares against the local HEAD. Either way the check
changes nothing on the host: the clone stays where it is and there is no build
or restart, so it is safe on a host you only want to look at. A full
`cairnos update` prints the same two revisions before it acts on them. There is
no `cairnos version` subcommand: that stamped revision is how a running build is
identified.

The check reads a systemd user service. Under launchd, or for a `--system`
unit, read the stamp out of the deployed file yourself and compare it to the
clone:

```sh
go version -m /opt/cairnos/cairnos | grep vcs.revision
git -C ~/src/cairnos rev-parse HEAD
```

### After you change a workflow's schedule

A workflow a source [finds](#finding-workflows-in-a-source) follows its file's
`schedule` key: push the edit, and the first sync that fetches it replaces the
stored entry.
Removing the key takes the workflow off the schedule. The steps below are for a
schedule you added by hand.

`cairnos schedule add` copies the `schedule` key into the store, so editing the
file afterwards leaves the stored expression where it was. Replace the entry:

```sh
cairnos schedule list
cairnos schedule remove heartbeat     # the id from the ID column, or the workflow name
cairnos schedule add /srv/team-workflows/workflows/heartbeat.toml
cairnos schedule list                 # the CRON column now reads the new expression
```

The `schedule` key is the only one this applies to. Everything else in the file
is read fresh at each fire.

### What a restart picks up

`config.toml` and the environment files are read once, at startup, so a change to
either needs a restart before the service sees it. Workflow files are read at
every fire, so an edited action, runner or timeout is live on the next one. A
workflow file a source finds needs no restart either, new or removed. A new
binary needs the restart that `cairnos update` already does.

## Secrets from Bitwarden

Every bot token and API key a host needs is otherwise hand-typed into its env
file. If you already keep them as custom fields on one Bitwarden item, CairnOS
can render that item into a second environment file at deployment time.

Name a custom field after the variable it fills and there is nothing to
configure. Every field matching `CAIRNOS_[A-Z0-9_]+` is written under its own
name, so an empty block is a working one:

```toml
[secrets.bitwarden]
```

Fields with names of your own need a line each. A mapping wins when both it and
an inferred field would set the same variable:

```toml
[secrets.bitwarden]
item = "cairnos"

[secrets.bitwarden.fields]
CAIRNOS_BRIDGE_MATTERMOST_TOKEN = "mattermost bot token"
CAIRNOS_RUNNER_ZAI_API_KEY      = "z.ai key"
```

A field named after a Mattermost bot's username is written as that identity's
token, under the `CAIRNOS_BRIDGE_MATTERMOST_<ID>_TOKEN` name the identity reads
first. One vault item can then hold every bot's token under the bot's own name,
with no mapping per bot. A `CAIRNOS_`-named field or a `[secrets.bitwarden.fields]`
mapping for the same variable still wins, and a username field left empty counts
as absent.

`item` is optional here because the credentials file can name it too; set it in
the config when you want one host reading a different item, and the config value
wins. `credentials_file` and `env_file` default to `bitwarden.env` and
`secrets.env` under the CairnOS home. Both take an absolute path or one starting
with `~/` instead, and `~/` expands to your own home directory.

`cli_path` is optional and has no default. It names a `bw` binary for the vault
commands to use when the one on PATH is missing or cannot be used, as the lookup
order below describes. It takes the same path forms, and any other relative path
is read against the CairnOS home:

```toml
[secrets.bitwarden]
cli_path = "~/tools/bw"
```

A `cli_path` this account cannot run is a setup mistake, so it stops the
command instead of being passed over. The lookup order below lists those cases.
A root run against a home another account controls never uses `cli_path`, as the
root rule below explains.

The credentials file holds the vault's API key and master password, and can name
the item as well. Set it up with:

```sh
cairnos secrets auth
```

When the credentials file already exists, the command checks its mode and values
and opens the vault once to prove they work, and it never rewrites the file. When
there is no file but a chezmoi config at `~/.config/chezmoi/chezmoi.toml`, or
under `$XDG_CONFIG_HOME`, holds the API key and master password under
`[data.secret]`, it points `credentials_file` in config.toml at that config
instead of copying the values, so they stay in one file. Otherwise it asks for the
item name, the API key, and the master password, hides the three secrets as you
type them, and writes the file at 0600. A value already set in the environment
stays there and is left out of the file.

To write the file by hand instead, use KEY=VALUE lines:

```sh
install -m 600 /dev/null ~/.cairnos/bitwarden.env
cat >> ~/.cairnos/bitwarden.env <<'EOF'
BW_ITEM=<the item name>
BW_CLIENTID=<client id from the vault API key>
BW_CLIENTSECRET=<client secret>
BW_PASSWORD=<your master password>
EOF
```

If a chezmoi config on the host already carries the same four values under
`[data.secret]`, point `credentials_file` in config.toml at that file instead. A
path ending in `.toml` is read as a chezmoi config, and every other key in it is
ignored:

```toml
[secrets.bitwarden]
credentials_file = "~/.config/chezmoi/chezmoi.toml"
```

```toml
[data.secret]
bw_item_name     = "<the item name>"
bw_client_id     = "<client id from the vault API key>"
bw_client_secret = "<client secret>"
bw_master_key    = "<your master password>"
```

Either file has to be mode 0600 or stricter, because CairnOS refuses a
credentials file that anyone but its owner can read. A restricted root run, as
the root rule below defines it, also reads it only when root owns it: a file
another account owns stops that run with a `bitwarden.credentials` error that
names the path, before anything in the file is read. A value the file leaves out
is read from the environment under its `BW_` name, which is what a host that
injects one of these elsewhere should do. Nothing you put in the file ever
reaches a command line: the API key goes to the login child's environment and the
master password travels in a request body to a loopback daemon, because
arguments are readable from `/proc`.

A host running the system-mode unit keeps its config under `/var/lib/cairnos`
and both environment files under `/etc/cairnos`, and looks for the credentials
file at `/etc/cairnos/bitwarden.env` unless `credentials_file` names another
path. Both commands need to be told:

```sh
sudo cairnos secrets auth --system
sudo cairnos secrets pull --system
```

In system mode, auth never points at a chezmoi config, because the one it would
find belongs to whoever ran sudo, not to the service user.

When root runs against a CairnOS home that another account controls, it takes no
paths from that home's config. Another account controls the home when it owns
the home folder, its `config.toml` or its `tools` folder, a link at any of them
counting by its own owner and by what it leads to, or when group or others may
write one. In system mode that is always the case, because the service account
owns `/var/lib/cairnos`. The rule looks only at those three. Every folder above
the home must also belong to root and be closed to other accounts, or another
account could swap the home itself. Such a run:

- ignores `cli_path`, `env_file` and `credentials_file`, logs one warning that
  names each one set to anything but its default, and uses the defaults for its
  mode, such as `/etc/cairnos/secrets.env` with `--system`;
- keeps and runs its pinned `bw` copy under `/etc/cairnos`, as described below;
- in `secrets auth`, never points `credentials_file` at a chezmoi config and
  never edits `config.toml`;
- reads a credentials file only when root owns it.

With `--dir` in place of `--system`, a restricted run's default files sit inside
that home, which the other account controls, so use `--system` for a system
install.

When root runs against a home only root controls, such as `/root/.cairnos`,
nothing is restricted.

`--system` reads the system install's config on its own, so there is no `--dir`
to remember.

You need the standalone `bw` CLI, not the npm package, since the service user has
no node toolchain. Every `cairnos secrets pull`, and every `cairnos secrets auth`
that checks an existing file, looks for one in this order:

1. The `bw` on the host's PATH, when `bw --version` reports a version that is
   not behind the release CairnOS pins. That binary is yours. CairnOS runs it
   and never moves, replaces or rewrites it.
2. The `bw` that `cli_path` names, when step 1 found nothing it can use and
   that binary passes the same version check. It is yours too, and CairnOS
   leaves it as it found it. A root run against a home another account
   controls skips this step, as the root rule above says, with one warning
   that names the key, and goes on to step 3. A `cli_path` with nothing there, or a `bw` there
   that gives no readable version or is older than the pin, is not an error:
   the run logs one warning that names the path and the reason, and moves on
   to step 3. A `cli_path` that names something this account cannot run is an
   error. That covers a directory, a file without execute permission for this
   account, and a path under a folder this account may not enter. It also
   covers a file the system will not start, either for lack of permission or
   because it is not a program this machine runs (an exec format error). The
   command stops with a `cli.bitwarden_cli_path` error that names the path,
   and it tries no other `bw` and installs nothing. A script whose `#!`
   interpreter is missing fails to start with the same error as a file that
   has gone, so it gets the warning and step 3 instead.
3. The copy CairnOS keeps for itself, when neither step found a `bw` it can
   use: none on PATH, one older than the pin, or one that prints a version
   nothing can compare against (a suffix like `2026.8.0-beta`, or no answer at
   all). It is also used when a call through the `bw` from step 1 or 2 fails in
   a way that means the binary cannot do the job.

That copy lives at `~/.cairnos/tools/bw/<version>/bw`, in a `0700` directory
CairnOS owns. It never goes on PATH, nothing links to it from a PATH directory,
and it is called by its full path. CairnOS downloads it the first time it needs
it, checks the archive and the binary inside it against two digests compiled
into the build, and reuses that file afterwards. A file there that does not hash
to the pin is downloaded again rather than run.

A root run against a home another account controls keeps its copy at
`/etc/cairnos/tools/bw/<version>/bw` instead, in folders only root can enter. The
account that controls the home could swap a copy kept there between the digest
check and the run, so such a run never hashes or runs a copy under the home.

Versions compare number by number across the dots, so `2026.9.0` is newer than
`2026.8.0`, and `2025.12.1` is older than both. A version carrying anything but
digits and dots counts as unreadable, which sends the call to the pinned copy.

Every run says which binary it used and why:

```text
level=INFO msg="using the Bitwarden CLI" path=/usr/bin/bw version=2026.9.1 reason="the host CLI is at or past the pinned version"
level=INFO msg="using the Bitwarden CLI" path=/home/ops/.cairnos/tools/bw/2026.8.0/bw version=2026.8.0 reason="the host CLI is older than the pinned version"
level=INFO msg="using the Bitwarden CLI" path=/home/ops/tools/bw version=2026.9.1 reason="the CLI cli_path names is at or past the pinned version"
```

`cairnos secrets pull --dry-run` resolves the same way and prints the same line,
so you can see which binary a deploy will use before it writes anything.

A failure tells the two cases apart. A CLI that cannot start, cannot reach the
server, or never answers on its own loopback port is the binary's problem, so
the call is tried again through the pinned copy. A rejected API key or master
password is the vault's answer and would read the same from any build, so it
fails once and stops.

If you want a `bw` of your own on PATH, CairnOS installs the pinned release
there for you:

```sh
cairnos secrets install-bw
```

It downloads the pinned release archive, the file name the pin recorded from
`bitwarden/clients`, and refuses any URL that is not a zip in one of that
repository's `cli-v` releases before it fetches anything. It checks the
archive's sha256 against a digest compiled into CairnOS, unpacks the one file
the archive holds, checks that file against a
second compiled-in digest, and installs it at `~/.local/bin/bw`. A download that
does not match is discarded and nothing is written. `--bin-dir` installs
somewhere else, and `--force` replaces a file already sitting at that path.

Running it again is cheap: it hashes the installed file and skips the download
when that hash is the pinned one. It never asks the binary what version it is to
decide, because a file that prints the right version is no evidence of what it
does with your master password. It records the digest it wrote beside the
binary, which is how a later pin bump tells its own previous install from a `bw`
that arrived some other way.

Nothing requires this command. The vault commands find their own `bw` either
way, and one you install here is a host binary like any other, subject to the
order above.

Then pull:

```sh
cairnos secrets pull --dry-run   # resolve everything, report, write nothing
cairnos secrets pull             # write the file
```

Both print the variable names and the path, never a value, so the output is safe
in a deploy log. A mapped field that is missing fails the whole run and writes
nothing, so the service never starts against a half-filled file. An item with no
`CAIRNOS_` field and no mapping table fails the same way, naming the item it
read. With no `[secrets.bitwarden]` block the command says so and exits 0, which
is why `cairnos update` can run it on every host, on every run.

The pull also warns about the credentials your config implies that the item does
not carry: `CAIRNOS_BRIDGE_MATTERMOST_TOKEN` when an identity has no token by any
of the names it reads, and `CAIRNOS_RUNNER_<NAME>_API_KEY` for each openai or
anthropic runner whose `base_url` points off your own network. It is a warning
and not a failure, because the value may be in the hand-written env file beside
the generated one.

`cairnos service setup` points the unit at both files:

```ini
EnvironmentFile=-/home/you/.cairnos/env
EnvironmentFile=-/home/you/.cairnos/secrets.env
```

When `env_file` is set, the second line names that file instead, since it is the
one the pull writes. A system install still loads `/etc/cairnos/secrets.env`,
because a root pull against the service account's home ignores `env_file`. The
unit records the path when setup runs, so after you change `env_file`, run
`cairnos service setup` again. `cairnos update` does not rewrite the unit.

The first stays hand-written and yours. The second is generated whole and
replaced on every pull, so never edit it. The generated file comes second, so it
wins when both set the same variable. On macOS the launchd preamble sources both
in the same order. `cairnos update` pulls on every run, before it decides
whether to restart, and stops there if the pull fails. It restarts when the
build moved or when the pull changed `secrets.env`, so a rotated or renamed
vault field reaches the service without waiting for a code change. When neither
moved it leaves the running service alone. With `env_file` set, the update
compares that file instead, since it is the one the pull writes. When the file is a
symlink, the update hashes it through the link before the pull, as systemd
reads it. The
pull then replaces the link with a regular file holding the new values and
leaves the linked file as it was. A named pipe, a directory, or anything else
that is not a regular file stops the update at the pull step.

Warning: this host now holds Bitwarden API credentials and your master password
on disk at 0600, in whichever file `credentials_file` names. Anyone who can read
files as the service user can open the vault. Use an API key scoped to this
purpose, and treat losing the host as losing the vault.

### Keep secrets out of run history

`cairnos run`, `cairnos runs replay`, `cairnos runs approve`,
`cairnos schedule run`, `cairnos serve`, and `cairnos mcp serve` replace each
secret value they resolve with `[redacted]` before writing it to the run store.
That covers run inputs and errors, action outputs, metadata, and errors, agent
step inputs and outputs, chat messages, and approval messages. The value stays
real inside the run that resolved it, so one action can still hand it to the
next.

Anything that reads the store back sees `[redacted]` where a secret was:

- A parent workflow reads its child's outputs from the store.
- A replay or an approval resume seeds the actions that already succeeded from
  their stored outputs. `cairnos runs replay` warns about each seed that holds
  `[redacted]` and that a re-executed action reads.
- A replay or an approval resume runs on the stored run inputs. When the run
  store replaced a secret in a run's inputs, it records that on the run, and a
  replay or an approval of that run from the CLI or the API is refused before
  anything executes, since the action would otherwise get the placeholder as
  its value. A refused approval leaves the gate pending. A deny still works: it
  records the decision and the run fails the way any denied run does, without
  executing the actions after the gate. Any resume keeps the actions that
  skipped before the hold skipped, so a condition decided before the hold is
  not checked again against the stored inputs. Any resume, a deny included,
  reads the workflow file as it is at that moment, not the file the run
  started with. Deny a held run before you edit its workflow file, because an
  action added or rewired during the hold can run on the deny and would get the
  placeholder.
- The chat agent rebuilds its prompt from stored history on every step, so
  within one turn it sees `[redacted]` in place of a secret a tool returned,
  and it can pass that text into a later tool call.

An action that needs the value gets it by referencing `${{ secrets.NAME }}`
itself, which resolves again when the action starts. For a refused approval,
deny the held run first, then change the workflow to do that, then start a new
run. For a refused replay, change the workflow, then start a new run. A replay
of the same stored run is refused every time, `--force` included, whatever the
workflow file holds.

This does not catch:

- a value shorter than 8 bytes, which stays as it is so ordinary words do not
  get replaced everywhere,
- a changed form of a value, such as base64, a hash, a truncated or split value,
  JSON escaped twice, or the same text in another Unicode normalization form,
- a value that is not valid UTF-8 inside an action output or agent step, since
  the stored JSON holds a replacement character where the invalid bytes were,
- a value the process never resolved, such as a token an API returns, or a
  `CAIRNOS_SECRET_*` variable a CLI runner prints from its inherited environment
  when the workflow never referenced it,
- runner API keys and the OAuth access tokens a credential mints,
- what never goes through the run store: log lines, telemetry, the event stream,
  bridge replies, agent memory, and vault documents,
- rows written before this version, and the seeds a replay copies from them.

A secret that is also an ordinary string gets replaced everywhere that string
appears. Two map keys in one output that differ only by a secret become the same
key, and only one of their values is kept.

Old rows keep what they hold. To clear action and agent step outputs older than
30 days:

```sh
cairnos prune --outputs-older-than 30d
```

That leaves run inputs and errors, action metadata and errors, agent step
inputs, and approval messages in place. `cairnos prune --older-than 30d` deletes
whole runs with their action results, agent steps, and approval messages
instead. Neither touches chat history.

## Working from a clone

```sh
make build           # builds bin/cairnos without touching $GOBIN
./bin/cairnos validate examples/agents/release_monitor/release_monitor.toml
./bin/cairnos run <workflow.toml>   # one-shot run, no service needed
```

One-shot `cairnos run` is for trying a workflow out; anything scheduled or
conversational needs serve.

`make build` regenerates the gRPC and gateway code under `internal/api/gen`
first. `buf` and its plugins are Go tool directives in `go.mod`, so a clone
needs nothing beyond the Go toolchain; the first run downloads them.

### Upgrading dependencies

```sh
make update-deps                    # move every pin the three-day rule allows
./scripts/update-deps.sh --dry-run  # list those moves and change nothing
```

It moves the Go modules, the `go.mod` tool directives, the Go toolchain line,
the buf registry commit `buf.yaml` pins, the npm packages under `web/`, the
commit each GitHub workflow action is pinned to, the `golangci-lint` and
`gosec` versions, the npm-check-updates release the script itself runs, the
Node version CI installs, the postgres image the integration tests start, the
Dockerfile's builder and runtime images, and the Bitwarden CLI pin, then
regenerates the protobuf code. A few Go modules and
npm packages are held where the script's comments say why. It writes files and
stops there: no commit, no push, no tests. At the end it prints
`git status --short`. A step that fails stops the run with the steps before it
applied, so `git status` shows what moved. The Go step is the exception: when
any part of it fails before the module check below passes, the script puts
`go.mod` and `go.sum` back as they were before the run.

Every version it takes has been public for at least three days, because a
hijacked release is usually found and pulled within that time. The run fixes
one cutoff, three days before it started by the system clock, in UTC, and
judges every pin against it. A
version released after the cutoff is skipped for the newest one before it, so
a release published on a Monday arrives with a run on Thursday or later. A
version with no trustworthy release date is held, and the log names it. The
dates come from sources the publisher does not control:

| Pin | Release date |
| --- | --- |
| Go modules, tool directives, linters, toolchain | the commit time proxy.golang.org's `.info` gives, which the dry run prints, and as a second gate when proxy.golang.org first cached the version, read from index.golang.org; both have to be before the cutoff |
| npm packages, and the npm-check-updates release the script runs | the registry's publish time |
| Node version CI installs | the publish time of the GitHub release for its tag, for a release nodejs.org names an LTS codename for |
| GitHub Actions | the GitHub release's publish time, for a release GitHub marks immutable |
| Bitwarden CLI | the GitHub release's publish time and the upload time of both archives the pin hashes |
| buf registry dependency | when the registry created the commit |
| postgres test image | when Docker Hub last pushed the tag, which dates the digest the pin takes |
| Dockerfile builder image | when Docker Hub last pushed `golang:<go line>-alpine`, which dates the digest the pin takes |
| Dockerfile runtime image | when Docker Hub last pushed the alpine release's tag, which dates the digest the pin takes |

The Go check fails rather than guess when index.golang.org has not caught up
with the versions the run just fetched. A mutable action release is held,
since its tag can move to a new commit while its publish time stays put.

Module resolution can raise a module past what the plan chose, so after the
Go step the script checks every changed version in the final module graph and
stops the run when one is younger than the cutoff.

Reading index.golang.org from the cutoff on is the slow part of the Go step.
Three days of the feed is well over a hundred pages, which takes around five
minutes, and a live run reads it twice: once for the plan and once for the
module check. While it reads, the log says how many modules it has checked
out of the total and how far through the index it has read, at most once
every ten seconds. Every request has a time limit. `curl` gets 15 seconds to
connect and two minutes in all. The Go tools give up on a connection after 30
seconds, and on a request after five minutes, or ten in `tools/bwpin`, which
downloads the Bitwarden archives. A request that runs out of time stops the
run with an error that names the host.

Workflow actions are pinned as `owner/repo@<commit> # vX.Y.Z`. A tag such as
`@v7` moves whenever the action's maintainers release, so CI would run
whatever it points at that day, and the script stops on an action pinned that
way. The postgres image the integration tests start is pinned as
`<major>-alpine@sha256:<digest>`. The tag is rebuilt in place, so the pin moves
to the digest a tag carries now only once that tag was last pushed before the
cutoff, and never to a lower major. The Dockerfile's builder is pinned as
`golang:<go line>-alpine@sha256:<digest>` and follows the go line the run
leaves in `go.mod`, so the image builds with the Go release the module asks
for. The official golang images set `GOTOOLCHAIN=local`, so a builder older
than the go line fails the build, and the go line moves only when the builder
can follow it. When `golang:<new line>-alpine` was last pushed within the three
days, or Docker Hub does not list it or gives it a malformed digest, the go
line and the builder both stay, and the log says so. When a module makes
`go mod tidy` raise the go line past the plan, which a dry run cannot see, the
live run checks the builder for that line and stops with `go.mod` and `go.sum`
put back if it cannot follow. The runtime image is pinned as
`alpine:<X.Y.Z>@sha256:<digest>` and moves to the newest alpine X.Y.Z release
Docker Hub last pushed before the cutoff, never to a lower one. A rebuild of
the pinned release moves the digest alone. CI installs one
exact Node release, which moves to the newest LTS release and never
backwards.

The dry run prints one sorted line per pending move with five tab-separated
fields: kind, name, from, to, and the UTC release time. kind is `go`,
`go-toolchain`, `linter`, `npm`, `node`, `action`, `buf`, `image`, or `bitwarden`. It
prints nothing when every pin is current, and its progress goes to stderr. It
reads metadata and runs no fetched tool, so a scheduled job can run it and act
on any output. Every line is checked against those fields before any is
printed, and a malformed line stops the run. Its npm lines cover the versions `web/package.json` pins
and leave out the packages the script holds, but not every peer limit the real
run applies, so a package a new peer range holds back can still appear.

Set `GH_TOKEN` to authenticate the GitHub API calls. Without it they share an
unauthenticated limit of sixty an hour, which a shared CI runner's address has
often spent already. The script takes the token out of the environment before
it runs anything, and hands it only to `curl` on stdin and to `tools/bwpin`, so
npm, buf, and the `protoc` plugins never see it. It never prints the token.

Run `make test` and `make lint` before committing any of it. `make lint`
installs both linters into `bin/tools` at the versions the Makefile pins,
instead of using whatever is on PATH.

The Bitwarden CLI pin is the slow part of a bump, and it runs on its own too:

```sh
go run ./tools/bwpin
```

It lists the `bitwarden/clients` releases, takes the highest `cli-v` release
published more than three days ago whose two archives were also uploaded more
than three days ago, and says so and changes nothing when that is already what
is pinned. For each platform it takes the release's `bw-bit-` archive, the build
Bitwarden's own download link serves, or the `bw-` archive of a release from
before Bitwarden renamed them in 2026.11.0, never the `bw-oss-` build, and it
records the archive names it hashed. `-dry-run` prints the move and downloads
nothing.
Otherwise it
downloads both platform archives, hashes each archive and the single `bw`
inside it, and rewrites `internal/cli/bwpin_gen.go`. Upstream publishes no
checksum file for these assets, so the download is the only place those four
digests can come from, which is around 90 MB a bump.

## Model setup

There are two kinds of model runner. Pick per action.

**API runners** call a hosted API directly with a key:

```toml
[runner.anthropic]
model = "claude-sonnet-5"

[runner.openai]
model = "gpt-4.1"

[runner.zai]
type     = "openai"
model    = "glm-5.4"
base_url = "https://api.z.ai/api/paas/v4"
```

A block with a name of its own reads `CAIRNOS_RUNNER_<NAME>_API_KEY`, so the
block above reads `CAIRNOS_RUNNER_ZAI_API_KEY` and each vendor keeps its own
key. `CAIRNOS_RUNNER_OPENAI_API_KEY` and `CAIRNOS_RUNNER_ANTHROPIC_API_KEY`
stay as the fallback for a block that has no key of its own. Keys ride the
environment, never the config file, and a run that finds neither name set stops
and reports both.

`base_url` on a `type = "openai"` block points it at any endpoint that speaks
the OpenAI chat-completions API, which is how a hosted subscription with a
compatible API is reached.

**CLI runners** wrap a tool that carries its own subscription login, so no API
key touches CairnOS at all. Built-ins: `claude`, `codex`, `qwen`, `omp`,
`antigravity`. The first four launch their tools' headless one-shot modes out of
the box (`codex exec`, `claude -p`, `qwen -p`, `omp -p`), so a workflow action
never opens an interactive UI. `antigravity` has no default template and takes
the prompt as a bare positional argument, so give it `args` (shown below) when
your build needs a flag for one-shot mode. Say you have a Codex subscription:
log in once on the host that runs serve (`codex login`), then use it from a
workflow:

```toml
[action.plan]
runner = "codex"
params = { prompt = "Draft the migration plan for ..." }
```

Each CLI runner finds its binary on PATH by default; override the path or argv
when yours differs:

```toml
[runner.codex]
binary = "/usr/local/bin/codex"
# args = ["exec", "{prompt}"]   # the default; override to add flags
```

A wrapper script around one of these tools, such as one that pins a model or
picks a login before it runs the real binary, becomes a runner of its own from
config alone. Set `type` to the built-in whose argv template the script
accepts and point `binary` at the script. The block's name is the runner name a
workflow uses:

```toml
[runner.claude_sonnet]
type   = "claude"                        # start from claude's -p {prompt} template
binary = "/usr/local/bin/claude-sonnet"  # your script: adds --model sonnet, then runs claude
```

For a tool unrelated to the built-ins, pick any of them as the `type` and
replace the template with `args` or `stdin = true`:

```toml
[runner.summarize]
# Any built-in works as the type; args replaces its -p {prompt} template.
type                = "omp"
binary              = "/usr/local/bin/summarize"
# {prompt} becomes the action's prompt param.
args                = ["--format", "markdown", "{prompt}"]
# The default: refuse a prompt that starts with a dash.
allow_dashed_prompt = false
```

A prompt that starts with a dash would reach the binary as a flag, so it is
refused unless `"{prompt}"` follows a `"--"` in `args`, or the block sets
`allow_dashed_prompt = true` for a binary that reads that argument as text.
With `stdin = true` the prompt goes to the binary's standard input instead of
its argv, the dash check no longer applies, and a block with no `args` starts
the binary with no arguments.

A declared runner gets what the built-ins get: its child inherits serve's whole
environment with the `CAIRNOS_HOSTS` and `CAIRNOS_HOST_*` variables added, a
rate-limit refusal retries, and an expired login holds the job. The hold resumes
by itself only for `claude`, `codex`, and `qwen`, so a job held on any other
runner waits for you to resume it.

Warning: that environment carries every secret serve runs with, such as the
runner API keys and, under the installed service, everything in `secrets.env`,
so point `binary` only at a script you trust.

A block can't take a different built-in's name: `[runner.codex]` with
`type = "omp"` stops at startup. A block with no `type` under a name no built-in
owns stops startup too, with an error that names the block and the keys to add:
`type = "<built-in>"`, plus `binary` when the block sets none. A stale or
misspelled block is caught the first time CairnOS starts, not the first time a
workflow uses it.

When a CLI tool's login expires mid-schedule, the job is held rather than
failed. You get a webhook alert on Discord (`CAIRNOS_NOTIFY_DISCORD_WEBHOOK`),
and once you re-authenticate the tool on the host, the queue probes the fresh
credential and resumes the job on its own for the recognized tools. The probe
reads `~/.claude/.credentials.json`, `~/.codex/auth.json`, or
`~/.qwen/oauth_creds.json` inside that tool's own directory. A symlink there is
followed only when its target is relative and stays in the directory. A symlink
with an absolute target or one that leads out, or a file that is not a regular
file, keeps the job held. Serve logs one warning that names the file and the
reason, and another only when the reason changes. A symlink inside the
directory whose target does not exist reads as no login, the same as a missing
file, and is logged only at debug level. To keep a tool's login somewhere else,
link its whole directory.

Chain models with fallback so one expired or rate-limited provider doesn't
stop a workflow:

```toml
[engine.fallback]
codex = ["qwen", "anthropic"]
```

The other built-in runners, the ones no section below covers:

| Runner                   | What it does                                                                                                                                                                 |
| ------------------------ | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `code`                   | Runs an inline Starlark `script`. `load()` fails and nothing outside Starlark is predeclared, so it has no file, OS, or network access.                                      |
| `http`                   | Makes one HTTP request with any method, for GET feeds and JSON APIs.                                                                                                         |
| `webhook`                | POSTs a payload to an HTTP endpoint, as a notification.                                                                                                                      |
| `email`                  | Sends a message over SMTP from `host`, `port` (default 587), and `from`; the password comes from `CAIRNOS_RUNNER_EMAIL_PASSWORD`.                                            |
| `github`                 | Reads releases and lists or creates issues through the GitHub REST API; `CAIRNOS_RUNNER_GITHUB_TOKEN` is optional for public reads.                                          |
| `mcp_client`             | Calls one tool on a remote MCP server over streamable HTTP (`server_url`) or stdio (`command`).                                                                              |
| `memory`                 | Searches, adds to, or loads the memory store, so an agent remembers across runs. Registered only when a memory store is configured.                                          |
| `language_rules_service` | Returns the coding rules for a `language` and optional `project`, from the rules `cairnos rules` manages under serve, or from TOML files under the block's `dir`.            |
| `sandbox_exec`           | Runs one shell command in a locked-down Podman or Docker container. Image, mounts, and network come only from the runner block, and only actions in its `allow_actions` run. |
| `local_fn`               | Calls a Go function registered in-process at wiring time. The stock binary registers none.                                                                                   |
| `mock`                   | Returns canned output or failures from its params, for tests.                                                                                                                |

Chat also offers a read-only `vault_query` tool over the document vault, but it
is not a workflow runner.

### Local model

`cairnos model setup` gives a node its own model. It downloads a pinned
llama.cpp `llama-server` build and a pinned Gemma 4 E4B GGUF, then puts the
server under the same supervisor that runs `cairnos serve`. It also writes the
config block that points a runner at it.

```sh
cairnos model setup            # about 5 GB of download, then a supervised server
cairnos model status           # installed versus pinned, plus a liveness probe
cairnos model check --json     # have the pins fallen behind upstream?
cairnos model upgrade          # re-download, restart, roll back if it won't start
cairnos model uninstall        # stop the service; --purge deletes the download too
```

Defaults: loopback port 8089, a 32K context, and two fewer threads than the
machine has cores so the model server doesn't starve the engine beside it. Each
is a flag (`--port`, `--ctx-size`, `--threads`, `--model`, `--dir`). `--dry-run`
prints the plan and writes nothing. `--no-service` installs the files without
registering a service, and `--offline` refuses to touch the network.

A cached weights file or release archive under `~/.cairnos/model` may be a
symlink, such as one into a shared model store, and setup follows it, since the
pinned digest checks the bytes. A named pipe or a directory in its place fails
setup with an error that names it. `--force` skips the cache and downloads the
file again, which replaces a symlink with the downloaded file.

CPU is fine here. There's no GPU or driver stack to set up. Budget about 5 GB of
disk for the weights and 7-9 GB of memory while the server holds a 32K context.
On a laptop expect a few tokens per second, which suits background workflows
better than an interactive chat.

Setup adds an ordinary openai runner block pointed at loopback after what is
already in `config.toml`:

```toml
[runner.local]
type = "openai"
model = "gemma-4-e4b"
base_url = "http://127.0.0.1:8089/v1"
```

Reach it from a workflow with `runner = "local"`. No API key is involved: the
openai runner skips its key check when `base_url` names loopback, a private
network, or a tailnet address, since a server on your own side of the network
is the one case where demanding a provider credential buys nothing. An edited
block survives a re-run, so change the port or the model and setup will leave
your version alone.

Setup writes the whole file to a temporary file beside it and renames it into
place, the way `cairnos config` edits it, so a reader never sees half a block.
That has three effects. The directory holding `config.toml` has to be writable,
not only the file. The owner and the mode stay as they were, but the new file
gets the group a new file in that directory gets. Two edits at the same moment
keep only one of them. A `config.toml` owned by another account is refused
unless setup runs as root. A symlinked `config.toml` stays a link and its
target gets the block, and a link whose target does not exist is refused with an
error that names both.

One server can feed more than CairnOS. Anything that speaks chat-completions
takes the same endpoint, so another local tool can point at
`http://127.0.0.1:8089/v1` and share the loaded weights instead of starting a
second copy of a 5 GB model.

The supervised server needs systemd (user) on Linux or launchd on macOS.
Everywhere else, run `cairnos model setup --no-service`: it installs the
runtime and the weights and prints the llama-server command to start by hand.

### Host commands

The `exec` runner launches a plain host process on a schedule. It is for the
script that has to run where its logins already live, such as a reconciler
that shells out to a model CLI or to `gh`. There is no container and no
credential handling: the command inherits the environment of the user running
serve.

```toml
[runner.exec]
allow_actions = ["reconcile"]
timeout       = 540
# env = { REPORT_PROJECT = "billing-api" }
```

```toml
[action.reconcile]
runner = "exec"
params = { command = "/path/to/reconciler.py", workdir = "/path/to/scripts" }
```

`stdin` hands a string to the command's standard input, which is how a webhook
receiver gets its payload without it showing up in a process listing:

```toml
[action.approval]
runner = "exec"
params = { command = "/path/to/receiver.sh", stdin = "${{ inputs.payload }}" }
```

A long prompt reads better as its own file. `stdin_file` names one, and the
loader swaps it for `stdin` holding the file's text, so `${{ }}` references
inside the file resolve the same way they do in an inline string:

```toml
[action.summarize]
runner     = "exec"
depends_on = ["fetch"]
params     = { command = "/path/to/llm.sh", stdin_file = "prompt.md" }
```

```markdown
Summarize the report below in five bullet points.

## INPUT

${{ fetch.output }}
```

The path is relative to the workflow file's directory and has to stay inside
it: absolute paths, `..`, and symlinks that lead out are refused. A symlink
with an absolute target is refused even when it points inside the directory,
so link with a relative target. The file must be UTF-8 text of at most 256 KiB,
and it is read whenever the workflow loads, so a missing file fails
`cairnos validate` with the workflow and action named. Set `stdin` or
`stdin_file`, not both. Only the `exec` runner reads stdin, so `stdin_file` on
any other runner, `sandbox_exec` included, is refused rather than dropped.

The file carries the same trust as the workflow file, so keep it under the
same review. Editing it changes the workflow's hash, which `cairnos runs replay`
checks, the same as editing the workflow does. `cairnos suggestions revert`
restores only the workflow's TOML, not an included file, so after a prompt edit
it warns that the restored workflow hashes differently from the saved version.

A definition sent through the API resolves the path against the workflows
directory. Validating one needs only `read:workflow`, and its errors say
whether a file there exists, its kind and size, and whether it is UTF-8, and
can quote `${{ }}` fragments from it. Keep only workflows and their prompts in
the workflows directory for that reason.

`allow_actions` denies by default. An action name absent from the list is
refused at validate time, and a block that is missing or lists nothing refuses
every action.

A listed name counts only in a workflow file outside the workflows directory,
which is `workflows` under the CairnOS home. Whoever sends a definition through
the API, or saves one there, also picks its action names, so a listed name
proves nothing about who wrote the command. An exec action from an inline
definition, a saved one, or any other file in that directory is refused unless
a trusted source admits it, which those files never satisfy. The check goes by
the directory itself, not the spelling of its path, so a path in different
letter case or through a symlink or mount still counts as inside. Keep exec
workflows in a directory you own and register them by path with
`cairnos schedule add` or `cairnos webhook add`. Both run the gate over every
action that reaches exec, as its runner or anywhere in its fallback chain, and
refuse the workflow when the gate says no, so you find out when you add it
rather than each time it fires. When the gate can't finish its check, for
example because a trusted source's `git` read fails for the user running the
command, they print a warning and add the workflow, and serve decides when it
runs. The API, chat, A2A, replay, approval resume, and `kind = "workflow"`
child calls resolve names only in the workflows directory, so none of them can
start an exec workflow. `cairnos mcp serve` protects the directory it lists,
`[mcp].workflows_dir` when that is set, as well as its home's workflows
directory.

The gate protects the workflows directories of the process that runs the
workflow, worked out from that process's own home. `cairnos run --dir X` on a
file in another home's workflows directory is judged against `X`, so run a
workflow from that other home with its own `--dir`.

A save through the API refuses to write over a symlink in the workflows
directory. Every save writes a new file and renames it into place, so a link
there, symbolic or hard, is replaced rather than written through, and the file
it reached keeps its bytes. The saved file keeps the old file's mode and is
owned by the user serve runs as. `cairnos suggestions apply` and
`cairnos suggestions revert` write workflow files the same way, so they also
replace a link with a regular file. The file they write keeps the old file's
mode and is owned by the user who ran the command.

Add a name with `cairnos config allow-action add`, and see the list with
`cairnos config allow-action list`:

```sh
cairnos config allow-action add summarize   # --dir D for a home other than ~/.cairnos
cairnos config allow-action list
```

The command edits only the array's text, so comments and layout in
`config.toml` stay as they were, and it checks the edit by decoding the file
before and after. A name already listed is reported and nothing changes. It
refuses, leaving the file alone, when the file does not parse, the name is not
a valid action name, the array is written in a shape it does not edit (such as a
closing bracket on the same line as a value), or there is no `[runner.exec]`
block. That last case is left to you because a new block also needs a
`timeout`. serve reads `config.toml` only at startup, so restart it after an
add.

Warning: a command listed here runs on the host as the serve user, with that
user's full environment and no isolation.

A source marked `trusted = true` opens the gate a second way. An action passes,
whether or not its name is in `allow_actions`, when every file it was read from
sits under that source's `dest` and holds exactly the bytes origin had at that
path at the tip of `ref` as of the last fetch, or at the tagged commit when
`ref` is a tag. Those files are the workflow file and the action's `stdin_file`,
if it has one. The comparison uses the bytes serve read when it loaded the
workflow, not a second read of the disk:

```toml
[source.automation]
repo     = "git@github.com:example/my-engine.git"
dest     = "/home/agent/source_repos/github.com/example/my-engine"
trusted  = true
```

The point of `allow_actions` is that a definition a workflow or an API caller
writes can't turn exec on by itself: the list lives in `config.toml`, which no
API call writes, serve reads it only at startup, and it counts only for files
outside the workflows directory. The CLI runners such as `claude` and `codex`
run as the serve user, so whether a prompt can get them to edit `config.toml`
depends on those tools' own settings. A trusted source keeps the same property. Its
files change only through a push to `ref`, which the owner reviews. A file
written into the checkout by anything on the host differs from origin's tip, so
it never passes: a planted workflow, an in-place edit, and a commit made in the
checkout and never pushed are all refused. Every fetch, the one at startup and
the one in each sync, resets origin's remote-tracking ref to what origin holds.
Paths are resolved through symlinks first, so a link in the checkout pointing
elsewhere is judged by where it lands. With `trusted = true`, the
`allow_actions` names that exist only for that source's workflows are
redundant and can go.

What the check does not cover:

- A script the command runs by path, such as `command = "./deploy.sh"`, is read
  from disk when it launches, so an edit made on the host runs.
- Only exec actions are gated. A dirty working-tree edit to any other action in
  a workflow runs from disk until a sync resets the tree, which with
  `dirty_reset = false` never happens.
- Anything that can write the checkout's `.git` directory can move origin's
  remote-tracking ref, and that holds until the next fetch puts it back.
- A repository using SHA-256 object names never matches, so its exec actions
  are denied.

The check runs a few `git` calls each time an exec action is validated, which
is at load and again at launch. Nothing is cached, so a fetch that drops a file
takes effect on the next check. A failed `git` call denies the action as a
retryable error. With no `[runner.exec]` block at all, a trusted action gets a
5-minute timeout, the engine's stock action timeout.

`sandbox_exec` keeps its own gate, which checks only the action's name. When
an agent action offers `sandbox_exec` as a tool, the name checked is the agent
action's own, so that name has to be on the `sandbox_exec` list. A key with
`write:workflow` can send or save a definition that uses a listed name, as a
plain action or as an agent action with the tool, so that key can run any
command inside the container, with the image, mounts, and network the runner
block sets. With auth off, any client that reaches the
API can do the same. Mount only what you are willing to let that key read and
write.

### Rate-limit windows

The `usage` runner reports how much of each rate-limit window a model CLI login
has spent: the 5-hour and weekly windows for Claude Code, whatever windows
the Codex plan carries, and the 5-hour and weekly limits of each Antigravity
(`agy`) model group. Point it at the launchers you already use, here or on
another box, and schedule it like anything else.

```toml
[runner.usage]
timeout    = 60
claude_gap = 65
claude     = ["claude-agent"]
codex      = ["codex-agent"]
agy        = ["agy"]
```

The `claude` and `codex` lists default to the bare tool name, so a host that
never wrote the block still reports whatever is on its `PATH`. The `agy` list
has no default: a host reports agy only when it lists a launcher there. Each agy
launcher runs as `<launcher> usage --json`, which needs agy 1.5.22 or later. An
entry is
either a bare name, an absolute path, or a `~/` path. Anything a shell would act
on, a space included, is refused at config load, because a remote entry is
placed into a command the far side runs. `timeout` is seconds per launcher and
defaults to 60.

`claude_gap` is the wait between two Claude logins on the same machine, in
seconds, and defaults to 65. Claude Code caches its usage answer in the shared
config directory for about a minute and does not key that cache by login, so
launchers that swap only the token and share `~/.claude` hand back the previous
login's figures when probed inside that window. The gap outlasts the cache.
Probing three Claude logins therefore takes two gaps of wall clock, a little
over two minutes; probing one takes none, and Codex never waits. If your
launchers give each login a config directory of its own, set it to `0`.

```toml
[action.windows]
runner = "usage"
params = { host = "build_box", launchers = ["claude-agent"] }
```

`host` names a `[host.<name>]` block and needs its `ssh` alias; leave it out to
probe this machine. `launchers` narrows the run to some of the configured ones,
and a name the block never listed fails at workflow load. When the remote box's
non-login `PATH` has no CLI on it, set `wrapper` on the host block and the
launcher runs through that command.

Output is a report per login, with the plan, every window's used percentage, and
its reset time. A launcher that fails records its reason and the rest still
report. Even when every login fails, the action succeeds with its report, so the
post and the alert below still go out; it fails only when the run is canceled or
no launcher is configured. That also means the engine never retries a run where
every login failed, even on an action marked `idempotent = true`. Five more fields
save a downstream action from walking the list. `summary` is the table below as
Markdown, wrapped in a code fence so a chat client keeps the columns lined up.
`has_errors` is `true` when any login failed, which is what a condition reads:

```toml
[action.post]
runner     = "message"
depends_on = ["windows"]
params     = { identity = "ops", to = "#usage", text = "${{ windows.output.summary }}" }
```

`failures` names the logins that failed, one line each in the form
`<protocol> login <launcher>: <error>`, where the protocol is `claude`,
`codex`, or `agy`. It is empty when every login answered. An error that spans
lines is joined onto one with its terminal color codes removed, so each line
names its own login. That makes it the text for an alert in a channel of its
own:

```toml
[action.alert]
runner     = "message"
depends_on = ["windows"]
condition  = "${{ windows.output.has_errors }} == true"
params     = { identity = "ops", to = "#alerts", text = "a login failed on build_box:\n${{ windows.output.failures }}" }
```

In `summary`, a failed login gets one row. When its error is a failed sign-in,
such as Codex's `401 Unauthorized` or agy's `Please sign in`, the row reads
`authentication error`. Any other failure reads `error:` and the reason on one
line. A Claude login reads as a failed sign-in only when its error carries Claude
Code's own wording, such as `Please run /login`. `failures` keeps every reason in
full either way.

`reset_due` names the logins worth spending a banked reset on: a login with no
error whose `7d` window has less than `reset_due_percent` of the week left,
whose reset is more than `reset_due_lead` away, and that holds at least one
unexpired banked reset. Each gets one line in the same shape as `failures`:

```text
codex login codex-agent: 12.0% of the week left, 3.5 days to the reset, 1 banked reset, the first expires in 9.2 days
```

`has_reset_due` is `true` when `reset_due` has any line. Banked resets come from
the Codex reply or from a report file's `reset_credit_expiries`, so a Claude
login probed directly never shows up there. `reset_due_percent` is a number from
0 to 100 and defaults to 20. `reset_due_lead` is a duration such as `36h` and
defaults to `48h`. Both work in either mode:

```toml
[runner.usage]
codex             = ["codex-agent"]
reset_due_percent = 30
reset_due_lead    = "72h"
```

```toml
[action.reset_alert]
runner     = "message"
depends_on = ["windows"]
condition  = "${{ windows.output.has_reset_due }} == true"
params     = { identity = "ops", to = "#alerts", text = "spend a banked reset on build_box:\n${{ windows.output.reset_due }}" }
```

`cairnos usage` runs the same probe by hand and prints that table, with reset
times in UTC. `--host` and `--launchers a,b` mean what the params do, `--json`
prints the whole report instead, and `--dir` picks the CairnOS home:

```text
$ cairnos usage --host build_box
LOGIN         PLAN     WINDOW                    USED  RESETS
claude-agent  max      5h                        2%    2026-09-22 18:50 UTC
                       7d                        23%   2026-09-24 12:00 UTC
codex-agent   prolite  7d                        24%   2026-09-26 10:01 UTC
agy                    7d Gemini Models          8%    2026-09-27 20:16 UTC
                       5h Gemini Models          1.2%  2026-09-22 22:34 UTC
                       7d Claude and GPT models  0%
                       5h Claude and GPT models  0%
codex-alt              authentication error
```

An agy row names the window and the model group, in the order agy lists them.
Its used share is one minus the remaining fraction agy reports, to one decimal,
and a limit agy gives no reset time has an empty `RESETS` cell. A login that
failed prints its one-line error across the window columns. When the Claude
gap applies, the command says how long it will wait before it starts. It exits
non-zero only when no login reported at all.

This runner speaks each CLI's own stdio protocol, the one those tools expose to
their SDKs, through your launcher. It never opens a credential file, never sets
`CLAUDE_CONFIG_DIR` or `CODEX_HOME`, and never calls the vendors' HTTP endpoints
itself. Whichever login your launcher picks is the login it reports on.

#### Reading a report file instead

A host that already tracks its logins with a script of its own can have that
script write a report file, and the runner reads the file instead of probing
each login. Set `script`, `output`, and `interval` in place of the launcher
lists:

```toml
[runner.usage]
script   = ["/usr/local/bin/usage-report", "--out", "{output}"]
output   = "~/.cache/cairnos/usage.json"
interval = 900
```

`serve` runs `script` when it starts and again every `interval` seconds, and the
script writes `output`. An element that is exactly `{output}` stands for the
`output` path, so the path is written once. `timeout` bounds each run and
defaults to 300 seconds here, since the script reads every account in turn
before it writes anything. A request reads the file and never runs the script,
so `cairnos usage` and the chat tool answer at once, even while serve is down.

Set `host` to a `[host.<name>]` block to run the script there over ssh, through
that host's `wrapper` the way a launcher runs. The file stays on that host, and a
request reads it over the same hop. A request's own `host` param then has to name
that block or be left out.

Each account carries the time it was read, so a script that keeps the entries a
run didn't read can hold fresh codex numbers beside old claude ones in one
file. An account read longer ago than two intervals plus `timeout` still
comes back, with a `notice` line above the table naming it and how old its
reading is, because the refresh is failing or serve isn't running. `notice` is
empty otherwise, so a condition can test `${{ windows.output.notice }} != ''`. A
missing file fails the request with a message naming the path. The file has to
carry `"schema": "cairnos.usage.v1"`, and any other schema is refused
rather than guessed at. When some account has a score or an unexpired banked
reset, the table gains `SCORE` for the script's score and `CREDITS` for how many
of those resets are left.

The file is CairnOS's own `cairnos.usage.v1` format, and any script can write
it. Every time in it (`written_at`, `read_at`, `resets_at`, and each
`reset_credit_expiries` entry) is epoch seconds, fractions allowed. Each account
names the `tool` behind it, the `wrapper` a caller launches (what `launchers`
matches and the `LOGIN` column shows), and its `windows`. `tool` and `wrapper`
are required and must be non-empty, because no caller could select an account
without them, so a file holding such an account is refused. `plan`, `error`,
`score`, `read_at`, and `reset_credit_expiries` are optional, and an account
without `read_at` counts as read when the file was written:

```json
{
  "schema": "cairnos.usage.v1",
  "written_at": 1790000000,
  "accounts": [
    {
      "tool": "codex",
      "wrapper": "codex-agent",
      "plan": "prolite",
      "read_at": 1790000000,
      "windows": [{"name": "7d", "used_percent": 24, "resets_at": 1790416865}],
      "reset_credit_expiries": [1790500000],
      "score": 14.3
    },
    {"tool": "claude", "wrapper": "claude-agent", "error": "HTTP 401: token expired", "windows": []}
  ]
}
```

Every time in the sample is a placeholder that has already passed. Copied
as-is, the file comes back with a `notice` naming stale accounts and `CREDITS`
at 0, so put in current epoch seconds before testing with it.

The two modes don't mix. `script`, `output`, `interval`, and `host` can't sit
beside `claude`, `codex`, or `claude_gap`, and config load names the keys that
collide. `launchers` narrows the report to wrappers named in the file.

### Schedule syntax

A workflow's `schedule` key takes `@hourly`, `@daily`, `@weekly`, `@monthly`, a
5-field cron expression, or a 6-field one whose leading field is seconds:

```toml
[workflow]
name     = "heartbeat"
schedule = "*/30 * * * * *"   # sec min hour dom month dow: fires at :00 and :30
```

Five fields mean what they have always meant, so `*/5 * * * *` still fires at
second zero of every fifth minute and nothing you already scheduled changes. The
seconds field only opens the sub-minute range; a schedule that would fire more
often than every 10 seconds is refused by `cairnos schedule add` with the rate it
computed, because a run costs far more than a fire does.

Two behaviors matter once fires get close together:

- **Overlap.** While a schedule's previous run is still queued or running, the
  next fire is skipped rather than stacked behind it. A 30-second schedule on a
  job that sometimes takes a minute runs at half cadence instead of building a
  backlog it can never drain.
- **Downtime.** A schedule that fell behind while the process was down fires
  once, not once per missed occurrence. An hour of downtime on a 30-second
  schedule enqueues a single run and the next fire is computed from now.

`cairnos schedule list` prints `LAST FIRED` and `NEXT FIRE` to the second.

### Required hosts

A scheduled workflow that talks to a host behind a VPN can say so, and serve
will probe that host once a minute instead of letting every fire discover the
outage on its own:

```toml
[workflow.requires]
urls = ["https://git.example.com/team/app"]
vpn  = "tun0"
```

`urls` is required and each entry is probed with one TCP connect to its host,
on the port the URL names or else 443 for https and 80 for http. `vpn` is
optional and names a network interface; when it is down, the message says the
VPN is offline rather than repeating the dial error it causes. While
anything is unreachable the schedule skips its fires, a run already in flight
is held rather than retried and dead-lettered, and one line goes out under the
`connectivity` notify event. It repeats hourly while the outage lasts and a
final line reports the recovery and how long the host was gone. Add
`"connectivity"` to `[notify.mattermost]` or `[notify.discord]` `events` to
receive them.

### Sources

A host can get its workflows and scripts from a git repository instead of a
deploy step. Name the repository and where it goes, and serve clones it at
startup when the path is missing:

```toml
[source.team]
repo = "https://github.com/example/team-workflows.git"
dest = "/srv/team-workflows"
ref  = "main"

# Let workflows reach the checkout by name instead of by path.
[env]
allowlist = ["TEAM_WORKFLOWS"]
```

Give the serve process the same path in its environment file, the one
`EnvironmentFile=` points at:

```sh
TEAM_WORKFLOWS=/srv/team-workflows
```

Workflows then name the variable rather than the path:

```toml
[action.reconcile]
runner = "exec"
params = { command = "${{ env.TEAM_WORKFLOWS }}/scripts/reconciler.py" }
```

The workflow file lives in the repository and every host that clones it reads the
same text, so only `dest` and the environment file should name the path, and a box
where `$HOME` moves needs no edit to the workflow. `allowlist` is the gate: a
variable missing from it fails the run instead of being read.

`${{ system.hostname }}` needs no allowlist entry. It resolves when the action
launches to the name of the machine running it, so one workflow deployed to
several hosts can tell their posts or files apart. Any other `system.` name fails
at workflow load.

`dest` is an absolute path outside the CairnOS directory, since CairnOS prunes
and backs up its own home on its own schedule. CairnOS passes no git credentials
of its own, so a private repository works only when the serve user's git setup
already reaches it.

Two settings keep a credential question from stalling a boot or a scheduled run.
`GIT_TERMINAL_PROMPT=0` turns off git's own username and password prompt. For an
`ssh://` or `git@host:` remote the question comes from ssh instead, so CairnOS
also sets `GIT_SSH_COMMAND` to `ssh -o BatchMode=yes` unless you have set that
variable yourself. A host key that is not in `known_hosts`, or a key with a
passphrase, then fails the clone with a message rather than waiting for an answer
nobody is there to give. Put the deploy key and the host key on the box before
pointing a source at an ssh remote.

`ref` is resolved against the remote rather than declared. A remote branch is
followed to its tip. An exact tag pins the tree until you move the pin. A `ref`
containing `*`, `?` or `[` is a tag pattern whose newest match by version sort
wins, so `v*` follows releases. Write it as `v[0-9]*.[0-9]*.[0-9]*` when the
pattern should skip pre-release tags like `v2.0.0-rc1`. A name that is both a
branch and a tag fails instead of picking one.

At startup serve fetches each source once, after checking the tree on disk, so
discovery and the trusted-source check start from origin's current tip. A host
that cannot reach the remote still starts: the failed fetch is logged at warn
level and the refs from the last fetch stand.

The sync is an ordinary runner action, so you decide when it runs:

```toml
[action.sync]
runner = "source"
params = { source = "team" }
```

Its output is empty when nothing moved and `<old>..<new>` when HEAD did, which is
what the announcement below keys on. A scheduled workflow is the usual way to
poll:

```toml
[workflow]
name     = "source_sync"
schedule = "*/5 * * * *"
timeout  = "9m"

[workflow.requires]
urls = ["https://github.com"]

[action.sync]
runner = "source"
params = { source = "team" }

[action.announce]
runner     = "message"
depends_on = ["sync"]
condition  = "${{ sync.output }} != ''"
params     = { identity = "ops", to = "#ops", text = "team-workflows moved ${{ sync.output }} on my-host" }
```

That file can live inside the tree it syncs. Point `cairnos schedule add` at its
path there once the first boot has cloned it, or let the source find it, as the
next section describes.

#### Finding workflows in a source

`workflows` lists the workflow files a source carries, as patterns relative to
`dest`. Serve keeps one schedule per matching file that has a `schedule` key:

```toml
[source.automation]
repo      = "git@github.com:example/my-engine.git"
dest      = "/home/agent/source_repos/github.com/example/my-engine"
workflows = ["engines/*/cairnos/*.toml"]
trusted   = true
```

Patterns use Go's `path.Match` syntax, where `*` stops at a `/`, so the pattern
above matches `engines/garmin/cairnos/sync.toml` and not a file one directory
deeper. Each pattern must be relative and not empty, and must not contain a
`..` or `.` element, an empty element, or a trailing slash, since git never
writes a path with one and such a pattern would match nothing. Leaving `workflows` out, or setting it to `[]`, turns finding
off, which is how every source behaved before the key existed.

Serve reconciles the schedule store against the source once at startup, after
the checkout exists and the startup fetch, and again after every sync that
succeeds, whether or not HEAD moved. A pass that failed heals on the next sync.
Each pass:

- lists the files at origin's tip of `ref` as last fetched, or at the tagged
  commit for a tag, so a file that exists only in the checkout, or was
  committed there and never pushed, is never scheduled, whoever wrote it;
- loads each listed file from the checkout, which holds origin's bytes after
  any sync that is not skipped;
- schedules a matching file that has a `schedule` key, under its absolute path;
- replaces the entry when the file's `schedule` or workflow name changed;
- removes the entry when the file is gone from origin's tip or drops its
  `schedule` key.

A pass only touches entries whose path matches `workflows` now. Narrowing the
patterns leaves the entries for files they no longer match in place, where
they behave like hand-added schedules; remove them with
`cairnos schedule remove`.

A file that fails to load, or that `cairnos schedule add` would refuse (a
required input with no default, a cron faster than the 10-second floor), is
logged at warn level with the reason and skipped. Its existing entry, if any,
stays, so one bad push cannot unschedule a working workflow, and the other
files still register. A schedule you added by hand for the same path is adopted
rather than doubled, including one added through a symlinked spelling of
`dest`. Schedules for paths the patterns do not match are left
alone, so a hand-added schedule elsewhere in the checkout keeps working as
before. Every add, replace and remove is logged at info level with the source,
workflow, path, and cron.

Only scheduled workflows are found. A webhook-triggered workflow in a source
still needs `cairnos webhook add`.

A sync that can fast-forward does. When it cannot, because the tree carries
uncommitted changes to tracked files, sits on another branch, has a detached
HEAD, or holds commits the remote cannot fast-forward past, `dirty_reset`
decides what happens next:

```toml
[source.team]
repo = "https://github.com/example/team-workflows.git"
dest = "/srv/team-workflows"
ref  = "main"
# Default. false makes a blocked sync report the problem instead of fixing it.
dirty_reset = true
```

Left at its default, the sync fetches and then forces the tree back onto `ref`:
a forced checkout that recreates the local branch at the remote tip, or a forced
detached checkout for a tag. Tracked edits and local commits go with it. Set it
to `false` and the sync leaves the tree exactly as it found it, succeeds with
empty output, and reports the reason instead. Either way the run does not fail,
so a box no longer files a `run_failed` line every five minutes until someone
logs in.

Untracked files survive both paths, with one exception. Nothing in CairnOS runs
`clean`, `stash`, or `reset`, so no untracked file is swept. A forced checkout
does replace an untracked file when the incoming ref tracks a file at the same
path, since that is what `-f` means: the ref's copy wins. A scratch file at a
path the repository does not track is still there afterwards.

A skipped sync is quiet in the run history, so it gets its own notification. One
line goes out under the `source_dirty` event naming the host, the source, the
path, and what is in the way, at most once every 12 hours per source. A sync of
that source that is not skipped clears the timer, so a tree you fix and dirty
again is reported again rather than staying silent. Add `"source_dirty"` to
`[notify.mattermost]` or `[notify.discord]` `events` to receive them. Every reset
and every skip is also logged at warn level each time it happens.

A serve that cannot finish starting is the other quiet failure. The supervisor
restarts it every few seconds, so the only record is the journal on a box nobody
is logged into. When startup dies before the chat bridges connect, serve posts
one line under the `serve_failed` event naming the host, the stage that failed,
and the error, through a client it builds for that one post. The same failure
stays quiet for 12 hours, a different failure is reported at once, and a start
that reaches the bridges clears the window. That window lives in
`serve-failed.json` under the data directory, since the process exits between
attempts.

At startup serve checks that an existing tree is the repository the block names
and puts it on the configured ref when it is somewhere else, which is how moving
a pin works: edit `ref`, restart, and the next boot checks the new tag out. Boot
never fetches and never forces anything: a tree carrying local changes is logged
and left where it is, and the first sync repairs or reports it. If the new ref is
not on disk yet, serve logs a line saying so and starts anyway, and the first
sync fetches it.

Two syncs for one source never overlap inside one serve process. That lock is
per process, though, so running `cairnos schedule run source_sync` by hand while
serve's own schedule fires puts two processes in one tree. Git's index lock turns
that into a failed run rather than a damaged checkout, but the run still fails.

Warning: whoever can push to `ref` runs code on this host as the serve user
within one polling interval. Pin `ref` to a tag on hosts where a change should be
reviewed before it runs.

### Hosts and harnesses

A job that drives a model CLI on another machine has to know where that binary
lives. A non-login ssh shell usually starts without `~/.local/bin` on its `PATH`,
and the same tool can sit under a different name on each box. Describe the
machines once and every job gets the answer:

```toml
[host.build_box]
type    = "worker"
ssh     = "build-box"
wrapper = "~/.local/bin/agent-env"

[host.build_box.harness.claude]
name = "claude-agent"

[host.build_box.harness.codex]
name = "codex-agent"

[host.build_box.harness.copilot]

[host.build_box.harness.cursor-agent]
provider = "cursor"
```

`type` is `worker` for a machine that runs the CLIs or `agent` for one that
drives them, and `ssh` is the alias a job reaches it by, held to the same
grammar as the block name since that is what it is. `wrapper` is optional: a
command on that host the launcher is run through, as
`<wrapper> <launcher> <args...>`. It sets up the environment (PATH, nvm, and so
on) and must exec its arguments. Use it when the box's non-login `PATH` lacks
the CLI. It is absolute or `~/`-prefixed, and it may not carry a character a
shell would act on, because it goes into a command that host's login shell
runs. Each tool block takes
`path`, `name`, and `provider`, and all three are optional. `path` defaults to
`~/.local/bin` and must not end in a slash, `name` defaults to the block's own
key, so `copilot` above needs no keys at all. `provider` is a label for whose
model sits behind the tool.

Serve, `cairnos run`, `cairnos schedule run`, `cairnos suggestions`, and the MCP
server all render the same table into the environment of every child they launch.
The block above becomes exactly this:

```sh
CAIRNOS_HOSTS=build_box
CAIRNOS_HOST_BUILD_BOX_TYPE=worker
CAIRNOS_HOST_BUILD_BOX_SSH=build-box
CAIRNOS_HOST_BUILD_BOX_WRAPPER=~/.local/bin/agent-env
CAIRNOS_HOST_BUILD_BOX_HARNESSES=claude codex copilot cursor-agent
CAIRNOS_HOST_BUILD_BOX_HARNESS_CLAUDE=~/.local/bin/claude-agent
CAIRNOS_HOST_BUILD_BOX_HARNESS_CODEX=~/.local/bin/codex-agent
CAIRNOS_HOST_BUILD_BOX_HARNESS_COPILOT=~/.local/bin/copilot
CAIRNOS_HOST_BUILD_BOX_HARNESS_CURSOR_AGENT=~/.local/bin/cursor-agent
CAIRNOS_HOST_BUILD_BOX_HARNESS_CURSOR_AGENT_PROVIDER=cursor
```

The name after `CAIRNOS_HOST_` is the block name upper-cased with every dot and
dash turned into an underscore, and the same rule applies to the tool key. That
mapping loses information, so two names that would land on one variable, such as
`build_box` and `build-box`, fail config load instead of one quietly
winning.

A variable is absent rather than empty when the thing it describes is not
configured. `_SSH`, `_WRAPPER`, and `_PROVIDER` appear only when the block sets them, and a
host with no tool blocks gets no `_HARNESSES` line at all, so a job can tell
"nothing configured" from "configured as nothing".

A leading `~` is passed through exactly as written. CairnOS never expands it,
because the machine that runs the binary is the only one that knows its own home
directory. A job sending the path to another box should rewrite `~/` to `"$HOME"/`
in the remote command so that box expands it.

Two things do not receive the table. `[runner.exec] env` refuses any key starting
with `CAIRNOS_HOST_`, so the blocks are the one place these values come from.
And `sandbox_exec` passes no environment into its container at all, which is its
isolation contract; a sandboxed action that needs a path should take it as a
param.

Which model and how hard it thinks are not host settings. They belong to the job
that runs, next to the rest of its own config, because the same binary serves
several jobs with different budgets.

## Chat in Mattermost

Run your agents as bot users in a self-hosted Mattermost. Each identity is one
bot account: it answers DMs, answers `@mentions` in channels, holds a
conversation per thread, and can gate a workflow run behind a named approver.

Create the bot account in Mattermost yourself, then declare it. CairnOS never
creates or edits a bot account.

```toml
[bridge.mattermost]
url          = "https://mm.example.com"
team         = "main"    # needed when you name channels by #name
ack_reaction = "eyes"    # emoji put on a post the bot picked up; "" turns it off

[bridge.mattermost.identity.ops]
username      = "ops-agent"      # must match the account the token belongs to
display_name  = "Ops Agent"
workspace     = "default"
personality   = "ops"
approvers     = ["alice"]
allow_bots_in = ["#agents"]
```

The token is read only from the environment. One Mattermost server is the
ordinary case and every identity on it can post as the same bot, so there is one
variable:

```sh
export CAIRNOS_BRIDGE_MATTERMOST_TOKEN=...
```

Two identities that must talk as different bots need different tokens. Name the
variable on the identity:

```toml
[bridge.mattermost.identity.review]
username  = "review-agent"
workspace = "default"
token_env = "CAIRNOS_BRIDGE_MATTERMOST_REVIEW_TOKEN"
```

`CAIRNOS_BRIDGE_MATTERMOST_<ID>_TOKEN` also works without a config line: an
identity reads it when it is set, ahead of the shared one, which keeps a host
that already exports it working untouched. An identity that sets `token_env`
reads only that name, so a typo there stops the identity rather than quietly
posting as another bot.

No token means no connection for that identity, and serve logs one line naming
every variable it looked for. No identity at all means the whole bridge stays
off.

A DM needs no mention. In a channel the bot answers only when you `@mention` it
in ordinary text, and it replies in that post's thread, so each thread is its
own conversation with its own history.

When the bot takes a post on, it reacts to that post with `ack_reaction` so you
know it was seen and is being worked on. The default is `eyes`. Use the emoji's
short name without colons, such as `white_check_mark`, or set it to `""` to
skip the reaction. Posts the bot ignores or declines get no reaction, and a
reaction that fails never holds up the reply.

`approvers` lists the usernames that may answer `approve` or `deny` when the
agent proposes a workflow run. Leave it empty and every proposal expires
unanswered, which is the safe default: being able to chat with an agent is not
the same as being able to start its runs.

`allow_bots_in` lists the channels where a post from another bot or a webhook
still earns a reply. Everywhere else those posts are dropped, which is what
keeps two agents from talking to each other forever. A sender that wants a reply
outside those channels can set the post prop `activate_ai = "true"`. Inside an
allowed channel a sliding window still applies, so a runaway conversation goes
quiet for a cooldown instead of running up your bill.

Mention the bot with `usage`, or ask how much of the weekly limit is left, and
it answers in the thread with the same table `cairnos usage` prints. There is
no approval step, because the probe changes nothing and spends no quota. Each
Claude login after the first waits out the CLI's usage cache (`claude_gap`,
65 seconds by default), so three Claude logins take a little over two minutes
before the reply lands.

### Sending messages

Every identity is also a send target, from three places.

From the command line, against a running serve:

```sh
cairnos msg list
cairnos msg send --as ops --to '#alerts' "deploy finished"
cairnos msg send --as ops --to '@alice' --thread <post-id> -   # text from stdin
```

From a workflow, with the `message` runner. It needs no runner block:

```toml
[action.announce]
runner = "message"
params = { identity = "ops", to = "#alerts", text = "deploy finished on ${{ system.hostname }}" }
```

There is no reference for the run id, so the text names the host instead. The
action outputs the created post id, so a later action that lists it in
`depends_on` can answer in the same thread:

```toml
[action.followup]
runner     = "message"
depends_on = ["announce"]
params     = { identity = "ops", to = "#alerts", thread = "${{ announce.output }}", text = "smoke tests passed" }
```

A scheduled workflow that should keep posting into one thread sets `thread_key`
instead. The first post under a key opens a new thread and CairnOS stores its
root post id. Every later post with the same identity, target, and key replies
there, across runs and restarts:

```toml
[action.report]
runner = "message"
params = { identity = "ops", to = "#usage", thread_key = "usage:${{ system.hostname }}", text = "${{ windows.output.summary }}" }
```

If someone deletes the root post, the next send opens a fresh thread and
remembers that one. `thread` and `thread_key` together fail at workflow load.

And from the notification fan-out, which posts held jobs and failed runs into a
channel:

```toml
[notify.mattermost]
identity = "ops"
channel  = "#alerts"
events   = ["held", "run_failed", "source_dirty", "serve_failed"]
```

`events` accepts `held`, `run_failed`, `dead_lettered`, `budget_denied`,
`connectivity`, `source_dirty`, and `serve_failed`; any other name fails the
config load. The Discord webhook and this block both deliver when both are set.
Targets are written as `#channel`, `@user`, `channel:<id>`, or `user:<id>`.

## Development

```sh
make test-unit          # race tests, no container
make test-integration   # live-Postgres suite in a throwaway container
make lint               # golangci-lint + gosec
```

SQLite is the default store. Postgres backs multi-node setups; both are
configured in the file `cairnos init` writes.

## License

CairnOS is released under the MIT License. See [LICENSE](./LICENSE) for the
full text.
