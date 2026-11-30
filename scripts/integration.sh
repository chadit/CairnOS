#!/usr/bin/env bash
# Run the CairnOS integration tests against a throwaway Postgres container.
#
# This script owns the container, so the test binary holds no container state.
# It starts one Postgres, waits until the server takes TCP connections, and
# hands its address to the tests in INTEGRATION_PG_DSN. The container is
# removed on exit whether the tests pass or not. Docker runs it when its daemon
# answers, and podman otherwise. PG_CONTAINER names the container, so two runs
# on one host can each keep their own.
#
# Usage:
#   scripts/integration.sh <go test package patterns...>
set -euo pipefail

trap 'echo "E: integration.sh failed on line $LINENO" >&2' ERR

# PG_IMAGE pins the image by digest, so the tests run one fixed build rather
# than whatever the tag names today. This first pin was taken by hand: it is
# the build 18-alpine carried on 2026-11-23, pushed 2026-11-21, which
# scripts/update-deps.sh did not date. That script moves the pin only to a
# digest pushed before its cutoff.
readonly PG_IMAGE="postgres:19-alpine@sha256:cac45fb483caee3668946088a1c0532db89d5285c28dbfeac889b4068296e06f"

# PG_IDENTITY is the disposable database name and user. The server trusts every
# connection, so the DSN carries no password: the port is published on loopback
# only and the data does not outlive the run.
readonly PG_IDENTITY=cairnos

# PG_MAX_CONNECTIONS sets the server connection ceiling. Each parallel subtest
# opens its own pool against this one container; with PG_POOL_MAX_CONNS
# capping each pool, the realistic peak stays well under this.
readonly PG_MAX_CONNECTIONS=100

# PG_POOL_MAX_CONNS caps every per-test pgxpool. pgxpool reads pool_max_conns
# from the DSN, so baking it into the shared DSN bounds the parallel fan-out
# from one place instead of raising the server ceiling to hide it.
readonly PG_POOL_MAX_CONNS=4

# PG_READY_TRIES is how many one-second polls the server gets to finish initdb
# and restart, the two minutes the suite has always allowed.
readonly PG_READY_TRIES=120

PG_CONTAINER="${PG_CONTAINER:-cairnos-integration-$$}"
readonly PG_CONTAINER

# info logs a progress line on stderr. Returns 0.
info() { echo "I: $*" >&2; }

# warn logs a problem the run survives on stderr. Returns 0.
warn() { echo "W: $*" >&2; }

# die logs why the run cannot go on and stops it. Exits 1, never returns.
die() {
	echo "E: $*" >&2
	exit 1
}

# container_runtime prints the CLI that runs the container: docker when its
# daemon answers, podman otherwise. Dies when neither is installed.
container_runtime() {
	if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
		echo docker
		return
	fi

	if command -v podman >/dev/null 2>&1; then
		echo podman
		return
	fi

	die "neither a running docker nor podman is available; the integration suite needs one"
}

# create_postgres creates the container, with fsync off and the connection
# ceiling raised for a test workload, publishing 5432 on a random loopback
# port. Returns non-zero when the runtime refuses, as it does for a name
# another container already holds.
create_postgres() {
	"$RUNTIME" create --name "$PG_CONTAINER" --memory=2g \
		--publish 127.0.0.1::5432 \
		--env POSTGRES_DB="$PG_IDENTITY" --env POSTGRES_USER="$PG_IDENTITY" --env POSTGRES_HOST_AUTH_METHOD=trust \
		"$PG_IMAGE" postgres -c max_connections="$PG_MAX_CONNECTIONS" -c fsync=off >/dev/null
}

# wait_for_postgres polls until the server answers on TCP inside the container.
# The entrypoint's initdb runs a first server on the Unix socket only, so a TCP
# answer means the real server is up. Dies with the container log when the
# tries run out.
wait_for_postgres() {
	local try
	for ((try = 1; try <= PG_READY_TRIES; try++)); do
		if "$RUNTIME" exec "$PG_CONTAINER" pg_isready --host=127.0.0.1 --username="$PG_IDENTITY" --dbname="$PG_IDENTITY" >/dev/null 2>&1; then
			return
		fi

		sleep 1
	done

	"$RUNTIME" logs "$PG_CONTAINER" >&2 || warn "could not read the log of container $PG_CONTAINER"
	die "postgres in container $PG_CONTAINER did not take TCP connections after ${PG_READY_TRIES} tries"
}

# published_port prints the host port the runtime mapped 5432 to. Both CLIs
# print host:port, one line per binding. Dies on anything else.
published_port() {
	local mapping port
	mapping="$("$RUNTIME" port "$PG_CONTAINER" 5432/tcp)"
	mapping="${mapping%%$'\n'*}"
	port="${mapping##*:}"

	[[ "$port" =~ ^[0-9]+$ ]] || die "could not read the published port from ${RUNTIME} port: ${mapping}"

	echo "$port"
}

# remove_postgres removes the container this script created, on every exit
# path after the create. Returns 0.
remove_postgres() {
	"$RUNTIME" rm --force "$PG_CONTAINER" >/dev/null 2>&1 || warn "could not remove container $PG_CONTAINER"
}

RUNTIME="$(container_runtime)"
readonly RUNTIME

info "starting ${PG_IMAGE} as ${PG_CONTAINER} with ${RUNTIME}"
create_postgres || die "${RUNTIME} could not create container ${PG_CONTAINER}"

# The cleanup is armed after the create and before the start. A refused create
# can mean the name already belongs to another container, which this script
# must never remove. A created container that will not start, as on a port
# already bound, is this run's own and must not outlive it.
trap remove_postgres EXIT

"$RUNTIME" start "$PG_CONTAINER" >/dev/null || die "${RUNTIME} could not start container ${PG_CONTAINER}"

wait_for_postgres

port="$(published_port)"
info "postgres is ready on 127.0.0.1:${port}"

dsn="host=127.0.0.1 port=${port} user=${PG_IDENTITY} dbname=${PG_IDENTITY} sslmode=disable"
dsn+=" pool_max_conns=${PG_POOL_MAX_CONNS}"

# A failing test is the suite's answer, not a script error, so the ERR trap
# stands down and the run ends with go test's own status.
trap - ERR
INTEGRATION_PG_DSN="$dsn" go test -tags integration -race "$@"
