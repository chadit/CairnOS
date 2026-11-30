#!/usr/bin/env bash
set -euo pipefail
trap 'echo "E: integration_test failed on line $LINENO" >&2' ERR

# integration_test.sh - exercise integration.sh against stub container
# runtimes and a stub go.
#
# Every case runs the real script with PATH holding only a case's fakes. Each
# fake logs the command it was given, so the assertions are about what the
# script asked the runtime and go to do: which runtime it picked, the
# container it started and removed, and the address the tests received.
#
# Usage:
#   scripts/integration_test.sh
#
# Touches no network, no container runtime, and no repository state.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly SCRIPT_DIR
readonly SUBJECT="${SCRIPT_DIR}/integration.sh"

WORK_DIR="$(mktemp -d)"
readonly WORK_DIR
trap 'rm -rf -- "$WORK_DIR"' EXIT

FAILURES=0

# ─── Logging ────────────────────────────────────────────────────────────────

# info logs a progress line on stderr. Returns 0.
info() { echo "I: $*" >&2; }

# error logs a problem on stderr and lets the run go on. Returns 0.
error() { echo "E: $*" >&2; }

# die logs why the run cannot go on and stops it. Exits 1, never returns.
die() {
	echo "E: $*" >&2
	exit 1
}

# fail records one broken expectation and keeps the run going, so a single
# invocation reports every problem instead of only the first.
# Returns 0 always.
fail() {
	echo "E: $*" >&2
	FAILURES=$((FAILURES + 1))
}

# ─── Fakes ──────────────────────────────────────────────────────────────────

# FAKE_RUNTIME stands in for docker and podman. It logs each call under the
# name it was installed as, and FAKE_* variables pick each subcommand's answer.
# shellcheck disable=SC2016 # the fake expands its own variables when it runs
readonly FAKE_RUNTIME='printf "%s %s\n" "${0##*/}" "$*" >>"$FAKE_LOG"
case "$1" in
info) exit "${FAKE_INFO_STATUS:-0}" ;;
create) exit "${FAKE_CREATE_STATUS:-0}" ;;
start) exit "${FAKE_START_STATUS:-0}" ;;
exec) exit "${FAKE_EXEC_STATUS:-0}" ;;
port) printf "%s\n" "${FAKE_PORT_OUTPUT:-127.0.0.1:55432}" ;;
logs) echo "fake postgres log" ;;
rm) exit 0 ;;
*) exit 64 ;;
esac'

# FAKE_GO logs its arguments and the address it was handed, then exits with
# FAKE_GO_STATUS.
# shellcheck disable=SC2016 # the fake expands its own variables when it runs
readonly FAKE_GO='printf "go %s\n" "$*" >>"$FAKE_LOG"
printf "dsn %s\n" "${INTEGRATION_PG_DSN:-}" >>"$FAKE_LOG"
exit "${FAKE_GO_STATUS:-0}"'

# write_fake installs one executable fake that this bash runs.
# Args: path, script body. Returns 0 on success.
write_fake() {
	printf '#!%s\n%s\n' "$BASH" "$2" >"$1"
	chmod +x "$1"
}

# new_case makes a case directory whose bin holds a fake go, an instant sleep,
# and one fake per runtime named, and prints its path.
# Args: case name, then the runtimes to install. Returns 0 on success.
new_case() {
	local dir="${WORK_DIR}/$1" runtime
	shift
	mkdir -p -- "${dir}/bin"
	write_fake "${dir}/bin/go" "$FAKE_GO"
	write_fake "${dir}/bin/sleep" 'exit 0'
	for runtime in "$@"; do
		write_fake "${dir}/bin/${runtime}" "$FAKE_RUNTIME"
	done
	: >"${dir}/calls.log"
	printf '%s\n' "$dir"
}

# ─── Running one case ──────────────────────────────────────────────────────

# run_subject runs the real script with only the case's fakes on PATH, logging
# their calls to <case>/calls.log and the script's stderr to <case>/stderr.log.
# Args: case directory, then the arguments for the script.
# Returns the script's own exit status.
run_subject() {
	local dir="$1"
	shift
	PATH="${dir}/bin" FAKE_LOG="${dir}/calls.log" "$BASH" "$SUBJECT" "$@" >/dev/null 2>"${dir}/stderr.log"
}

# assert_status fails the case unless the script exited as expected.
# Args: case name, wanted status, actual status.
# Returns 0 always; records a failure through fail.
assert_status() {
	local name="$1" want="$2" got="$3"
	[[ "$want" == "$got" ]] || fail "${name}: wanted exit status ${want}, got ${got}"
}

# assert_contains fails the case unless the file holds the fixed string.
# Args: case name, file, expected string.
# Returns 0 always; records a failure through fail.
assert_contains() {
	local name="$1" file="$2" needle="$3"
	grep -qF -- "$needle" "$file" || fail "${name}: expected ${file##*/} to contain: ${needle}"
}

# assert_lacks fails the case when the file holds the fixed string.
# Args: case name, file, string that must be absent.
# Returns 0 always; records a failure through fail.
assert_lacks() {
	local name="$1" file="$2" needle="$3"
	if grep -qF -- "$needle" "$file"; then
		fail "${name}: ${file##*/} should not contain: ${needle}"
	fi
}

# assert_removed_last fails the case unless the runtime's last call removed
# the named container, so nothing the script started outlives it.
# Args: case name, case directory, runtime, container name.
# Returns 0 always; records a failure through fail.
assert_removed_last() {
	local name="$1" dir="$2" runtime="$3" container="$4" last
	last="$(tail -n 1 -- "${dir}/calls.log")"
	[[ "$last" == "${runtime} rm --force ${container}" ]] ||
		fail "${name}: wanted the last call to remove ${container}, got: ${last}"
}

# ─── Cases ──────────────────────────────────────────────────────────────────

# case_tests_get_the_server_then_it_goes checks the whole run: the pinned image
# starts under the given name on a loopback port, the tests get its address
# and their arguments, and the container is removed after them.
# Returns 0 always; records failures through fail.
case_tests_get_the_server_then_it_goes() {
	local name="tests_get_the_server_then_it_goes" dir rc=0 image log
	image="$(sed -n 's/^readonly PG_IMAGE="\(.*\)"$/\1/p' "$SUBJECT")"
	dir="$(new_case "$name" docker)"
	log="${dir}/calls.log"
	PG_CONTAINER=cairnos-test-pg run_subject "$dir" ./tests/integration/... || rc=$?

	assert_status "$name" 0 "$rc"
	[[ -n "$image" ]] || fail "${name}: found no PG_IMAGE pin in ${SUBJECT##*/}"
	assert_contains "$name" "$log" "docker create --name cairnos-test-pg --memory=2g --publish 127.0.0.1::5432 "
	assert_contains "$name" "$log" "docker start cairnos-test-pg"
	assert_contains "$name" "$log" " ${image} postgres -c max_connections=100 -c fsync=off"
	assert_contains "$name" "$log" "go test -tags integration -race ./tests/integration/..."
	assert_contains "$name" "$log" "dsn host=127.0.0.1 port=55432 user=cairnos dbname=cairnos sslmode=disable pool_max_conns=4"
	assert_removed_last "$name" "$dir" docker cairnos-test-pg
}

# case_failing_tests_keep_their_status checks that a test failure is the run's
# answer: go test's status comes back unchanged, no script error is logged,
# and the container still goes.
# Returns 0 always; records failures through fail.
case_failing_tests_keep_their_status() {
	local name="failing_tests_keep_their_status" dir rc=0
	dir="$(new_case "$name" docker)"
	FAKE_GO_STATUS=3 PG_CONTAINER=cairnos-test-pg run_subject "$dir" ./tests/integration/... || rc=$?

	assert_status "$name" 3 "$rc"
	assert_lacks "$name" "${dir}/stderr.log" "failed on line"
	assert_removed_last "$name" "$dir" docker cairnos-test-pg
}

# case_server_never_ready_stops_before_tests checks that a server that never
# takes TCP connections stops the run with its log, before go test runs.
# Returns 0 always; records failures through fail.
case_server_never_ready_stops_before_tests() {
	local name="server_never_ready_stops_before_tests" dir rc=0
	dir="$(new_case "$name" docker)"
	FAKE_EXEC_STATUS=1 PG_CONTAINER=cairnos-test-pg run_subject "$dir" ./tests/integration/... || rc=$?

	assert_status "$name" 1 "$rc"
	assert_contains "$name" "${dir}/stderr.log" "did not take TCP connections after 120 tries"
	assert_contains "$name" "${dir}/stderr.log" "fake postgres log"
	assert_lacks "$name" "${dir}/calls.log" "go test"
	assert_removed_last "$name" "$dir" docker cairnos-test-pg
}

# case_refused_create_removes_nothing checks that a runtime refusing the
# container, as on a failed pull or a name another container already holds,
# stops the run before go test and removes no container, since the script
# created none and the name may belong to someone else.
# Returns 0 always; records failures through fail.
case_refused_create_removes_nothing() {
	local name="refused_create_removes_nothing" dir rc=0
	dir="$(new_case "$name" docker)"
	FAKE_CREATE_STATUS=125 PG_CONTAINER=cairnos-test-pg run_subject "$dir" ./tests/integration/... || rc=$?

	assert_status "$name" 1 "$rc"
	assert_contains "$name" "${dir}/stderr.log" "docker could not create container cairnos-test-pg"
	assert_lacks "$name" "${dir}/calls.log" "docker start"
	assert_lacks "$name" "${dir}/calls.log" "go test"
	assert_lacks "$name" "${dir}/calls.log" "docker rm"
}

# case_failed_start_removes_the_container checks that a container the runtime
# created but could not start, as on a port already bound, stops the run
# before go test and is still removed, since this run created it.
# Returns 0 always; records failures through fail.
case_failed_start_removes_the_container() {
	local name="failed_start_removes_the_container" dir rc=0
	dir="$(new_case "$name" docker)"
	FAKE_START_STATUS=125 PG_CONTAINER=cairnos-test-pg run_subject "$dir" ./tests/integration/... || rc=$?

	assert_status "$name" 1 "$rc"
	assert_contains "$name" "${dir}/stderr.log" "docker could not start container cairnos-test-pg"
	assert_lacks "$name" "${dir}/calls.log" "go test"
	assert_removed_last "$name" "$dir" docker cairnos-test-pg
}

# case_unreadable_port_stops_before_tests checks that a port answer that is not
# host:port stops the run instead of handing the tests a broken address.
# Returns 0 always; records failures through fail.
case_unreadable_port_stops_before_tests() {
	local name="unreadable_port_stops_before_tests" dir rc=0
	dir="$(new_case "$name" docker)"
	FAKE_PORT_OUTPUT="no binding" PG_CONTAINER=cairnos-test-pg run_subject "$dir" ./tests/integration/... || rc=$?

	assert_status "$name" 1 "$rc"
	assert_contains "$name" "${dir}/stderr.log" "could not read the published port from docker port: no binding"
	assert_lacks "$name" "${dir}/calls.log" "go test"
	assert_removed_last "$name" "$dir" docker cairnos-test-pg
}

# case_podman_when_docker_does_not_answer checks that a docker CLI whose daemon
# is down leaves the run to podman.
# Returns 0 always; records failures through fail.
case_podman_when_docker_does_not_answer() {
	local name="podman_when_docker_does_not_answer" dir rc=0
	dir="$(new_case "$name" docker podman)"
	FAKE_INFO_STATUS=1 PG_CONTAINER=cairnos-test-pg run_subject "$dir" ./tests/integration/... || rc=$?

	assert_status "$name" 0 "$rc"
	assert_contains "$name" "${dir}/calls.log" "podman create --name cairnos-test-pg"
	assert_lacks "$name" "${dir}/calls.log" "docker create"
	assert_removed_last "$name" "$dir" podman cairnos-test-pg
}

# case_podman_when_docker_is_absent checks that a host with only podman runs
# the container there.
# Returns 0 always; records failures through fail.
case_podman_when_docker_is_absent() {
	local name="podman_when_docker_is_absent" dir rc=0
	dir="$(new_case "$name" podman)"
	PG_CONTAINER=cairnos-test-pg run_subject "$dir" ./tests/integration/... || rc=$?

	assert_status "$name" 0 "$rc"
	assert_contains "$name" "${dir}/calls.log" "podman create --name cairnos-test-pg"
	assert_removed_last "$name" "$dir" podman cairnos-test-pg
}

# case_no_runtime_stops_before_tests checks that a host with neither runtime
# stops with a message naming what the suite needs.
# Returns 0 always; records failures through fail.
case_no_runtime_stops_before_tests() {
	local name="no_runtime_stops_before_tests" dir rc=0
	dir="$(new_case "$name")"
	run_subject "$dir" ./tests/integration/... || rc=$?

	assert_status "$name" 1 "$rc"
	assert_contains "$name" "${dir}/stderr.log" "neither a running docker nor podman is available"
	assert_lacks "$name" "${dir}/calls.log" "go test"
}

# case_default_name_is_per_run checks that a run with no PG_CONTAINER names its
# container after its own process and removes that same container.
# Returns 0 always; records failures through fail.
case_default_name_is_per_run() {
	local name="default_name_is_per_run" dir rc=0 container
	dir="$(new_case "$name" docker)"
	run_subject "$dir" ./tests/integration/... || rc=$?

	assert_status "$name" 0 "$rc"
	container="$(sed -n 's/^docker create .*--name \(cairnos-integration-[0-9][0-9]*\) .*$/\1/p' "${dir}/calls.log")"
	[[ -n "$container" ]] || fail "${name}: the run did not name its container cairnos-integration-<pid>"
	assert_removed_last "$name" "$dir" docker "$container"
}

# ─── Entry point ────────────────────────────────────────────────────────────

# main runs every case and reports the tally.
# Returns 0 when every case passed; 1 otherwise.
main() {
	local case_name failures_before passed=0 failed=0
	[[ -x "$SUBJECT" ]] || die "not executable: ${SUBJECT}"

	local cases=(
		case_tests_get_the_server_then_it_goes
		case_failing_tests_keep_their_status
		case_server_never_ready_stops_before_tests
		case_refused_create_removes_nothing
		case_failed_start_removes_the_container
		case_unreadable_port_stops_before_tests
		case_podman_when_docker_does_not_answer
		case_podman_when_docker_is_absent
		case_no_runtime_stops_before_tests
		case_default_name_is_per_run
	)
	for case_name in "${cases[@]}"; do
		failures_before="$FAILURES"
		"$case_name"
		if [[ "$FAILURES" -eq "$failures_before" ]]; then
			passed=$((passed + 1))
			info "PASS ${case_name}"
		else
			failed=$((failed + 1))
			error "FAIL ${case_name}"
		fi
	done

	[[ "$failed" -eq 0 ]] || die "${passed} passed, ${failed} failed"
	info "${passed} passed, ${failed} failed"
}

main "$@"
