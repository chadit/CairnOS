#!/usr/bin/env bash
set -euo pipefail
trap 'echo "E: update-deps_test failed on line $LINENO" >&2' ERR

# update-deps_test.sh - run update-deps.sh the way a person or CI runs it and
# check only what can be seen from outside it.
#
# Each case copies the real script into a scratch repository and runs it under
# an empty environment whose PATH holds fake tools and a fixed set of system
# tools, so no real go, curl, npm, or git is reachable and nothing touches the
# network. Each fake acts on what it is handed the way the real tool does: go
# get and go mod tidy edit go.mod, ncu and npm edit web/package.json and its
# lockfile, releaseage check compares the two graphs it is given, and bwpin
# rewrites the pin file in a live run. A case checks the exit status, the dry
# run's stdout, the files left in the tree, the stderr lines the contract
# names, and what reached an outside tool or server. Every case runs with a
# token set, and a fake fails the case when the token sits in its environment
# or arguments, or when curl sends it anywhere but api.github.com.
#
# The last case runs the Makefile's install_pinned recipe against a fake go.
#
# Usage:
#   scripts/update-deps_test.sh
#
# Requires: jq and make. Touches no network and no repository state.

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly SCRIPT_DIR
readonly SUBJECT="${SCRIPT_DIR}/update-deps.sh"
REPO_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
readonly REPO_DIR

WORK_DIR="$(mktemp -d)"
readonly WORK_DIR
readonly STUB_DIR="${WORK_DIR}/bin"
readonly SYS_DIR="${WORK_DIR}/sysbin"
readonly MAKE_STUB_DIR="${WORK_DIR}/makebin"
readonly DEFAULTS="${WORK_DIR}/defaults"
readonly FAKE_LIB="${WORK_DIR}/fake-lib.sh"

# The system tools the script and the fakes may use. Nothing else is on their
# PATH, so a real curl, go, npm, or git can never run.
readonly SYSTEM_TOOLS=(bash env sed awk jq sort mktemp cp mv rm cat tr grep dirname head tail mkdir chmod cut basename paste)

# The cutoff the fake releaseage hands out. Fixture dates sit either side of
# it: 2026-11-21 is too young, anything before 2026-11-20 is old enough.
readonly CUTOFF="2026-11-20T00:00:00Z"

# The commits the fixtures pin. A commit is 40 hex digits, a buf registry
# commit 32.
readonly CHECKOUT_COMMIT="1111111111111111111111111111111111111111"
readonly CHECKOUT_NEXT="5555555555555555555555555555555555555555"
readonly SETUP_GO_COMMIT="aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
readonly SETUP_GO_NEXT="2222222222222222222222222222222222222222"
readonly SETUP_GO_TENTH="6666666666666666666666666666666666666666"
readonly SETUP_GO_NINTH="9999999999999999999999999999999999999999"
readonly LINT_ACTION_COMMIT="bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
readonly UPLOAD_COMMIT="3333333333333333333333333333333333333333"
readonly UPLOAD_NEXT="4444444444444444444444444444444444444444"
readonly BSR_CURRENT="cccccccccccccccccccccccccccccccc"
readonly BSR_OLD_ENOUGH="dddddddddddddddddddddddddddddddd"
readonly BSR_YOUNG="eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
readonly BSR_OLDER="abababababababababababababababab"
readonly SETUP_NODE_COMMIT="7777777777777777777777777777777777777777"

# The Dockerfile's image digests: golang:1.27.2-alpine as pinned, 1.27.4-alpine
# for the go line the plan moves to, and the alpine runtime releases: 3.24.3 as
# pinned and rebuilt, the 3.24.4 the default fixture moves to, a 3.25.0 a day
# too young, and the digest every tag that is not a release carries.
readonly GOLANG_1272="sha256:1272127212721272127212721272127212721272127212721272127212721272"
readonly GOLANG_1274="sha256:1274127412741274127412741274127412741274127412741274127412741274"
readonly GOLANG_1275="sha256:1275127512751275127512751275127512751275127512751275127512751275"
readonly ALPINE_3243="sha256:3243324332433243324332433243324332433243324332433243324332433243"
readonly ALPINE_3243_REBUILT="sha256:3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c"
readonly ALPINE_3244="sha256:3244324432443244324432443244324432443244324432443244324432443244"
readonly ALPINE_3250="sha256:3250325032503250325032503250325032503250325032503250325032503250"
readonly ALPINE_4000="sha256:4000400040004000400040004000400040004000400040004000400040004000"
readonly ALPINE_OTHER="sha256:a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0"

# The stand-in date's clock, 2026-11-23T00:00:00Z in epoch seconds: three days
# after CUTOFF.
readonly NOW_EPOCH=1795392000

# The postgres image digests the Docker Hub fixture serves. The pin starts at
# PG17, the digest 17-alpine still carries.
readonly PG16="sha256:6666666666666666666666666666666666666666666666666666666666666666"
readonly PG17="sha256:1717171717171717171717171717171717171717171717171717171717171717"
readonly PG17_REBUILT="sha256:7777777777777777777777777777777777777777777777777777777777777777"
readonly PG18="sha256:8888888888888888888888888888888888888888888888888888888888888888"
readonly PG19="sha256:9999999999999999999999999999999999999999999999999999999999999999"

# The token every case runs with, unless it sets CASE_TOKEN itself.
readonly SECRET_TOKEN="fixture-secret-token"

FAILURES=0

# A step written as `- uses:` and one under a `- name:`, so both rewrite shapes
# get exercised, and the golangci-lint version ci.yml asks for.
readonly STANDARD_WORKFLOW="name: ci
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@${CHECKOUT_COMMIT} # v7.0.1
      - name: Set up Go
        uses: actions/setup-go@${SETUP_GO_COMMIT} # v7.1.0
      - name: Set up Node
        uses: actions/setup-node@${SETUP_NODE_COMMIT} # v6.0.0
        with:
          node-version: 24.11.1
      - name: Lint
        uses: golangci/golangci-lint-action@${LINT_ACTION_COMMIT} # v9.3.0
        with:
          version: v2.14.0"

# A workflow under the other extension GitHub runs, sharing setup-go with
# ci.yml and pinning one action of its own.
readonly RELEASE_WORKFLOW="name: release
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/setup-go@${SETUP_GO_COMMIT} # v7.1.0
      - uses: actions/upload-artifact@${UPLOAD_COMMIT} # v4.0.0"

# ─── Logging ────────────────────────────────────────────────────────────────

# info logs a progress line on stderr. Returns 0.
info() { echo "I: $*" >&2; }

# error logs a problem on stderr and lets the run go on. Returns 0.
error() { echo "E: $*" >&2; }

# warn logs something the reader should look at. Returns 0.
warn() { echo "W: $*" >&2; }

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

# cleanup removes every scratch repository and stub on any exit path.
# Returns 0.
cleanup() {
	rm -rf -- "$WORK_DIR"
}

trap cleanup EXIT

# ─── Fakes ──────────────────────────────────────────────────────────────────

# write_fake_lib writes the helpers every fake sources first, and the suite
# sources too.
# Returns 0 on success.
write_fake_lib() {
	cat >"$FAKE_LIB" <<'LIB'
# fake_start records one call in $FAKE_HANDED and when it came in $FAKE_TIMES,
# holds the fake to the token rules, and fails the call when $FAKE_FAIL, a
# glob, matches `<tool> <args>`.
# Args: tool name, the one variable allowed to hold the token or "", then the
#       call's arguments.
fake_start() {
	local tool="$1" allowed="$2" secret
	shift 2
	printf '%s %s\n' "$tool" "$*" >>"$FAKE_HANDED"
	printf '%s %s\n' "${EPOCHREALTIME:-}" "$tool" >>"$FAKE_TIMES"
	secret="$(cat -- "$FAKE_SECRET_FILE")"
	if [[ -n "$secret" ]]; then
		fake_check_token "$tool" "$allowed" "$secret" "$@"
	fi
	if [[ -n "${FAKE_FAIL:-}" && "$tool $*" == $FAKE_FAIL ]]; then
		echo "fake $tool failed as the case asked" >&2
		exit 1
	fi
}

# fake_check_token records a violation for each variable other than $allowed
# that holds the token, and each argument that does.
fake_check_token() {
	local tool="$1" allowed="$2" secret="$3" name arg
	shift 3
	{ env | grep -F -- "$secret" || true; } | cut -d= -f1 | while IFS= read -r name; do
		[[ "$name" == "$allowed" ]] || printf '%s had the token in %s\n' "$tool" "$name" >>"$FAKE_VIOLATIONS"
	done
	for arg in "$@"; do
		[[ "$arg" != *"$secret"* ]] || printf '%s had the token in an argument\n' "$tool" >>"$FAKE_VIOLATIONS"
	done
}

# go_requirements prints `<path> <version>` for each module the go.mod at $1
# requires, in the one-line or the block form.
go_requirements() {
	awk '/^require \($/ { block = 1; next }
		block && /^\)/ { block = 0; next }
		block && NF >= 2 { print $1, $2; next }
		/^require [^(]/ { print $2, $3 }' "$1"
}
LIB
}

# write_fake_go installs the fake go, which also stands in for tools/bwpin.
# Returns 0 on success.
write_fake_go() {
	cat >"${STUB_DIR}/go" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
# shellcheck source=/dev/null
. "$FAKE_LIB"

# required prints the version go.mod requires of module $1.
required() {
	go_requirements go.mod | awk -v path="$1" '$1 == path { print $2 }'
}

# set_requirement makes go.mod require module $1 at $2, or sets the go line
# when $1 is go, and adds the go.sum line go get would.
set_requirement() {
	local path="$1" version="$2"
	if [[ "$path" == go ]]; then
		sed -i.bak "s/^go .*/go ${version}/" go.mod
	elif grep -q "^require ${path} " go.mod; then
		sed -i.bak "s|^require ${path} .*|require ${path} ${version}|" go.mod
	else
		printf 'require %s %s\n' "$path" "$version" >>go.mod
	fi
	rm -f go.mod.bak
	printf '%s %s h1:fake=\n' "$path" "$version" >>go.sum
}

# graph prints go.mod the way `go list -m -json all` does: the main module,
# then one record per requirement.
graph() {
	awk '/^go [0-9]/ { print $2 }' go.mod | jq -Rc '{Path: "github.com/chadit/CairnOS", Main: true, GoVersion: .}'
	go_requirements go.mod | jq -Rc 'split(" ") | {Path: .[0], Version: .[1]}'
}

# tool_modules prints the module that provides each tool directive's package:
# the longest required path that starts it.
tool_modules() {
	local tool
	awk '/^tool / { print $2 }' go.mod | while IFS= read -r tool; do
		go_requirements go.mod | awk -v tool="$tool" 'tool == $1 || index(tool, $1 "/") == 1 { print length($1), $1 }' |
			sort -rn | head -n 1 | cut -d' ' -f2
	done
}

# listing prints the `go list -m -u -versions -json` record of each module
# argument: its version from go.mod or from the @version it names, and the
# newer versions FAKE_UPDATES lists for it, the newest as its Update.
listing() {
	local arg path version
	for arg in "$@"; do
		path="${arg%@*}"
		version="${arg#*@}"
		[[ "$arg" == *@* ]] || version="$(required "$path")"
		jq -nc --arg path "$path" --arg version "$version" --rawfile updates "$FAKE_UPDATES" '
			[$updates | split("\n")[] | split(" ") | select(.[0] == $path) | .[1]] as $newer
			| {Path: $path, Version: $version, Versions: ([$version] + $newer)}
			+ (if $newer == [] then {} else {Update: {Version: $newer[-1]}} end)'
	done
}

# get_modules moves each `<path>@<version>` argument the way go get does.
get_modules() {
	local arg
	for arg in "$@"; do
		set_requirement "${arg%@*}" "${arg#*@}"
	done
}

# tidy adds what FAKE_TIDY_ADDS lists, the way tidy adds a module a package
# needs.
tidy() {
	local path version
	while read -r path version; do
		set_requirement "$path" "$version"
	done <"$FAKE_TIDY_ADDS"
}

# bwpin stands in for tools/bwpin: it moves the pin to the newest release in
# FAKE_BW_RELEASES published before the -cutoff it was handed, or with
# -dry-run prints that move, or FAKE_BW_REPORT when a case set one.
bwpin() {
	local cutoff="$2" mode="${3:-}" pin=internal/cli/bwpin_gen.go current newest next="" released=""
	if [[ "$mode" == -dry-run && -n "${FAKE_BW_REPORT:-}" ]]; then
		cat -- "$FAKE_BW_REPORT"
		return
	fi
	current="$(sed -n 's/^.*bwVersion *= *"\([^"]*\)".*$/\1/p' "$pin")"
	newest="$(awk -v cutoff="$cutoff" '$2 < cutoff { line = $0 } END { print line }' "$FAKE_BW_RELEASES")"
	read -r next released <<<"$newest" || true
	if [[ -z "$next" || "$next" == "$current" ]]; then
		return
	fi
	if [[ "$mode" == -dry-run ]]; then
		printf 'bw\t%s\t%s\t%s\n' "$current" "$next" "$released"
		return
	fi
	sed -i.bak "s/bwVersion = \"[^\"]*\"/bwVersion = \"${next}\"/" "$pin"
	rm -f "${pin}.bak"
}

# unknown fails a call this fake does not stand in for.
unknown() {
	echo "the fake go does not know: go $*" >&2
	exit 2
}

# build copies the fake releaseage to the -o path a build of ./tools/releaseage
# names.
build() {
	local out=""
	[[ " $* " == *" ./tools/releaseage "* ]] || unknown build "$@"
	while (($# > 0)); do
		[[ "$1" != -o ]] || out="$2"
		shift
	done
	[[ -n "$out" ]] || unknown build
	cp -p -- "$FAKE_RELEASEAGE" "$out"
}

# list answers the go list queries the script makes, told apart by the flags
# that change what go list prints rather than by their spelling: -deps for
# packages, -m with -u for update listings, -m with `all` for the graph, and
# -m with a -f template for one field.
list() {
	local format="" modules=false deps=false updates=false
	local -a names=()
	while (($# > 0)); do
		case "$1" in
		-f) format="$2" && shift ;;
		-m) modules=true ;;
		-deps) deps=true ;;
		-u) updates=true ;;
		-*) ;;
		*) names+=("$1") ;;
		esac
		shift
	done
	answer_list "$format" "$modules" "$deps" "$updates" ${names[@]+"${names[@]}"}
}

# answer_list prints what one parsed go list query asks for.
answer_list() {
	local format="$1" modules="$2" deps="$3" updates="$4"
	shift 4
	if [[ "$deps" == true && "$*" == tool ]]; then
		tool_modules
	elif [[ "$deps" == true ]]; then
		cat -- "$FAKE_IMPORTS"
	elif [[ "$modules" == true && "$updates" == true ]]; then
		listing "$@"
	elif [[ "$modules" == true && "$*" == all ]]; then
		graph
	elif [[ "$modules" == true && "$format" == *GoVersion* && $# -eq 0 ]]; then
		awk '/^go [0-9]/ { print $2 }' go.mod
	elif [[ "$modules" == true && "$format" == *.Version* && $# -eq 1 ]]; then
		required "$1"
	else
		unknown list "$@"
	fi
}

if [[ "${1:-} ${2:-}" == "run ./tools/bwpin" ]]; then
	fake_start bwpin GH_TOKEN "$@"
	# GitHub answers 401 when the run has a token and bwpin was not handed it.
	if [[ -s "$FAKE_SECRET_FILE" && "${GH_TOKEN:-}" != "$(cat -- "$FAKE_SECRET_FILE")" ]]; then
		echo "GitHub answered 401" >&2
		exit 1
	fi
	bwpin "${@:3}"
	exit 0
fi

fake_start go "" "$@"
case "${1:-} ${2:-}" in
"build "*) build "${@:2}" ;;
"list "*) list "${@:2}" ;;
"mod graph") cat -- "$FAKE_GO_GRAPH" ;;
"mod tidy") tidy ;;
"get "*) get_modules "${@:2}" ;;
"tool buf")
	[[ "$*" == "tool buf dep update" ]] || unknown "$@"
	printf 'commit: %s\n' "$(sed -n 's|^ *- buf.build/googleapis/googleapis:\([0-9a-f]*\).*$|\1|p' buf.yaml)" >buf.lock
	;;
*) unknown "$@" ;;
esac
STUB
}

# write_fake_releaseage installs the fake age checker the fake go build hands
# the script. Each command judges by the -cutoff it is handed.
# Returns 0 on success.
write_fake_releaseage() {
	cat >"${STUB_DIR}/releaseage" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
# shellcheck source=/dev/null
. "$FAKE_LIB"

# plan prints, for each record on stdin with an Update, the newest version in
# its Versions that FAKE_UPDATES dates before cutoff $1, and the newest Go
# release before $1 when it is not go line $2.
plan() {
	jq -rs --arg cutoff "$1" --arg go "$2" --rawfile updates "$FAKE_UPDATES" '
		[$updates | split("\n")[] | split(" ") | select(length == 3) | {path: .[0], version: .[1], released: .[2]}] as $known
		| (.[] | select(.Update != null) | . as $record
			| [$known[] | select(.path == $record.Path and .released < $cutoff and .version != $record.Version
				and ((.version as $v | $record.Versions | index($v)) != null))] | last
			| select(. != null) | "\($record.Path)\t\($record.Version)\t\(.version)\t\(.released)"),
		  ([$known[] | select(.path == "go" and .released < $cutoff)] | last
			| select(. != null and .version != $go) | "go\t\($go)\t\(.version)\t\(.released)")'
}

# npm_moves prints the newest version FAKE_NPM_UPDATES dates before cutoff $1
# for each package the package.json at $2 pins. Like releaseage, it logs each
# newer release it skips as young or holds for having no publish time, which
# the fixture writes as `undated`.
npm_moves() {
	local filter='
		[$updates | split("\n")[] | split(" ") | select(length == 3) | {name: .[0], version: .[1], released: .[2]}] as $known
		| (.dependencies // {}) + (.devDependencies // {}) | to_entries[] | . as $dep
		| [$known[] | select(.name == $dep.key and .version != $dep.value)]'
	jq -r --arg cutoff "$1" --rawfile updates "$FAKE_NPM_UPDATES" "${filter}"'
		| .[] | select(.released == "undated" or .released >= $cutoff)
		| "level=INFO msg=\"skipped or held a package release\" package=\(.name) version=\(.version)"' "$2" >&2
	jq -r --arg cutoff "$1" --rawfile updates "$FAKE_NPM_UPDATES" "${filter}"'
		| [.[] | select(.released != "undated" and .released < $cutoff)] | last
		| select(. != null) | "\($dep.key)\t\($dep.value)\t\(.version)\t\(.released)"' "$2"
}

# check exits 3 when graph $2 holds a version FAKE_YOUNG lists that graph $1
# does not, and 1 when the case says the check cannot finish.
check() {
	local young
	if [[ -n "${FAKE_CHECK_CANNOT_FINISH:-}" ]]; then
		echo "the module index has not caught up" >&2
		exit 1
	fi
	young="$(jq -nr --slurpfile before "$1" --slurpfile after "$2" --rawfile young "$FAKE_YOUNG" '
		[$young | split("\n")[] | select(length > 0)] as $listed
		| [$before[] | "\(.Path) \(.Version)"] as $had
		| $after[] | "\(.Path) \(.Version)"
		| select(. as $module | ($listed | index($module)) != null and ($had | index($module)) == null)')"
	if [[ -n "$young" ]]; then
		echo "too young: ${young}" >&2
		exit 3
	fi
}

fake_start releaseage "" "$@"
case "${1:-}" in
plan) plan "$3" "$5" ;;
npm) npm_moves "$3" "$4" ;;
check) check "$4" "$5" ;;
*) exit 2 ;;
esac
STUB
}

# write_fake_curl installs the fake curl. It ties any bearer token it is handed
# to the host the request goes to, and serves each server's canned answer.
# Returns 0 on success.
write_fake_curl() {
	cat >"${STUB_DIR}/curl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
# shellcheck source=/dev/null
. "$FAKE_LIB"

# check_authorization records a violation for an authorization sent to any
# host but api.github.com, sent with no token in the run, or holding anything
# but the case's token. In a run with a token, a GitHub request without it
# gets the 401 GitHub would give, which curl -f turns into exit 22.
check_authorization() {
	local host="$1" config="$2" bearer secret
	shift 2
	printf '%s\n' "$config" "$@" | grep -q 'Authorization:' || return 0
	bearer="$(printf '%s\n' "$config" "$@" | sed -n 's/^.*Authorization: Bearer \([^"]*\)"*$/\1/p' | head -n 1)"
	secret="$(cat -- "$FAKE_SECRET_FILE")"
	if [[ "$host" != api.github.com ]]; then
		printf 'curl sent an authorization to %s\n' "$host" >>"$FAKE_VIOLATIONS"
	elif [[ -z "$secret" ]]; then
		printf 'curl sent an authorization in a run with no token\n' >>"$FAKE_VIOLATIONS"
	elif [[ "$bearer" != "$secret" ]]; then
		printf 'curl sent an authorization that is not the token\n' >>"$FAKE_VIOLATIONS"
	fi
}

# check_github_token fails a GitHub request the way GitHub answers one that
# lacks the run's token.
check_github_token() {
	local host="$1" config="$2" secret
	shift 2
	secret="$(cat -- "$FAKE_SECRET_FILE")"
	if [[ "$host" == api.github.com && -n "$secret" ]] &&
		! printf '%s\n' "$config" "$@" | grep -qF -- "Authorization: Bearer ${secret}"; then
		exit 22
	fi
}

# check_time_limits records a violation for a request sent without both of
# curl's time limits, since a server that never answers would then hold the
# run forever. A host the case names in FAKE_SILENT_HOST never answers, so a
# request to it exits 28, the status curl gives once a limit runs out.
check_time_limits() {
	local host="$1" connect total
	shift
	connect="$(option_value --connect-timeout "$@")"
	total="$(option_value --max-time "$@")"
	if [[ ! "$connect" =~ ^[0-9]+$ || ! "$total" =~ ^[0-9]+$ ]]; then
		printf 'curl was handed no connect and total time limit for %s\n' "$host" >>"$FAKE_VIOLATIONS"
	fi
	if [[ -n "${FAKE_SILENT_HOST:-}" && "$host" == "$FAKE_SILENT_HOST" ]]; then
		exit 28
	fi
}

# serve_file prints a fixture, and fails the way curl -f fails on an HTTP
# error when the fixture is missing or empty.
serve_file() {
	[[ -s "$1" ]] || exit 22
	cat -- "$1"
}

# option_value prints the argument that follows option $1 in the rest.
option_value() {
	local option="$1"
	shift
	while (($# > 1)); do
		if [[ "$1" == "$option" ]]; then
			printf '%s\n' "$2"
			return
		fi
		shift
	done
}

# serve_tags prints a Docker Hub tags page, keeping the tags whose name holds
# $2, the way Docker Hub's name filter does. A page that is not JSON is served
# as it is.
serve_tags() {
	[[ -s "$1" ]] || exit 22
	jq -c --arg name "$2" '.results |= map(select(.name | contains($name)))' "$1" 2>/dev/null || cat -- "$1"
}

# serve_bsr answers the label history only for the request the registry
# documents: owner, module, and label of the pinned dependency, and a page of
# 20.
serve_bsr() {
	local body
	body="$(option_value -d "$@")"
	jq -e '.pageSize == 20 and .labelRef.name == {owner: "googleapis", module: "googleapis", label: "main"}' \
		<<<"$body" >/dev/null 2>&1 || exit 22
	serve_file "$FAKE_BSR_HISTORY"
}

# serve_tag prints the commit FAKE_TAG_COMMITS gives tag $2 of repository $1.
# FAKE_LOCK_ON_TAG names a file to make unreadable first, so the rewrite that
# follows fails part way.
serve_tag() {
	local commit
	commit="$(awk -v repo="$1" -v tag="$2" '$1 == repo && $2 == tag { print $3 }' "$FAKE_TAG_COMMITS")"
	[[ -n "$commit" ]] || exit 22
	if [[ -n "${FAKE_LOCK_ON_TAG:-}" ]]; then
		chmod 000 "$FAKE_LOCK_ON_TAG"
	fi
	printf '%s' "$commit"
}

fake_start curl "" "$@"
url="${*: -1}"
host="${url#https://}"
host="${host%%/*}"
printf '%s\n' "$url" >>"$FAKE_REQUESTS"
config=""
if [[ " $* " == *" -K - "* ]]; then
	config="$(cat)"
fi
check_authorization "$host" "$config" "$@"
check_github_token "$host" "$config" "$@"
check_time_limits "$host" "$@"
out="$(option_value -o "$@")"
if [[ -n "$out" ]]; then
	exec >"$out"
fi

repo="${url#https://api.github.com/repos/}"
repo="${repo%%/releases*}"
repo="${repo%%/commits/*}"
case "$url" in
"https://hub.docker.com/v2/repositories/library/postgres/tags?page_size=100&name=-alpine") serve_file "$FAKE_PG_TAGS" ;;
https://buf.build/buf.registry.module.v1.LabelService/ListLabelHistory) serve_bsr "$@" ;;
"https://hub.docker.com/v2/repositories/library/golang/tags?page_size=100&name="*) serve_tags "$FAKE_GOLANG_TAGS" "${url##*name=}" ;;
"https://hub.docker.com/v2/repositories/library/alpine/tags?page_size=100&ordering=last_updated") serve_file "$FAKE_ALPINE_TAGS" ;;
"https://nodejs.org/dist/index.json") serve_file "$FAKE_NODE_INDEX" ;;
"https://api.github.com/repos/${repo}/releases?per_page=100") serve_file "${FAKE_RELEASES}/${repo//\//_}.json" ;;
"https://api.github.com/repos/${repo}/commits/refs/tags/"*) serve_tag "$repo" "${url##*/}" ;;
*) exit 22 ;;
esac
STUB
}

# write_fake_web_tools installs the fake npx, which stands in for
# npm-check-updates, and the fake npm. ncu refuses a cooldown that starts after
# the cutoff, and takes the newest version older than its cooldown for each
# package it is not told to reject. npm writes the lockfile, taking nothing
# published after the --before it is handed.
# Returns 0 on success.
write_fake_web_tools() {
	cat >"${STUB_DIR}/npx" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
# shellcheck source=/dev/null
. "$FAKE_LIB"
fake_start npx "" "$@"
cooldown=""
reject=""
while (($# > 0)); do
	case "$1" in
	--cooldown) cooldown="${2%m}" ;;
	--reject) reject="$2" ;;
	esac
	shift
done
# The script read its clock after the call before this one, so a cooldown
# that reaches back from then to no later than the cutoff is one that keeps
# out every version released after it.
before="$(tail -n 2 "$FAKE_TIMES" | head -n 1 | cut -d' ' -f1)"
if ! jq -en --argjson before "$before" --argjson minutes "$cooldown" --arg cutoff "$FAKE_CUTOFF" \
	'$before - $minutes * 60 <= ($cutoff | fromdate)' >/dev/null; then
	echo "npm-check-updates: a ${cooldown}m cooldown starts after the cutoff" >&2
	exit 1
fi
jq --argjson minutes "$cooldown" --arg reject "$reject" --rawfile updates "$FAKE_NPM_UPDATES" '
	[$updates | split("\n")[] | split(" ") | select(length == 3) | {name: .[0], version: .[1], released: .[2]}] as $known
	| ($reject | split(",")) as $held
	| .dependencies |= with_entries(.key as $name
		| ([$known[] | select(.name == $name and (.released | fromdate) <= (now - $minutes * 60))] | last) as $pick
		| if $pick == null or ($held | index($name)) != null then . else .value = $pick.version end)' \
	package.json >package.json.next
mv -- package.json.next package.json
STUB

	cat >"${STUB_DIR}/npm" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
# shellcheck source=/dev/null
. "$FAKE_LIB"
fake_start npm "" "$@"
case "${1:-}" in
install | update) ;;
*)
	echo "the fake npm does not know: npm $*" >&2
	exit 2
	;;
esac
before=""
if [[ "${2:-}" == --before=* ]]; then
	before="${2#--before=}"
fi
jq -n --arg before "$before" --rawfile registry "$FAKE_NPM_REGISTRY" '
	[$registry | split("\n")[] | split(" ") | select(length == 3) | {name: .[0], version: .[1], published: .[2]}
		| select($before == "" or .published <= $before)]
	| group_by(.name) | map({key: .[0].name, value: .[-1].version}) | from_entries
	| {lockfileVersion: 3, packages: .}' >package-lock.json
STUB
}

# write_fake_repo_tools installs the fake make, whose proto target writes what
# it generated from, and the fake git, whose status a live run prints.
# Returns 0 on success.
write_fake_repo_tools() {
	cat >"${STUB_DIR}/make" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
# shellcheck source=/dev/null
. "$FAKE_LIB"
fake_start make "" "$@"
[[ "$*" == proto ]] || exit 2
mkdir -p gen
sed -n 's|^ *- buf.build/googleapis/googleapis:\([0-9a-f]*\).*$|generated from \1|p' buf.yaml >gen/proto.txt
STUB

	cat >"${STUB_DIR}/git" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
# shellcheck source=/dev/null
. "$FAKE_LIB"
fake_start git "" "$@"
[[ "$*" == "status --short" ]] || exit 2
echo " M fake-git-status"
STUB

	# The go the Makefile cases run: `go install <package>@<version>` writes a
	# binary that prints its version, or fails when FAKE_INSTALL says so.
	mkdir -p -- "$MAKE_STUB_DIR"
	cat >"${MAKE_STUB_DIR}/go" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
[[ "${1:-}" == install && "$FAKE_INSTALL" == installs ]] || exit 1
target="${GOBIN}/$(basename "${2%@*}")"
printf '#!/bin/sh\necho %s\n' "${2##*@}" >"$target"
chmod -- 755 "$target"
STUB
	chmod -- 755 "${MAKE_STUB_DIR}/go"
}

# write_fake_date installs the stand-in date, which tells the time FAKE_NOW
# gives in epoch seconds and acts as the flavor FAKE_DATE_FLAVOR names: gnu
# answers --version and reads -d @<seconds>, bsd and broken read -r <seconds>,
# and broken prints a date in no format it was asked for.
# Returns 0 on success.
write_fake_date() {
	cat >"${STUB_DIR}/date" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
# shellcheck source=/dev/null
. "$FAKE_LIB"

# refuse fails the way date fails on an option its flavor lacks.
refuse() {
	echo "date: illegal option ${1}" >&2
	exit 1
}

# epoch_of prints the seconds a -d @<seconds> or -r <seconds> option names.
epoch_of() {
	case "${FAKE_DATE_FLAVOR}:$1" in
	gnu:-d) [[ "$2" == @* ]] && printf '%s\n' "${2#@}" || refuse "$1" ;;
	bsd:-r | broken:-r) printf '%s\n' "$2" ;;
	*) refuse "$1" ;;
	esac
}

fake_start date "" "$@"
utc=false
epoch="$FAKE_NOW"
format=""
while (($# > 0)); do
	case "$1" in
	--version) [[ "$FAKE_DATE_FLAVOR" == gnu ]] && echo "date (GNU coreutils) 9.5" && exit 0 || refuse "$1" ;;
	-u) utc=true ;;
	-d | -r) epoch="$(epoch_of "$1" "${2:-}")" && shift ;;
	+*) format="${1#+}" ;;
	*) refuse "$1" ;;
	esac
	shift
done
if [[ "$format" == %s ]]; then
	printf '%s\n' "$epoch"
elif [[ "$FAKE_DATE_FLAVOR" == broken ]]; then
	echo "Fri Nov 20 00:00:00 2026"
elif [[ "$utc" == true ]]; then
	jq -nr --argjson at "$epoch" --arg format "$format" '$at | strftime($format)'
else
	jq -nr --argjson at "$epoch" --arg format "$format" '$at | strflocaltime($format)'
fi
STUB
}

# write_stubs installs every fake and links the system tools into SYS_DIR.
# Returns 0 on success; dies when a system tool is missing.
write_stubs() {
	local tool path
	mkdir -p -- "$STUB_DIR" "$SYS_DIR"
	write_fake_lib
	write_fake_go
	write_fake_releaseage
	write_fake_curl
	write_fake_web_tools
	write_fake_repo_tools
	write_fake_date
	chmod -- +x "$STUB_DIR"/*

	for tool in "${SYSTEM_TOOLS[@]}"; do
		path="$(type -P "$tool")" || die "${tool} is required"
		ln -s -- "$path" "${SYS_DIR}/${tool}"
	done
}

# ─── Fixtures ───────────────────────────────────────────────────────────────

# release renders one GitHub release, immutable unless the kind says
# otherwise. An empty publish time renders null, the way GitHub renders a
# release it has no date for.
# Args: tag, publish time or "", and optionally "draft", "prerelease",
#       "mutable", or "no-immutable" for a release with no immutable key.
# Returns 0 and prints the JSON object.
release() {
	local tag="$1" published="$2" kind="${3:-}"
	jq -nc --arg tag "$tag" --arg published "$published" --arg kind "$kind" '
		{tag_name: $tag, published_at: (if $published == "" then null else $published end),
		 draft: ($kind == "draft"), prerelease: ($kind == "prerelease"), immutable: ($kind != "mutable")}
		| if $kind == "no-immutable" then del(.immutable) else . end'
}

# write_releases writes one repository's release list into a fixture directory.
# Args: directory, owner/repo, then one rendered release per argument.
# Returns 0 on success.
write_releases() {
	local dir="$1" repo="$2"
	shift 2
	mkdir -p -- "$dir"
	printf '%s\n' "$@" | jq -s '.' >"${dir}/${repo//\//_}.json"
}

# copy_default_releases gives a case its own copy of the default release lists,
# for a case that changes one repository's list, and prints the directory.
# Args: case directory.
# Returns 0 on success.
copy_default_releases() {
	local dir="$1/releases"
	mkdir -p -- "$dir"
	cp -- "${DEFAULTS}/releases/"*.json "$dir/"
	printf '%s\n' "$dir"
}

# write_pg_tags writes a Docker Hub page, one tag record per argument, each as
# `<tag> <digest> <pushed>`, and prints its path.
# Args: case directory, then the records.
# Returns 0 on success.
write_pg_tags() {
	local dir="$1"
	shift
	write_hub_tags "${dir}/pg-tags.json" "$@"
}

# write_hub_tags writes a Docker Hub tags page to a file, one tag record per
# argument, each as `<tag> <digest> <pushed>`, and prints its path.
# Args: file, then the records.
# Returns 0 on success.
write_hub_tags() {
	local file="$1" record
	shift
	for record in "$@"; do
		jq -nc --arg record "$record" '$record | split(" ") | {name: .[0], digest: .[1], tag_last_pushed: .[2]}'
	done | jq -s '{results: .}' >"$file"
	printf '%s\n' "$file"
}

# write_node_index writes a nodejs.org release index, one release per argument,
# each as `<vX.Y.Z> <LTS codename, false, or null> <date>`, and prints its path.
# Args: case directory, then the releases.
# Returns 0 on success.
write_node_index() {
	local file="$1/node-index.json" entry
	shift
	for entry in "$@"; do
		jq -nc --arg entry "$entry" \
			'$entry | split(" ") | {version: .[0], lts: (if .[1] == "false" then false elif .[1] == "null" then null else .[1] end), date: .[2]}'
	done | jq -s . >"$file"
	printf '%s\n' "$file"
}

# write_hostile_history writes a buf registry history whose two newest
# old-enough entries are hostile: one commit id carries sed and shell syntax
# and a newline, and one create time carries a trailing command. Behind them
# sits the well-formed BSR_OLD_ENOUGH, then the pin. Prints its path.
# Args: case directory.
# Returns 0 on success.
write_hostile_history() {
	local file="$1/bsr-history.json"
	jq -nc --arg old "$BSR_OLD_ENOUGH" --arg current "$BSR_CURRENT" \
		'{values: [{commit: {id: "aaaa|s|x|evil|g;$(touch pwned)\nsecond", createTime: "2026-11-16T10:00:00Z"}},
			{commit: {id: "ffffffffffffffffffffffffffffffff", createTime: "2026-11-15T12:00:00Z; evil"}},
			{commit: {id: $old, createTime: "2026-11-15T10:00:00.5Z"}},
			{commit: {id: $current, createTime: "2026-04-14T19:22:39.250267Z"}}]}' >"$file"
	printf '%s\n' "$file"
}

# write_history writes a buf registry history, newest first, one entry per
# argument as `<commit> <created>`, and prints its path.
# Args: case directory, then the entries.
# Returns 0 on success.
write_history() {
	local file="$1/bsr-history.json" entry
	shift
	for entry in "$@"; do
		jq -nc --arg entry "$entry" '$entry | split(" ") | {commit: {id: .[0], createTime: .[1]}}'
	done | jq -s '{values: .}' >"$file"
	printf '%s\n' "$file"
}

# write_defaults writes the fixtures most cases share. Each Go module, npm
# package, action, registry commit, image tag, and Bitwarden release has a
# newer version on each side of the cutoff, so a run that takes the young one
# shows in the tree or the report.
# Returns 0 on success.
write_defaults() {
	mkdir -p -- "$DEFAULTS"

	printf '%s\n' github.com/bufbuild/buf golang.org/x/mod modernc.org/sqlite modernc.org/libc \
		go.lsp.dev/protocol go.lsp.dev/jsonrpc2 >"${DEFAULTS}/imports.txt"

	# libc is left out of the plan, so its newer release must never be taken.
	cat >"${DEFAULTS}/updates.txt" <<'UPDATES'
github.com/bufbuild/buf v1.74.0 2026-10-14T16:49:57Z
github.com/bufbuild/buf v1.75.0 2026-11-01T00:00:00Z
golang.org/x/mod v0.42.0 2026-11-01T00:00:00Z
golang.org/x/mod v0.43.0 2026-11-21T00:00:00Z
golang.org/x/tools v0.31.0 2026-11-02T00:00:00Z
modernc.org/libc v1.80.0 2026-11-01T00:00:00Z
github.com/golangci/golangci-lint/v2 v2.15.0 2026-10-16T10:51:54Z
github.com/securego/gosec/v2 v2.30.0 2026-10-23T09:07:23Z
go 1.27.3 2026-11-01T00:00:00Z
go 1.27.4 2026-11-10T00:00:00Z
go 1.27.5 2026-11-21T00:00:00Z
UPDATES

	# The older sqlite next to the selected one would pin libc to the wrong
	# version, and so would buf's requirements before its move.
	cat >"${DEFAULTS}/graph.txt" <<'GRAPH'
github.com/chadit/CairnOS modernc.org/sqlite@v1.60.1
modernc.org/sqlite@v1.59.0 modernc.org/libc@v1.75.7
modernc.org/sqlite@v1.60.1 modernc.org/libc@v1.77.1
github.com/bufbuild/buf@v1.73.0 go.lsp.dev/protocol@v0.11.0
github.com/bufbuild/buf@v1.74.0 go.lsp.dev/jsonrpc2@v0.10.0
github.com/bufbuild/buf@v1.74.0 go.lsp.dev/protocol@v0.12.0
github.com/bufbuild/buf@v1.74.0 golang.org/x/mod@v0.41.0
GRAPH
	: >"${DEFAULTS}/none.txt"

	printf '%s\n' "react 19.3.1 2026-11-01T00:00:00Z" "typescript 7.0.2 2026-07-08T15:55:18Z" \
		"zod 4.2.0 2026-11-21T00:00:00Z" "npm-check-updates 23.2.0 2026-11-05T00:00:00Z" \
		"npm-check-updates 23.3.0 2026-11-21T00:00:00Z" >"${DEFAULTS}/npm-updates.txt"
	printf '%s\n' "lodash 4.17.21 2026-11-01T00:00:00.000Z" "lodash 4.17.22 2026-11-19T23:59:59.999Z" \
		"lodash 4.17.23 2026-11-20T00:00:00.000Z" >"${DEFAULTS}/npm-registry.txt"
	printf '%s\n' "2026.10.0 2026-11-01T00:00:00Z" "2026.11.0 2026-11-21T00:00:00Z" >"${DEFAULTS}/bw-releases.txt"

	write_releases "${DEFAULTS}/releases" actions/checkout "$(release nightly 2026-11-01T00:00:00Z)" \
		"$(release v7.0.1 2026-07-20T15:10:05Z)"
	write_releases "${DEFAULTS}/releases" actions/setup-go \
		"$(release v7.3.0 2026-11-21T00:00:00Z)" "$(release v7.2.0 2026-11-10T00:00:00Z)" \
		"$(release v7.1.0 2026-11-01T00:00:00Z)" "$(release v6.9.0 2026-11-21T00:00:00Z)"
	write_releases "${DEFAULTS}/releases" golangci/golangci-lint-action \
		"$(release v10.0.0 2026-11-01T00:00:00Z prerelease)" "$(release v9.4.0 2026-11-01T00:00:00Z draft)" \
		"$(release v9.3.0 2026-06-29T15:52:49Z)"
	write_releases "${DEFAULTS}/releases" actions/upload-artifact \
		"$(release v4.1.0 2026-11-01T00:00:00Z)" "$(release v4.0.0 2026-06-01T00:00:00Z)"
	write_releases "${DEFAULTS}/releases" actions/setup-node "$(release v6.0.0 2026-06-01T00:00:00Z)"

	# Node: 26.14.0 has no GitHub release yet, 26.13.1 is a day too young,
	# 26.13.0 is the pick, 27.1.0 is not LTS, 26.15.0 names no LTS codename,
	# and 22.22.2 is below the pin.
	write_node_index "$DEFAULTS" "v27.1.0 false 2026-11-02" "v27.0.0-alpha.1 false 2026-11-01" "v26.15.0 null 2026-11-01" \
		"v26.14.0 Lithium 2026-11-21" "v26.13.1 Lithium 2026-11-21" "v26.13.0 Lithium 2026-11-01" \
		"v24.22.3 Krypton 2026-11-10" "v24.11.1 Krypton 2026-10-01" "v22.22.2 Jod 2026-10-01" >/dev/null
	write_releases "${DEFAULTS}/releases" nodejs/node "$(release v27.1.0 2026-11-02T00:00:00Z)" "$(release v26.15.0 2026-11-01T00:00:00Z)" \
		"$(release v26.13.1 2026-11-21T00:00:00Z)" "$(release v26.13.0 2026-11-01T00:00:00Z)" \
		"$(release v24.22.3 2026-11-10T00:00:00Z)" "$(release v24.11.1 2026-10-01T00:00:00Z)"

	# The plan moves the go line to 1.27.4, whose alpine tag Docker Hub last
	# pushed before the cutoff. The suffixed tag shows a name filter match that
	# is not the tag.
	write_hub_tags "${DEFAULTS}/golang-tags.json" "1.27.4-alpine3.22 ${PG19} 2026-11-01T00:00:00Z" \
		"1.27.4-alpine ${GOLANG_1274} 2026-11-16T07:23:45.173281Z" "1.27.2-alpine ${GOLANG_1272} 2026-10-10T10:23:34Z" >/dev/null
	# Docker Hub lists alpine's tags newest push first. 3.25.0 is a day too
	# young, so the pin moves to 3.24.4. Every other newer push is a tag that
	# is not an X.Y.Z release, or a lower release.
	write_hub_tags "${DEFAULTS}/alpine-tags.json" "latest ${ALPINE_3250} 2026-11-21T06:00:47Z" \
		"3.25.0 ${ALPINE_3250} 2026-11-21T06:00:43.040363Z" "3.25 ${ALPINE_3250} 2026-11-21T06:00:40Z" \
		"edge ${ALPINE_OTHER} 2026-11-15T00:00:00Z" "20261115 ${ALPINE_OTHER} 2026-11-15T00:00:00Z" \
		"3.30.0_rc1 ${ALPINE_OTHER} 2026-11-12T00:00:00Z" "3.30.0-r1 ${ALPINE_OTHER} 2026-11-12T00:00:00Z" \
		"3.24.4 ${ALPINE_3244} 2026-11-10T00:00:00.5Z" "3.24 ${ALPINE_3244} 2026-11-10T00:00:00Z" \
		"3.23.9 ${ALPINE_OTHER} 2026-11-10T00:00:00Z" "3.24.3 ${ALPINE_3243} 2026-10-01T00:00:00Z" >/dev/null

	printf '%s\n' "actions/setup-go v7.2.0 ${SETUP_GO_NEXT}" "actions/upload-artifact v4.1.0 ${UPLOAD_NEXT}" \
		"actions/checkout v7.1.0 ${CHECKOUT_NEXT}" >"${DEFAULTS}/tag-commits.txt"

	write_history "$DEFAULTS" "${BSR_YOUNG} 2026-11-21T10:00:00.123Z" "${BSR_OLD_ENOUGH} 2026-11-15T10:00:00.5Z" \
		"${BSR_CURRENT} 2026-04-14T19:22:39.250267Z" >/dev/null

	# 19 is a day too young, 18 is old enough, 17 still carries the pin, and 16
	# is a lower major the pin must never move to.
	write_pg_tags "$DEFAULTS" "19-alpine ${PG19} 2026-11-21T16:08:20.146031Z" \
		"18-alpine ${PG18} 2026-11-15T10:00:00.123456Z" "18.1-alpine ${PG18} 2026-11-15T10:00:00Z" \
		"17-alpine ${PG17} 2026-11-01T00:00:00Z" "16-alpine ${PG16} 2026-11-02T00:00:00Z" \
		"alpine ${PG19} 2026-11-21T16:08:20Z" >/dev/null
}

# new_case makes a case's directory and prints its path.
# Args: case name.
# Returns 0 on success.
new_case() {
	local dir="${WORK_DIR}/$1"
	mkdir -p -- "$dir"
	printf '%s\n' "$dir"
}

# make_repo builds the scratch repository update-deps.sh reads and rewrites in
# case directory $1, every rewritten file at mode 0644, and prints its path.
# Args: case directory.
# Returns 0 on success.
make_repo() {
	local repo="$1/repo"
	mkdir -p -- "${repo}/scripts" "${repo}/.github/workflows" "${repo}/web" "${repo}/internal/cli"
	cp -- "$SUBJECT" "${repo}/scripts/update-deps.sh"
	printf 'readonly PG_IMAGE="postgres:17-alpine@%s"\n' "$PG17" >"${repo}/scripts/integration.sh"
	printf 'package cli\n\nconst (\n\tbwVersion = "2026.8.0"\n)\n' >"${repo}/internal/cli/bwpin_gen.go"
	printf '%s\n' '{"engines": {"node": "^24.11.0 || >=26.0.0"}, "dependencies": {"react": "19.3.0", "typescript": "6.0.3", "zod": "4.1.0"}}' \
		>"${repo}/web/package.json"
	printf 'FROM golang:1.27.2-alpine@%s AS builder\nRUN go build\nFROM alpine:3.24.3@%s\n' \
		"$GOLANG_1272" "$ALPINE_3243" >"${repo}/Dockerfile"
	printf 'TOOLS_DIR := bin/tools\nGOLANGCI_LINT_VERSION := v2.14.0\nGOSEC_VERSION := v2.29.0\n' >"${repo}/Makefile"
	printf 'version: v2\ndeps:\n  - buf.build/googleapis/googleapis:%s # gitleaks:allow\n' "$BSR_CURRENT" >"${repo}/buf.yaml"
	printf 'golang.org/x/mod v0.41.0 h1:fixture=\n' >"${repo}/go.sum"
	printf '%s\n' "$STANDARD_WORKFLOW" >"${repo}/.github/workflows/ci.yml"
	printf '%s\n' "$RELEASE_WORKFLOW" >"${repo}/.github/workflows/release.yaml"
	cat >"${repo}/go.mod" <<'GOMOD'
module github.com/chadit/CairnOS

go 1.27.2

require github.com/bufbuild/buf v1.73.0
require golang.org/x/mod v0.41.0
require golang.org/x/tools v0.30.0
require modernc.org/sqlite v1.60.1
require modernc.org/libc v1.75.7
require go.lsp.dev/jsonrpc2 v0.9.0
require go.lsp.dev/protocol v0.11.0

tool golang.org/x/tools/cmd/stringer
GOMOD
	chmod 644 "${repo}/Makefile" "${repo}/buf.yaml" "${repo}/scripts/integration.sh" "${repo}/Dockerfile" \
		"${repo}/.github/workflows/ci.yml" "${repo}/.github/workflows/release.yaml"
	printf '%s\n' "$repo"
}

# keep_original copies a case's repository to <case>/original, so the case can
# tell afterwards which files the run changed.
# Args: case directory.
# Returns 0 on success.
keep_original() {
	cp -R -- "$1/repo" "$1/original"
}

# tree_digest prints one checksum per file under a repository, so a case can
# compare the tree before and after a run.
# Args: repository path.
# Returns 0 and prints the checksums.
tree_digest() {
	(cd "$1" && find . -type f -exec cksum {} + | LC_ALL=C sort)
}

# ─── Running one case ──────────────────────────────────────────────────────

# run_subject runs the copied script under an empty environment whose PATH is
# CASE_PATH or the fakes and system tools. Fixtures are the FAKE_* variables
# the call site sets, or the defaults, and GH_TOKEN is CASE_TOKEN or the
# fixture token. A token violation fails the case.
# Args: case directory, repository, then the script's arguments.
# Returns the script's exit status.
run_subject() {
	local dir="$1" repo="$2" status=0 log now="${FAKE_NOW:-$NOW_EPOCH}" cutoff
	shift 2
	cutoff="$(jq -nr --argjson now "$now" '$now - 259200 | todate')"
	for log in handed times requests violations; do
		: >"${dir}/${log}.log"
	done
	printf '%s' "${CASE_TOKEN-$SECRET_TOKEN}" >"${dir}/secret"

	env -i HOME="$dir" TMPDIR="${TMPDIR:-/tmp}" PATH="${CASE_PATH:-${STUB_DIR}:${SYS_DIR}}" \
		GH_TOKEN="${CASE_TOKEN-$SECRET_TOKEN}" FAKE_LIB="$FAKE_LIB" FAKE_CUTOFF="$cutoff" FAKE_NOW="$now" \
		FAKE_DATE_FLAVOR="${FAKE_DATE_FLAVOR:-gnu}" ${CASE_TZ:+"TZ=$CASE_TZ"} \
		FAKE_GOLANG_TAGS="${FAKE_GOLANG_TAGS:-${DEFAULTS}/golang-tags.json}" \
		FAKE_ALPINE_TAGS="${FAKE_ALPINE_TAGS:-${DEFAULTS}/alpine-tags.json}" \
		FAKE_NODE_INDEX="${FAKE_NODE_INDEX:-${DEFAULTS}/node-index.json}" \
		FAKE_RELEASEAGE="${STUB_DIR}/releaseage" FAKE_SECRET_FILE="${dir}/secret" \
		FAKE_HANDED="${dir}/handed.log" FAKE_TIMES="${dir}/times.log" FAKE_REQUESTS="${dir}/requests.log" \
		FAKE_VIOLATIONS="${dir}/violations.log" \
		FAKE_FAIL="${FAKE_FAIL:-}" FAKE_SILENT_HOST="${FAKE_SILENT_HOST:-}" \
		FAKE_CHECK_CANNOT_FINISH="${FAKE_CHECK_CANNOT_FINISH:-}" FAKE_LOCK_ON_TAG="${FAKE_LOCK_ON_TAG:-}" \
		FAKE_BW_REPORT="${FAKE_BW_REPORT:-}" \
		FAKE_IMPORTS="${FAKE_IMPORTS:-${DEFAULTS}/imports.txt}" FAKE_UPDATES="${FAKE_UPDATES:-${DEFAULTS}/updates.txt}" \
		FAKE_GO_GRAPH="${FAKE_GO_GRAPH:-${DEFAULTS}/graph.txt}" FAKE_TIDY_ADDS="${FAKE_TIDY_ADDS:-${DEFAULTS}/none.txt}" \
		FAKE_YOUNG="${FAKE_YOUNG:-${DEFAULTS}/none.txt}" FAKE_NPM_UPDATES="${FAKE_NPM_UPDATES:-${DEFAULTS}/npm-updates.txt}" \
		FAKE_NPM_REGISTRY="${FAKE_NPM_REGISTRY:-${DEFAULTS}/npm-registry.txt}" \
		FAKE_BW_RELEASES="${FAKE_BW_RELEASES:-${DEFAULTS}/bw-releases.txt}" \
		FAKE_RELEASES="${FAKE_RELEASES:-${DEFAULTS}/releases}" FAKE_TAG_COMMITS="${FAKE_TAG_COMMITS:-${DEFAULTS}/tag-commits.txt}" \
		FAKE_BSR_HISTORY="${FAKE_BSR_HISTORY:-${DEFAULTS}/bsr-history.json}" FAKE_PG_TAGS="${FAKE_PG_TAGS:-${DEFAULTS}/pg-tags.json}" \
		${CASE_SHELL:+"$CASE_SHELL"} "${repo}/scripts/update-deps.sh" "$@" </dev/null >"${dir}/stdout" 2>"${dir}/stderr" || status=$?

	if [[ -s "${dir}/violations.log" ]]; then
		fail "${dir##*/}: $(paste -sd ';' "${dir}/violations.log")"
	fi
	return "$status"
}

# run_in_mode runs a case's repository live, or as a dry run when $2 is dry.
# Args: case directory, live or dry.
# Returns the script's exit status.
run_in_mode() {
	if [[ "$2" == dry ]]; then
		run_subject "$1" "$1/repo" --dry-run
	else
		run_subject "$1" "$1/repo"
	fi
}

# ─── Assertions ─────────────────────────────────────────────────────────────

# assert_contains fails the case unless the file holds the fixed string.
# Args: case name, file, expected string.
# Returns 0 always; records a failure through fail.
assert_contains() {
	local name="$1" file="$2" needle="$3"
	grep -qF -- "$needle" "$file" 2>/dev/null || fail "${name}: expected ${file##*/} to contain: ${needle}"
}

# assert_lacks fails the case when the file holds the fixed string.
# Args: case name, file, string that must be absent.
# Returns 0 always; records a failure through fail.
assert_lacks() {
	local name="$1" file="$2" needle="$3"
	if grep -qF -- "$needle" "$file" 2>/dev/null; then
		fail "${name}: ${file##*/} should not contain: ${needle}"
	fi
}

# assert_succeeded fails the case unless the run exited 0 with no error line.
# Args: case name, case directory, the run's exit status.
# Returns 0 always; records a failure through fail.
assert_succeeded() {
	local name="$1" dir="$2" status="$3"
	if [[ "$status" -ne 0 ]] || grep -q '^E: ' "${dir}/stderr"; then
		fail "${name}: the run should succeed, it exited ${status}: $(grep '^E: ' "${dir}/stderr" | head -n 3 | paste -sd ' ' - || true)"
	fi
}

# assert_stopped fails the case unless the run exited non-zero, or with the
# exact status when one is given.
# Args: case name, case directory, the run's exit status, and optionally the
#       status the run must exit with.
# Returns 0 always; records a failure through fail.
assert_stopped() {
	local name="$1" status="$3" want="${4:-}"
	if [[ -n "$want" ]]; then
		[[ "$status" -eq "$want" ]] || fail "${name}: the run exited ${status}, want ${want}"
	else
		[[ "$status" -ne 0 ]] || fail "${name}: the run should stop with a non-zero exit"
	fi
}

# assert_quiet fails the case when the run printed anything on stdout, which
# for a dry run that stopped means no part of a report escaped.
# Args: case name, case directory.
# Returns 0 always; records a failure through fail.
assert_quiet() {
	local name="$1" dir="$2"
	[[ ! -s "${dir}/stdout" ]] || fail "${name}: the run printed: $(head -n 3 "${dir}/stdout" | paste -sd ' ' -)"
}

# assert_tree_unchanged fails the case when a repository differs from a digest
# tree_digest took before the run.
# Args: case name, repository path, the earlier digest.
# Returns 0 always; records a failure through fail.
assert_tree_unchanged() {
	local name="$1" repo="$2" before="$3" after
	after="$(tree_digest "$repo")"
	[[ "$after" == "$before" ]] ||
		fail "${name}: the run changed the tree: $(diff <(printf '%s\n' "$before") <(printf '%s\n' "$after") | grep '^[<>]' | head -n 4 | paste -sd ' ' - || true)"
}

# assert_unchanged fails the case for each named file that differs from the
# copy keep_original made, a file absent from both counting as unchanged.
# Args: case name, case directory, then repository-relative paths.
# Returns 0 always; records a failure through fail.
assert_unchanged() {
	local name="$1" dir="$2" file
	shift 2
	for file in "$@"; do
		if [[ -e "${dir}/original/${file}" || -e "${dir}/repo/${file}" ]]; then
			cmp -s -- "${dir}/original/${file}" "${dir}/repo/${file}" 2>/dev/null || fail "${name}: ${file} changed"
		fi
	done
}

# assert_changed fails the case for each named file that still matches the
# copy keep_original made.
# Args: case name, case directory, then repository-relative paths.
# Returns 0 always; records a failure through fail.
assert_changed() {
	local name="$1" dir="$2" file
	shift 2
	for file in "$@"; do
		if cmp -s -- "${dir}/original/${file}" "${dir}/repo/${file}" 2>/dev/null; then
			fail "${name}: ${file} did not change"
		fi
	done
}

# assert_logged fails the case unless one stderr line other than an error,
# the script's own or a helper's, holds every given string.
# Args: case name, case directory, then the strings.
# Returns 0 always; records a failure through fail.
assert_logged() {
	local name="$1" dir="$2" line text
	shift 2
	while IFS= read -r line; do
		for text in "$@"; do
			[[ "$line" == *"$text"* ]] || continue 2
		done
		return 0
	done < <(grep -v '^E: ' "${dir}/stderr" || true)
	fail "${name}: no log line names all of: $*"
}

# assert_error_names fails the case unless an error line on stderr holds the
# string.
# Args: case name, case directory, the string.
# Returns 0 always; records a failure through fail.
assert_error_names() {
	local name="$1" dir="$2" text="$3"
	grep -qF -- "$text" < <(grep '^E: ' "${dir}/stderr" || true) || fail "${name}: no error line names: ${text}"
}

# assert_requires fails the case unless go.mod requires the module at the
# version.
# Args: case name, repository path, module path, version.
# Returns 0 always; records a failure through fail.
assert_requires() {
	local name="$1" repo="$2" path="$3" want="$4" got
	got="$(go_requirements "${repo}/go.mod" | awk -v path="$path" '$1 == path { print $2 }')"
	[[ "$got" == "$want" ]] || fail "${name}: go.mod requires ${path} ${got:-nowhere}, want ${want}"
}

# assert_json fails the case unless a jq filter over the file prints the
# expected compact JSON.
# Args: case name, file, filter, expected JSON.
# Returns 0 always; records a failure through fail.
assert_json() {
	local name="$1" file="$2" filter="$3" want="$4" got
	got="$(jq -c "$filter" "$file" 2>/dev/null || true)"
	[[ "$got" == "$want" ]] || fail "${name}: ${file##*/} ${filter} is ${got:-missing}, want ${want}"
}

# assert_mode fails the case for each file whose permission bits are not the
# given octal mode.
# Args: case name, mode, then file paths.
# Returns 0 always; records a failure through fail.
assert_mode() {
	local name="$1" mode="$2" file
	shift 2
	for file in "$@"; do
		[[ -n "$(find "$file" -type f -perm "$mode" -print)" ]] || fail "${name}: ${file##*/} is not mode ${mode}"
	done
}

# assert_reported fails the case unless the dry run's report has a line that
# starts with the given fields.
# Args: case name, case directory, then the leading fields.
# Returns 0 always; records a failure through fail.
assert_reported() {
	local name="$1" dir="$2" prefix
	shift 2
	prefix="$(printf '%s\t' "$@")"
	awk -v prefix="$prefix" 'index($0 "\t", prefix) == 1 { found = 1 } END { exit !found }' "${dir}/stdout" ||
		fail "${name}: the report has no line starting: $*"
}

# assert_not_reported fails the case when the dry run's report has a line
# that starts with the given fields.
# Args: case name, case directory, then the leading fields.
# Returns 0 always; records a failure through fail.
assert_not_reported() {
	local name="$1" dir="$2" prefix
	shift 2
	prefix="$(printf '%s\t' "$@")"
	if awk -v prefix="$prefix" 'index($0 "\t", prefix) == 1 { found = 1 } END { exit !found }' "${dir}/stdout"; then
		fail "${name}: the report should have no line starting: $*"
	fi
}

# assert_not_handed fails the case when any of the tools was handed anything.
# Args: case name, case directory, then tool names.
# Returns 0 always; records a failure through fail.
assert_not_handed() {
	local name="$1" dir="$2" tool
	shift 2
	for tool in "$@"; do
		if grep -q "^${tool} " "${dir}/handed.log"; then
			fail "${name}: ${tool} should not have been run"
		fi
	done
}

# ─── Both modes, every pin ──────────────────────────────────────────────────

# case_live_run_moves_every_pin: a live run moves every kind of pin to the
# newest version the rule allows, sets the held modules to what their
# requirers need, keeps each rewritten file's mode, hands the token to GitHub
# and bwpin, and prints git status.
# Returns 0 always.
case_live_run_moves_every_pin() {
	local name="live_run_moves_every_pin" dir repo status=0
	dir="$(new_case "$name")"
	repo="$(make_repo "$dir")"
	run_subject "$dir" "$repo" || status=$?
	assert_succeeded "$name" "$dir" "$status"

	assert_requires "$name" "$repo" github.com/bufbuild/buf v1.74.0
	assert_requires "$name" "$repo" golang.org/x/mod v0.42.0
	assert_requires "$name" "$repo" golang.org/x/tools v0.31.0
	assert_requires "$name" "$repo" modernc.org/sqlite v1.60.1
	assert_requires "$name" "$repo" modernc.org/libc v1.77.1
	assert_requires "$name" "$repo" go.lsp.dev/jsonrpc2 v0.10.0
	assert_requires "$name" "$repo" go.lsp.dev/protocol v0.12.0
	assert_contains "$name" "${repo}/go.mod" "go 1.27.4"

	assert_contains "$name" "${repo}/buf.yaml" "buf.build/googleapis/googleapis:${BSR_OLD_ENOUGH} # gitleaks:allow"
	assert_contains "$name" "${repo}/buf.lock" "commit: ${BSR_OLD_ENOUGH}"
	assert_contains "$name" "${repo}/gen/proto.txt" "generated from ${BSR_OLD_ENOUGH}"

	assert_json "$name" "${repo}/web/package.json" .dependencies '{"react":"19.3.1","typescript":"6.0.3","zod":"4.1.0"}'
	assert_json "$name" "${repo}/web/package-lock.json" .packages.lodash '"4.17.22"'

	local ci="${repo}/.github/workflows/ci.yml" rel="${repo}/.github/workflows/release.yaml"
	assert_contains "$name" "$ci" "      - uses: actions/checkout@${CHECKOUT_COMMIT} # v7.0.1"
	assert_contains "$name" "$ci" "        uses: actions/setup-go@${SETUP_GO_NEXT} # v7.2.0"
	assert_contains "$name" "$ci" "        uses: golangci/golangci-lint-action@${LINT_ACTION_COMMIT} # v9.3.0"
	assert_contains "$name" "$ci" "          version: v2.15.0"
	assert_contains "$name" "$rel" "      - uses: actions/setup-go@${SETUP_GO_NEXT} # v7.2.0"
	assert_contains "$name" "$rel" "      - uses: actions/upload-artifact@${UPLOAD_NEXT} # v4.1.0"

	assert_contains "$name" "${repo}/Makefile" "GOLANGCI_LINT_VERSION := v2.15.0"
	assert_contains "$name" "${repo}/Makefile" "GOSEC_VERSION := v2.30.0"
	assert_contains "$name" "${repo}/scripts/integration.sh" "\"postgres:18-alpine@${PG18}\""
	assert_contains "$name" "${repo}/internal/cli/bwpin_gen.go" 'bwVersion = "2026.10.0"'
	assert_contains "$name" "$ci" "          node-version: 26.13.0"
	assert_logged "$name" "$dir" 26.14.0
	assert_logged "$name" "$dir" 26.13.1
	assert_contains "$name" "${repo}/scripts/update-deps.sh" 'readonly NCU_VERSION="23.2.0"'
	assert_logged "$name" "$dir" npm-check-updates 23.3.0
	[[ -x "${repo}/scripts/update-deps.sh" ]] || fail "${name}: the rewritten script is no longer executable"
	assert_contains "$name" "${repo}/Dockerfile" "FROM golang:1.27.4-alpine@${GOLANG_1274} AS builder"
	assert_contains "$name" "${repo}/Dockerfile" "FROM alpine:3.24.4@${ALPINE_3244}"
	assert_logged "$name" "$dir" alpine:3.25.0
	assert_mode "$name" 644 "$ci" "$rel" "${repo}/Makefile" "${repo}/buf.yaml" "${repo}/scripts/integration.sh" \
		"${repo}/Dockerfile"

	assert_contains "$name" "${dir}/stdout" " M fake-git-status"
}

# case_dry_run_reports_every_pin: a dry run prints every pending move, one
# sorted line of five tab-separated fields each, leaves the tree as it was,
# runs no npm and no fetched tool, and still hands the token to GitHub and
# bwpin for their reads.
# Returns 0 always.
case_dry_run_reports_every_pin() {
	local name="dry_run_reports_every_pin" dir repo before status=0
	dir="$(new_case "$name")"
	repo="$(make_repo "$dir")"
	before="$(tree_digest "$repo")"
	run_subject "$dir" "$repo" --dry-run || status=$?
	assert_succeeded "$name" "$dir" "$status"

	tr ' ' '\t' >"${dir}/expected" <<REPORT
action actions/setup-go v7.1.0 v7.2.0 2026-11-10T00:00:00Z
action actions/upload-artifact v4.0.0 v4.1.0 2026-11-01T00:00:00Z
bitwarden bw 2026.8.0 2026.10.0 2026-11-01T00:00:00Z
buf buf.build/googleapis/googleapis ${BSR_CURRENT} ${BSR_OLD_ENOUGH} 2026-11-15T10:00:00Z
go github.com/bufbuild/buf v1.73.0 v1.74.0 2026-10-14T16:49:57Z
go golang.org/x/mod v0.41.0 v0.42.0 2026-11-01T00:00:00Z
go golang.org/x/tools v0.30.0 v0.31.0 2026-11-02T00:00:00Z
go-toolchain go 1.27.2 1.27.4 2026-11-10T00:00:00Z
image alpine 3.24.3@${ALPINE_3243} 3.24.4@${ALPINE_3244} 2026-11-10T00:00:00Z
image golang 1.27.2-alpine@${GOLANG_1272} 1.27.4-alpine@${GOLANG_1274} 2026-11-16T07:23:45Z
image postgres 17-alpine@${PG17} 18-alpine@${PG18} 2026-11-15T10:00:00Z
linter github.com/golangci/golangci-lint/v2 v2.14.0 v2.15.0 2026-10-16T10:51:54Z
linter github.com/securego/gosec/v2 v2.29.0 v2.30.0 2026-10-23T09:07:23Z
node node 24.11.1 26.13.0 2026-11-01T00:00:00Z
npm npm-check-updates 23.1.1 23.2.0 2026-11-05T00:00:00Z
npm react 19.3.0 19.3.1 2026-11-01T00:00:00Z
REPORT
	cmp -s -- "${dir}/expected" "${dir}/stdout" ||
		fail "${name}: the report differs from the expected lines: $(diff -- "${dir}/expected" "${dir}/stdout" | paste -sd ' ' - || true)"

	assert_tree_unchanged "$name" "$repo" "$before"
	assert_not_handed "$name" "$dir" npm npx
}

# case_dry_run_nothing_pending: with every pin current, a dry run exits 0 and
# prints nothing on stdout, which is what a scheduled check treats as clean.
# Returns 0 always.
case_dry_run_nothing_pending() {
	local name="dry_run_nothing_pending" dir repo releases status=0
	dir="$(new_case "$name")"
	repo="$(make_repo "$dir")"
	sed -i.orig 's|^require github.com/bufbuild/buf v1.73.0$|require github.com/bufbuild/buf v1.74.0|' "${repo}/go.mod"
	rm -f -- "${repo}/go.mod.orig"
	releases="$(copy_default_releases "$dir")"
	write_releases "$releases" actions/setup-go "$(release v7.3.0 2026-11-21T00:00:00Z)" "$(release v7.1.0 2026-11-01T00:00:00Z)"
	write_releases "$releases" actions/upload-artifact "$(release v4.0.0 2026-06-01T00:00:00Z)"
	write_history "$dir" "${BSR_YOUNG} 2026-11-21T10:00:00Z" "${BSR_CURRENT} 2026-04-14T19:22:39Z" >/dev/null
	write_pg_tags "$dir" "18-alpine ${PG18} 2026-11-21T00:00:00Z" "17-alpine ${PG17} 2026-11-01T00:00:00Z" >/dev/null
	printf '%s\n' "2026.11.0 2026-11-21T00:00:00Z" >"${dir}/bw-releases.txt"
	printf '%s\n' "zod 4.2.0 2026-11-21T00:00:00Z" >"${dir}/npm-updates.txt"
	printf '%s\n' "github.com/bufbuild/buf v1.75.0 2026-11-01T00:00:00Z" >"${dir}/updates.txt"
	write_node_index "$dir" "v24.11.1 Krypton 2026-10-01" >/dev/null
	write_hub_tags "${dir}/alpine-tags.json" "3.25.0 ${ALPINE_3250} 2026-11-21T06:00:00Z" \
		"3.24.3 ${ALPINE_3243} 2026-10-01T00:00:00Z" >/dev/null

	FAKE_UPDATES="${dir}/updates.txt" FAKE_RELEASES="$releases" FAKE_BSR_HISTORY="${dir}/bsr-history.json" \
		FAKE_PG_TAGS="${dir}/pg-tags.json" FAKE_BW_RELEASES="${dir}/bw-releases.txt" \
		FAKE_NODE_INDEX="${dir}/node-index.json" FAKE_ALPINE_TAGS="${dir}/alpine-tags.json" \
		FAKE_NPM_UPDATES="${dir}/npm-updates.txt" run_subject "$dir" "$repo" --dry-run || status=$?

	assert_succeeded "$name" "$dir" "$status"
	assert_quiet "$name" "$dir"
}

# case_every_hold_logged_in_both_modes: each hold the script keeps, buf at its
# held version, libc and the go.lsp.dev modules at what their requirers need,
# and the held npm package, is logged in a live run and in a dry run alike.
# Returns 0 always.
case_every_hold_logged_in_both_modes() {
	local name="every_hold_logged" mode dir status
	for mode in live dry; do
		dir="$(new_case "${name}_${mode}")"
		make_repo "$dir" >/dev/null
		status=0
		run_in_mode "$dir" "$mode" || status=$?

		assert_succeeded "${name} (${mode})" "$dir" "$status"
		assert_logged "${name} (${mode})" "$dir" github.com/bufbuild/buf v1.74.0
		assert_logged "${name} (${mode})" "$dir" modernc.org/libc
		assert_logged "${name} (${mode})" "$dir" go.lsp.dev
		assert_logged "${name} (${mode})" "$dir" typescript
	done
}

# case_no_token_sends_no_authorization: without GH_TOKEN, no request carries an
# authorization and bwpin gets no token, in either mode.
# Returns 0 always.
case_no_token_sends_no_authorization() {
	local name="no_token_sends_no_authorization" mode dir status
	for mode in live dry; do
		dir="$(new_case "${name}_${mode}")"
		make_repo "$dir" >/dev/null
		status=0
		CASE_TOKEN="" run_in_mode "$dir" "$mode" || status=$?

		assert_succeeded "${name} (${mode})" "$dir" "$status"
	done
}

# ─── Arguments and tools ──────────────────────────────────────────────

# case_bad_arguments_stop: anything but no argument or one --dry-run exits 1
# before it hands anything to any tool or writes anything.
# Returns 0 always.
case_bad_arguments_stop() {
	local name="bad_arguments_stop" args index=0 dir repo before status
	local -a argv
	for args in "--dry" "-n" "live" "--dry-run --dry-run" "--dry-run extra"; do
		index=$((index + 1))
		read -ra argv <<<"$args"
		dir="$(new_case "${name}_${index}")"
		repo="$(make_repo "$dir")"
		before="$(tree_digest "$repo")"
		status=0
		run_subject "$dir" "$repo" "${argv[@]}" || status=$?

		assert_stopped "${name} (${args})" "$dir" "$status" 1
		assert_quiet "${name} (${args})" "$dir"
		assert_tree_unchanged "${name} (${args})" "$repo" "$before"
		[[ ! -s "${dir}/handed.log" ]] || fail "${name} (${args}): a tool was run: $(head -n 1 "${dir}/handed.log")"
	done
}

# path_without links every fake and system tool except one into a directory,
# for a PATH that lacks that tool, and prints the directory.
# Args: case directory, tool to leave out.
# Returns 0 on success.
path_without() {
	local dir="$1/bin" tool="$2" path
	mkdir -p -- "$dir"
	for path in "$STUB_DIR"/* "$SYS_DIR"/*; do
		if [[ "${path##*/}" != "$tool" ]]; then
			ln -s -- "$path" "${dir}/${path##*/}"
		fi
	done
	printf '%s\n' "$dir"
}

# case_missing_tool_stops: a run whose PATH lacks a tool its mode needs exits 1
# before it hands anything to any tool or writes anything.
# Returns 0 always.
case_missing_tool_stops() {
	local name="missing_tool_stops" row mode tool dir repo before bin status
	for row in "live npm" "live git" "dry curl" "dry jq" "dry date"; do
		read -r mode tool <<<"$row"
		dir="$(new_case "${name}_${tool}_${mode}")"
		repo="$(make_repo "$dir")"
		before="$(tree_digest "$repo")"
		bin="$(path_without "$dir" "$tool")"
		status=0
		CASE_PATH="$bin" run_in_mode "$dir" "$mode" || status=$?

		assert_stopped "${name} (${row})" "$dir" "$status" 1
		assert_quiet "${name} (${row})" "$dir"
		assert_tree_unchanged "${name} (${row})" "$repo" "$before"
		[[ ! -s "${dir}/handed.log" ]] || fail "${name} (${row}): a tool was run: $(head -n 1 "${dir}/handed.log")"
	done
}

# ─── The Go step ────────────────────────────────────────────────────────────

# case_young_module_from_tidy_stops: a version the check refuses that only go
# mod tidy adds stops the run, puts go.mod and go.sum back, and leaves every
# later pin alone.
# Returns 0 always.
case_young_module_from_tidy_stops() {
	local name="young_module_from_tidy_stops" dir repo before status=0
	dir="$(new_case "$name")"
	repo="$(make_repo "$dir")"
	printf '%s\n' "example.com/young v1.0.0" >"${dir}/young.txt"
	before="$(tree_digest "$repo")"
	FAKE_TIDY_ADDS="${dir}/young.txt" FAKE_YOUNG="${dir}/young.txt" run_subject "$dir" "$repo" || status=$?

	assert_stopped "$name" "$dir" "$status"
	assert_tree_unchanged "$name" "$repo" "$before"
}

# case_go_step_stops_restore_go_files: a module check that cannot finish, and
# a held module whose requirer no longer requires it, each stop the run with
# go.mod and go.sum put back and nothing later moved.
# Returns 0 always.
case_go_step_stops_restore_go_files() {
	local name="go_step_stops_restore_go_files" dir repo before status=0
	dir="$(new_case "${name}_check")"
	repo="$(make_repo "$dir")"
	before="$(tree_digest "$repo")"
	FAKE_CHECK_CANNOT_FINISH=1 run_subject "$dir" "$repo" || status=$?
	assert_stopped "${name} (check cannot finish)" "$dir" "$status"
	assert_tree_unchanged "${name} (check cannot finish)" "$repo" "$before"

	dir="$(new_case "${name}_stale_hold")"
	repo="$(make_repo "$dir")"
	grep -v '^modernc.org/sqlite@v1.60.1 ' "${DEFAULTS}/graph.txt" >"${dir}/graph.txt"
	before="$(tree_digest "$repo")"
	status=0
	FAKE_GO_GRAPH="${dir}/graph.txt" run_subject "$dir" "$repo" || status=$?
	assert_stopped "${name} (stale hold)" "$dir" "$status"
	assert_tree_unchanged "${name} (stale hold)" "$repo" "$before"
}

# case_go_plan_stops: in both modes, a buf hold at a version buf no longer
# lists, a hold on a buf nothing builds, and a Makefile with no gosec pin each
# stop the run before it moves or reports anything.
# Returns 0 always.
case_go_plan_stops() {
	local name="go_plan_stops" mode dir repo before status
	for mode in live dry; do
		dir="$(new_case "${name}_hold_gone_${mode}")"
		repo="$(make_repo "$dir")"
		grep -v '^github.com/bufbuild/buf v1.74.0 ' "${DEFAULTS}/updates.txt" >"${dir}/updates.txt"
		before="$(tree_digest "$repo")"
		status=0
		FAKE_UPDATES="${dir}/updates.txt" run_in_mode "$dir" "$mode" || status=$?
		check_stopped_untouched "${name} (hold gone, ${mode})" "$dir" "$status" "$before"

		dir="$(new_case "${name}_nothing_builds_buf_${mode}")"
		repo="$(make_repo "$dir")"
		grep -v '^github.com/bufbuild/buf$' "${DEFAULTS}/imports.txt" >"${dir}/imports.txt"
		before="$(tree_digest "$repo")"
		status=0
		FAKE_IMPORTS="${dir}/imports.txt" run_in_mode "$dir" "$mode" || status=$?
		check_stopped_untouched "${name} (nothing builds buf, ${mode})" "$dir" "$status" "$before"

		dir="$(new_case "${name}_no_gosec_pin_${mode}")"
		repo="$(make_repo "$dir")"
		printf 'TOOLS_DIR := bin/tools\nGOLANGCI_LINT_VERSION := v2.14.0\n' >"${repo}/Makefile"
		before="$(tree_digest "$repo")"
		status=0
		run_in_mode "$dir" "$mode" || status=$?
		check_stopped_untouched "${name} (no gosec pin, ${mode})" "$dir" "$status" "$before"
	done
}

# check_stopped_untouched holds a run to having stopped with nothing printed
# and nothing in the tree changed.
# Args: label, case directory, the run's exit status, the earlier digest.
# Returns 0 always; records a failure through fail.
check_stopped_untouched() {
	local label="$1" dir="$2" status="$3" before="$4"
	assert_stopped "$label" "$dir" "$status"
	assert_quiet "$label" "$dir"
	assert_tree_unchanged "$label" "${dir}/repo" "$before"
}

# ─── Outside steps that fail ────────────────────────────────────────────────

# case_live_outside_step_failures: each outside step a live run depends on,
# made to fail, stops the run. The steps before it stay applied, a Go step
# failure puts go.mod and go.sum back, and nothing after it moves. Each row
# is `<glob of the failing call>|<files that changed>|<files left alone>`.
# Returns 0 always.
case_live_outside_step_failures() {
	local name="live_outside_step_failures" pattern changed unchanged index=0 dir status
	local -a changed_files unchanged_files
	while IFS='|' read -r pattern changed unchanged; do
		index=$((index + 1))
		dir="$(new_case "${name}_${index}")"
		make_repo "$dir" >/dev/null
		keep_original "$dir"
		status=0
		FAKE_FAIL="$pattern" run_subject "$dir" "${dir}/repo" || status=$?

		read -ra changed_files <<<"$changed"
		read -ra unchanged_files <<<"$unchanged"
		assert_stopped "${name} (${pattern})" "$dir" "$status"
		assert_changed "${name} (${pattern})" "$dir" ${changed_files[@]+"${changed_files[@]}"}
		assert_unchanged "${name} (${pattern})" "$dir" "${unchanged_files[@]}"
	done <<ROWS
releaseage plan *||go.mod go.sum buf.yaml
go get github.com/bufbuild/buf@*||go.mod go.sum buf.yaml
go get go@*||go.mod go.sum buf.yaml
go mod tidy||go.mod go.sum buf.yaml
curl *buf.build*|go.mod|buf.yaml web/package.json
go tool buf dep update|go.mod buf.yaml|buf.lock web/package.json
make proto|buf.lock|gen/proto.txt web/package.json
npx *|buf.yaml|web/package.json .github/workflows/ci.yml
npm install*|web/package.json|web/package-lock.json .github/workflows/ci.yml
npm update*|web/package-lock.json|.github/workflows/ci.yml
curl *api.github.com/repos/actions/setup-go/releases*|web/package.json|.github/workflows/ci.yml Makefile
curl *api.github.com/repos/actions/setup-go/commits/*|web/package.json|.github/workflows/ci.yml .github/workflows/release.yaml Makefile
curl *hub.docker.com/v2/repositories/library/postgres*|Makefile|scripts/integration.sh
releaseage npm *|web/package.json|scripts/update-deps.sh .github/workflows/release.yaml
curl *nodejs.org*|.github/workflows/release.yaml|Makefile
curl *api.github.com/repos/nodejs/node/releases*|.github/workflows/release.yaml|Makefile
curl *hub.docker.com/v2/repositories/library/golang*||go.mod go.sum buf.yaml scripts/integration.sh Dockerfile
curl *library/alpine*|Dockerfile|internal/cli/bwpin_gen.go
bwpin run ./tools/bwpin -cutoff ${CUTOFF}|scripts/integration.sh|internal/cli/bwpin_gen.go
ROWS
}

# case_dry_outside_step_failures: each outside read a dry run depends on, made
# to fail, stops it with nothing printed and nothing in the tree changed.
# Returns 0 always.
case_dry_outside_step_failures() {
	local name="dry_outside_step_failures" pattern index=0 dir repo before status
	while IFS= read -r pattern; do
		index=$((index + 1))
		dir="$(new_case "${name}_${index}")"
		repo="$(make_repo "$dir")"
		before="$(tree_digest "$repo")"
		status=0
		FAKE_FAIL="$pattern" run_subject "$dir" "$repo" --dry-run || status=$?
		check_stopped_untouched "${name} (${pattern})" "$dir" "$status" "$before"
	done <<ROWS
releaseage plan *
curl *buf.build*
releaseage npm *
curl *api.github.com/repos/actions/setup-go/releases*
curl *hub.docker.com/v2/repositories/library/postgres*
curl *nodejs.org*
curl *api.github.com/repos/nodejs/node/releases*
curl *hub.docker.com/v2/repositories/library/golang*
curl *library/alpine*
bwpin run ./tools/bwpin -cutoff ${CUTOFF} -dry-run
ROWS
}

# case_silent_host_stops: a host that never answers stops either mode once
# curl's time limit runs out, with an error that names the host and the
# timeout status, and a dry run prints nothing. Each row is `<mode> <host>`.
# Returns 0 always.
case_silent_host_stops() {
	local name="silent_host_stops" mode host index=0 dir repo before status
	while read -r mode host; do
		index=$((index + 1))
		dir="$(new_case "${name}_${index}")"
		repo="$(make_repo "$dir")"
		before="$(tree_digest "$repo")"
		status=0
		FAKE_SILENT_HOST="$host" run_in_mode "$dir" "$mode" || status=$?
		assert_stopped "${name} (${mode} ${host})" "$dir" "$status"
		assert_error_names "${name} (${mode} ${host})" "$dir" "$host"
		assert_error_names "${name} (${mode} ${host})" "$dir" "curl exit 28"
		if [[ "$mode" == dry ]]; then
			check_stopped_untouched "${name} (${mode} ${host})" "$dir" "$status" "$before"
		fi
	done <<ROWS
dry buf.build
dry api.github.com
dry nodejs.org
dry hub.docker.com
live api.github.com
ROWS
}

# case_go_line_hold_read_failure_stops: when Docker Hub never answers the read
# that decides whether the go line can move, either mode stops at that read
# with an error naming the host. The go line is not held on it, no later step
# sends a request, the tree is left as it was, and nothing is printed.
# Returns 0 always.
case_go_line_hold_read_failure_stops() {
	local name="go_line_hold_read_failure_stops" mode dir repo before status hub_reads
	for mode in live dry; do
		dir="$(new_case "${name}_${mode}")"
		repo="$(make_repo "$dir")"
		before="$(tree_digest "$repo")"
		status=0
		FAKE_SILENT_HOST=hub.docker.com run_in_mode "$dir" "$mode" || status=$?

		check_stopped_untouched "${name} (${mode})" "$dir" "$status" "$before"
		assert_error_names "${name} (${mode})" "$dir" "hub.docker.com did not answer within the time limit, curl exit 28"
		assert_lacks "${name} (${mode})" "${dir}/stderr" "held the go line"
		assert_lacks "${name} (${mode})" "${dir}/requests.log" "buf.build"
		hub_reads="$(grep -c 'hub.docker.com' "${dir}/requests.log" || true)"
		[[ "$hub_reads" -eq 1 ]] || fail "${name} (${mode}): Docker Hub got ${hub_reads} requests, want 1"
		assert_contains "${name} (${mode})" "${dir}/requests.log" "library/golang/tags?page_size=100&name=1.27.4-alpine"
	done
}

# case_builder_step_read_failure_stops: with no go line move, the plan needs no
# Docker Hub read, so the first one is the builder step's own. When it fails,
# the live run stops there, the steps before it stay applied, and the
# Dockerfile is left as it was.
# Returns 0 always.
case_builder_step_read_failure_stops() {
	local name="builder_step_read_failure_stops" dir repo status=0
	dir="$(new_case "$name")"
	repo="$(make_repo "$dir")"
	keep_original "$dir"
	grep -v '^go ' "${DEFAULTS}/updates.txt" >"${dir}/updates.txt"
	FAKE_UPDATES="${dir}/updates.txt" FAKE_FAIL="curl *hub.docker.com/v2/repositories/library/golang*" \
		run_subject "$dir" "$repo" || status=$?

	assert_stopped "$name" "$dir" "$status"
	assert_error_names "$name" "$dir" "the request to hub.docker.com failed"
	assert_changed "$name" "$dir" scripts/integration.sh
	assert_unchanged "$name" "$dir" Dockerfile
}

# ─── Linters ────────────────────────────────────────────────────────────────

# case_linter_pin_drift_stops: a ci.yml that asks golangci-lint-action for
# another version than the Makefile pins stops either mode before either pin
# moves, and a dry run prints nothing.
# Returns 0 always.
case_linter_pin_drift_stops() {
	local name="linter_pin_drift_stops" mode dir repo status
	for mode in live dry; do
		dir="$(new_case "${name}_${mode}")"
		repo="$(make_repo "$dir")"
		printf '%s\n' "${STANDARD_WORKFLOW/version: v2.14.0/version: latest}" >"${repo}/.github/workflows/ci.yml"
		status=0
		run_in_mode "$dir" "$mode" || status=$?

		assert_stopped "${name} (${mode})" "$dir" "$status"
		assert_quiet "${name} (${mode})" "$dir"
		assert_contains "${name} (${mode})" "${repo}/Makefile" "GOLANGCI_LINT_VERSION := v2.14.0"
		assert_contains "${name} (${mode})" "${repo}/.github/workflows/ci.yml" "version: latest"
	done
}

# ─── Actions ────────────────────────────────────────────────────────────────

# case_held_action_releases_logged: a newer checkout release with no publish
# date, one not marked immutable, and one with no immutable field at all are
# each held in both modes, and the hold is logged.
# Returns 0 always.
case_held_action_releases_logged() {
	local name="held_action_releases" kind mode dir releases status published
	for kind in undated mutable no-immutable; do
		published="2026-11-01T00:00:00Z"
		[[ "$kind" != undated ]] || published=""
		for mode in live dry; do
			dir="$(new_case "${name}_${kind}_${mode}")"
			make_repo "$dir" >/dev/null
			releases="$(copy_default_releases "$dir")"
			write_releases "$releases" actions/checkout "$(release v7.1.0 "$published" "$kind")" "$(release v7.0.1 2026-07-20T15:10:05Z)"
			status=0
			FAKE_RELEASES="$releases" run_in_mode "$dir" "$mode" || status=$?
			check_action_held "${name} (${kind}, ${mode})" "$dir" "$mode" "$status"
		done
	done
}

# check_action_held holds a run to having kept actions/checkout at v7.0.1 and
# logged the v7.1.0 it held back.
# Args: label, case directory, live or dry, the run's exit status.
# Returns 0 always; records a failure through fail.
check_action_held() {
	local label="$1" dir="$2" mode="$3" status="$4"
	assert_succeeded "$label" "$dir" "$status"
	assert_logged "$label" "$dir" actions/checkout v7.1.0
	if [[ "$mode" == dry ]]; then
		assert_not_reported "$label" "$dir" action actions/checkout
	else
		assert_contains "$label" "${dir}/repo/.github/workflows/ci.yml" "actions/checkout@${CHECKOUT_COMMIT} # v7.0.1"
	fi
}

# case_releases_at_the_cutoff_are_young: an action release and a registry
# commit dated exactly at the cutoff are too young in both modes.
# Returns 0 always.
case_releases_at_the_cutoff_are_young() {
	local name="releases_at_the_cutoff_are_young" mode dir repo releases status
	for mode in live dry; do
		dir="$(new_case "${name}_${mode}")"
		repo="$(make_repo "$dir")"
		releases="$(copy_default_releases "$dir")"
		write_releases "$releases" actions/setup-go "$(release v7.2.0 "$CUTOFF")" "$(release v7.1.0 2026-11-01T00:00:00Z)"
		write_history "$dir" "${BSR_YOUNG} 2026-11-20T00:00:00.000Z" "${BSR_CURRENT} 2026-04-14T19:22:39Z" >/dev/null
		status=0
		FAKE_RELEASES="$releases" FAKE_BSR_HISTORY="${dir}/bsr-history.json" run_in_mode "$dir" "$mode" || status=$?

		assert_succeeded "${name} (${mode})" "$dir" "$status"
		if [[ "$mode" == dry ]]; then
			assert_not_reported "${name} (${mode})" "$dir" action actions/setup-go
			assert_not_reported "${name} (${mode})" "$dir" buf
		else
			assert_contains "${name} (${mode})" "${repo}/.github/workflows/ci.yml" "actions/setup-go@${SETUP_GO_COMMIT} # v7.1.0"
			assert_contains "${name} (${mode})" "${repo}/buf.yaml" "buf.build/googleapis/googleapis:${BSR_CURRENT}"
		fi
	done
}

# case_action_versions_compare_as_numbers: v7.10.0 is newer than v7.9.0, so
# both modes move setup-go to v7.10.0 and its commit.
# Returns 0 always.
case_action_versions_compare_as_numbers() {
	local name="action_versions_compare_as_numbers" mode dir repo releases status
	for mode in live dry; do
		dir="$(new_case "${name}_${mode}")"
		repo="$(make_repo "$dir")"
		releases="$(copy_default_releases "$dir")"
		write_releases "$releases" actions/setup-go "$(release v7.9.0 2026-11-06T00:00:00Z)" \
			"$(release v7.10.0 2026-11-05T00:00:00Z)" "$(release v7.1.0 2026-11-01T00:00:00Z)"
		printf '%s\n' "actions/setup-go v7.9.0 ${SETUP_GO_NINTH}" "actions/setup-go v7.10.0 ${SETUP_GO_TENTH}" \
			"actions/upload-artifact v4.1.0 ${UPLOAD_NEXT}" >"${dir}/tag-commits.txt"
		status=0
		FAKE_RELEASES="$releases" FAKE_TAG_COMMITS="${dir}/tag-commits.txt" run_in_mode "$dir" "$mode" || status=$?

		assert_succeeded "${name} (${mode})" "$dir" "$status"
		if [[ "$mode" == dry ]]; then
			assert_reported "${name} (${mode})" "$dir" action actions/setup-go v7.1.0 v7.10.0
		else
			assert_contains "${name} (${mode})" "${repo}/.github/workflows/ci.yml" "actions/setup-go@${SETUP_GO_TENTH} # v7.10.0"
		fi
	done
}

# case_action_tag_not_a_commit_stops: a tag that resolves to sed syntax, or to
# 39 hex digits, stops the live run and leaves every workflow file as it was.
# Returns 0 always.
case_action_tag_not_a_commit_stops() {
	local name="action_tag_not_a_commit_stops" answer index=0 dir status
	for answer in 'abc|s|x|evil|e' "${SETUP_GO_NEXT:1}"; do
		index=$((index + 1))
		dir="$(new_case "${name}_${index}")"
		make_repo "$dir" >/dev/null
		keep_original "$dir"
		printf '%s\n' "actions/setup-go v7.2.0 ${answer}" "actions/upload-artifact v4.1.0 ${UPLOAD_NEXT}" >"${dir}/tag-commits.txt"
		status=0
		FAKE_TAG_COMMITS="${dir}/tag-commits.txt" run_subject "$dir" "${dir}/repo" || status=$?

		assert_stopped "${name} (${answer})" "$dir" "$status"
		assert_unchanged "${name} (${answer})" "$dir" .github/workflows/ci.yml .github/workflows/release.yaml
	done
}

# case_action_pin_survives_rewrite_stops: one commit under two version comments
# cannot be moved in one rewrite, so the live run stops instead of leaving the
# old commit in place.
# Returns 0 always.
case_action_pin_survives_rewrite_stops() {
	local name="action_pin_survives_rewrite_stops" dir repo status=0
	dir="$(new_case "$name")"
	repo="$(make_repo "$dir")"
	printf '%s\n      - uses: actions/setup-go@%s # v7.0.0\n' "$STANDARD_WORKFLOW" "$SETUP_GO_COMMIT" >"${repo}/.github/workflows/ci.yml"
	run_subject "$dir" "$repo" || status=$?

	assert_stopped "$name" "$dir" "$status"
}

# case_action_not_pinned_stops: an action named by a tag, by a short commit,
# or by a tag in a .yaml workflow stops either mode at the scan, before the
# linters or postgres move and before any report line is printed.
# Returns 0 always.
case_action_not_pinned_stops() {
	local name="action_not_pinned_stops" row file from to mode dir repo status
	for row in "ci.yml|actions/checkout@${CHECKOUT_COMMIT} # v7.0.1|actions/checkout@v7" \
		"ci.yml|actions/checkout@${CHECKOUT_COMMIT} # v7.0.1|actions/checkout@1234567 # v7.0.1" \
		"release.yaml|actions/upload-artifact@${UPLOAD_COMMIT} # v4.0.0|actions/upload-artifact@v4"; do
		IFS='|' read -r file from to <<<"$row"
		for mode in live dry; do
			dir="$(new_case "${name}_${file}_${to//[^a-z0-9]/_}_${mode}")"
			repo="$(make_repo "$dir")"
			sed -i.orig "s|${from}|${to}|" "${repo}/.github/workflows/${file}"
			rm -f -- "${repo}/.github/workflows/${file}.orig"
			status=0
			run_in_mode "$dir" "$mode" || status=$?

			assert_stopped "${name} (${to}, ${mode})" "$dir" "$status"
			assert_quiet "${name} (${to}, ${mode})" "$dir"
			assert_contains "${name} (${to}, ${mode})" "${repo}/Makefile" "GOLANGCI_LINT_VERSION := v2.14.0"
			assert_contains "${name} (${to}, ${mode})" "${repo}/scripts/integration.sh" "\"postgres:17-alpine@${PG17}\""
		done
	done
}

# case_workflows_dir_without_files_stops: a workflows directory with no
# workflow file stops either mode at the scan rather than passing as a scan
# that found nothing.
# Returns 0 always.
case_workflows_dir_without_files_stops() {
	local name="workflows_dir_without_files_stops" mode dir repo status
	for mode in live dry; do
		dir="$(new_case "${name}_${mode}")"
		repo="$(make_repo "$dir")"
		rm -f -- "${repo}/.github/workflows/"*
		status=0
		run_in_mode "$dir" "$mode" || status=$?

		assert_stopped "${name} (${mode})" "$dir" "$status"
		assert_quiet "${name} (${mode})" "$dir"
		assert_contains "${name} (${mode})" "${repo}/scripts/integration.sh" "\"postgres:17-alpine@${PG17}\""
	done
}

# case_local_actions_only: workflows that use only local actions are a scan
# with nothing to move, so both modes finish and the later pins still move.
# Returns 0 always.
case_local_actions_only() {
	local name="local_actions_only" mode dir repo status
	for mode in live dry; do
		dir="$(new_case "${name}_${mode}")"
		repo="$(make_repo "$dir")"
		rm -f -- "${repo}/.github/workflows/release.yaml"
		printf '%s\n' 'jobs:' '  test:' '    steps:' '      - uses: ./.github/actions/lint' '        with:' \
			'          version: v2.14.0' '      - run: make test' >"${repo}/.github/workflows/ci.yml"
		status=0
		run_in_mode "$dir" "$mode" || status=$?

		assert_succeeded "${name} (${mode})" "$dir" "$status"
		if [[ "$mode" == dry ]]; then
			assert_not_reported "${name} (${mode})" "$dir" action
			assert_reported "${name} (${mode})" "$dir" image postgres
		else
			assert_contains "${name} (${mode})" "${repo}/scripts/integration.sh" "\"postgres:18-alpine@${PG18}\""
		fi
	done
}

# case_rewrite_failure_leaves_no_work_file: a workflow file that becomes
# unreadable before its rewrite stops the run with no scratch copy left beside
# it. Root reads any file, so the case cannot fail a rewrite there.
# Returns 0 always.
case_rewrite_failure_leaves_no_work_file() {
	local name="rewrite_failure_leaves_no_work_file" dir repo status=0 left
	if [[ "$(id -u)" -eq 0 ]]; then
		warn "${name}: skipped, because root can read a file whatever its mode"
		return 0
	fi
	dir="$(new_case "$name")"
	repo="$(make_repo "$dir")"
	FAKE_LOCK_ON_TAG="${repo}/.github/workflows/ci.yml" run_subject "$dir" "$repo" || status=$?
	chmod 644 "${repo}/.github/workflows/ci.yml"

	assert_stopped "$name" "$dir" "$status"
	left="$(cd "${repo}/.github/workflows" && find . -type f -name 'ci.yml.*' -print)"
	[[ -z "$left" ]] || fail "${name}: the failed rewrite left ${left}"
}

# ─── Buf registry ───────────────────────────────────────────────────────────

# case_buf_never_moves_backwards: when the pin is the label's latest commit and
# only an older one is old enough, both modes keep the pin.
# Returns 0 always.
case_buf_never_moves_backwards() {
	local name="buf_never_moves_backwards" mode dir repo status
	for mode in live dry; do
		dir="$(new_case "${name}_${mode}")"
		repo="$(make_repo "$dir")"
		write_history "$dir" "${BSR_CURRENT} 2026-11-21T00:00:00Z" "${BSR_OLDER} 2026-11-10T00:00:00Z" >/dev/null
		status=0
		FAKE_BSR_HISTORY="${dir}/bsr-history.json" run_in_mode "$dir" "$mode" || status=$?

		assert_succeeded "${name} (${mode})" "$dir" "$status"
		assert_not_reported "${name} (${mode})" "$dir" buf
		assert_contains "${name} (${mode})" "${repo}/buf.yaml" "buf.build/googleapis/googleapis:${BSR_CURRENT}"
	done
}

# case_buf_follows_the_label_back: when the label was moved back to an older
# commit, its latest history entry wins over the newest-created commit, in
# both modes.
# Returns 0 always.
case_buf_follows_the_label_back() {
	local name="buf_follows_the_label_back" mode dir repo status
	for mode in live dry; do
		dir="$(new_case "${name}_${mode}")"
		repo="$(make_repo "$dir")"
		write_history "$dir" "${BSR_OLDER} 2026-11-10T00:00:00Z" "${BSR_OLD_ENOUGH} 2026-11-15T10:00:00Z" \
			"${BSR_CURRENT} 2026-04-14T19:22:39Z" >/dev/null
		status=0
		FAKE_BSR_HISTORY="${dir}/bsr-history.json" run_in_mode "$dir" "$mode" || status=$?

		assert_succeeded "${name} (${mode})" "$dir" "$status"
		if [[ "$mode" == dry ]]; then
			assert_reported "${name} (${mode})" "$dir" buf buf.build/googleapis/googleapis "$BSR_CURRENT" "$BSR_OLDER"
		else
			assert_contains "${name} (${mode})" "${repo}/buf.yaml" "buf.build/googleapis/googleapis:${BSR_OLDER}"
		fi
	done
}

# case_buf_pin_off_history_page: a pin missing from the history page can't be
# placed against the newer commits, so both modes keep it and log the hold.
# Returns 0 always.
case_buf_pin_off_history_page() {
	local name="buf_pin_off_history_page" mode dir repo status
	for mode in live dry; do
		dir="$(new_case "${name}_${mode}")"
		repo="$(make_repo "$dir")"
		write_history "$dir" "${BSR_YOUNG} 2026-11-21T10:00:00Z" "${BSR_OLD_ENOUGH} 2026-11-15T10:00:00Z" >/dev/null
		status=0
		FAKE_BSR_HISTORY="${dir}/bsr-history.json" run_in_mode "$dir" "$mode" || status=$?

		assert_succeeded "${name} (${mode})" "$dir" "$status"
		assert_logged "${name} (${mode})" "$dir" buf.build/googleapis/googleapis "$BSR_CURRENT"
		assert_not_reported "${name} (${mode})" "$dir" buf
		assert_contains "${name} (${mode})" "${repo}/buf.yaml" "buf.build/googleapis/googleapis:${BSR_CURRENT}"
	done
}

# case_buf_hostile_history_held: registry entries with a malformed commit id or
# create time are held and logged, and the live run moves the pin to the
# well-formed entry behind them, so nothing hostile reaches sed or buf.yaml.
# Returns 0 always.
case_buf_hostile_history_held() {
	local name="buf_hostile_history_held" dir repo history status=0
	dir="$(new_case "$name")"
	repo="$(make_repo "$dir")"
	history="$(write_hostile_history "$dir")"
	FAKE_BSR_HISTORY="$history" run_subject "$dir" "$repo" || status=$?

	assert_succeeded "$name" "$dir" "$status"
	assert_contains "$name" "${repo}/buf.yaml" "buf.build/googleapis/googleapis:${BSR_OLD_ENOUGH} # gitleaks:allow"
	assert_lacks "$name" "${repo}/buf.yaml" "evil"
	assert_lacks "$name" "${repo}/buf.yaml" "ffffffff"
	assert_logged "$name" "$dir" 'aaaa|s|x|evil|g'
	assert_logged "$name" "$dir" ffffffffffffffffffffffffffffffff
	[[ ! -e "${repo}/pwned" ]] || fail "${name}: a hostile commit id ran a command"
}

# case_hostile_answers_never_reach_report: in a dry run the same hostile
# history, and a Docker Hub push time with a tab and a newline in it, never
# reach the report, and the well-formed entries still do.
# Returns 0 always.
case_hostile_answers_never_reach_report() {
	local name="hostile_answers_never_reach_report" dir repo history status=0
	dir="$(new_case "$name")"
	repo="$(make_repo "$dir")"
	history="$(write_hostile_history "$dir")"
	jq -c '.results |= map(if .name == "18-alpine" then .tag_last_pushed = "2026-11-15T10:00:00Z\timage\tevil\nnext" else . end)' \
		"${DEFAULTS}/pg-tags.json" >"${dir}/pg-tags.json"
	FAKE_BSR_HISTORY="$history" FAKE_PG_TAGS="${dir}/pg-tags.json" run_subject "$dir" "$repo" --dry-run || status=$?

	assert_succeeded "$name" "$dir" "$status"
	assert_reported "$name" "$dir" buf buf.build/googleapis/googleapis "$BSR_CURRENT" "$BSR_OLD_ENOUGH" 2026-11-15T10:00:00Z
	assert_not_reported "$name" "$dir" image postgres
	assert_lacks "$name" "${dir}/stdout" "evil"
	assert_logged "$name" "$dir" postgres:18-alpine
}

# case_buf_yaml_without_pin_stops: a buf.yaml that pins the dependency to no
# commit stops either mode before buf.yaml or any later pin moves.
# Returns 0 always.
case_buf_yaml_without_pin_stops() {
	local name="buf_yaml_without_pin_stops" mode dir repo status
	for mode in live dry; do
		dir="$(new_case "${name}_${mode}")"
		repo="$(make_repo "$dir")"
		printf 'version: v2\ndeps:\n  - buf.build/googleapis/googleapis\n' >"${repo}/buf.yaml"
		status=0
		run_in_mode "$dir" "$mode" || status=$?

		assert_stopped "${name} (${mode})" "$dir" "$status"
		assert_quiet "${name} (${mode})" "$dir"
		assert_contains "${name} (${mode})" "${repo}/buf.yaml" "  - buf.build/googleapis/googleapis"
		assert_json "${name} (${mode})" "${repo}/web/package.json" .dependencies.react '"19.3.0"'
	done
}

# ─── npm ────────────────────────────────────────────────────────────────────

# case_npm_holds_follow_the_list: with NPM_HOLDS emptied, as its comment asks
# once the typescript hold is lifted, both modes move typescript. With react
# added, both modes hold react and typescript and log each. It runs under
# /bin/bash when that is there, which on macOS is bash 3.2, where an empty
# array trips set -u.
# Returns 0 always.
case_npm_holds_follow_the_list() {
	local name="npm_holds_follow_the_list" holds mode dir repo status shell=""
	[[ ! -x /bin/bash ]] || shell=/bin/bash
	for holds in "" "typescript react"; do
		for mode in live dry; do
			dir="$(new_case "${name}_${holds// /_}_${mode}")"
			repo="$(make_repo "$dir")"
			sed -i.orig "s/^readonly -a NPM_HOLDS=(typescript)$/readonly -a NPM_HOLDS=(${holds})/" "${repo}/scripts/update-deps.sh"
			rm -f -- "${repo}/scripts/update-deps.sh.orig"
			grep -qF "readonly -a NPM_HOLDS=(${holds})" "${repo}/scripts/update-deps.sh" || die "${name}: could not set NPM_HOLDS"
			status=0
			CASE_SHELL="$shell" run_in_mode "$dir" "$mode" || status=$?
			check_npm_holds "${name} (${holds:-none}, ${mode})" "$dir" "$mode" "$status" "$holds"
		done
	done
}

# check_npm_holds holds a run to having moved the packages NPM_HOLDS leaves
# free and kept and logged the ones it names.
# Args: label, case directory, live or dry, the run's exit status, the holds.
# Returns 0 always; records a failure through fail.
check_npm_holds() {
	local label="$1" dir="$2" mode="$3" status="$4" holds="$5" package
	assert_succeeded "$label" "$dir" "$status"
	if [[ -z "$holds" && "$mode" == dry ]]; then
		assert_reported "$label" "$dir" npm typescript 6.0.3 7.0.2
	elif [[ -z "$holds" ]]; then
		assert_json "$label" "${dir}/repo/web/package.json" .dependencies.typescript '"7.0.2"'
	fi
	for package in $holds; do
		assert_logged "$label" "$dir" "$package"
		assert_not_reported "$label" "$dir" npm "$package"
	done
	if [[ -n "$holds" && "$mode" == live ]]; then
		assert_json "$label" "${dir}/repo/web/package.json" '.dependencies | [.react, .typescript]' '["19.3.0","6.0.3"]'
	fi
}

# ─── Postgres ───────────────────────────────────────────────────────────────

# case_postgres_tags: in both modes, tags all pushed after the cutoff keep the
# pin, and a rebuild of the pinned major moves it. A malformed digest is held
# and logged, and the pin takes the tag below it. A young pin stays with a
# warning, and a lower major is never taken.
# Returns 0 always.
case_postgres_tags() {
	local mode
	for mode in live dry; do
		check_postgres all_young "$mode" "17-alpine@${PG17}" "17-alpine@${PG17}" \
			"19-alpine ${PG19} 2026-11-21T16:08:20Z" "18-alpine ${PG18} 2026-11-21T16:07:58.5Z" \
			"17-alpine ${PG17_REBUILT} 2026-11-20T00:00:00Z"
		check_postgres rebuild "$mode" "17-alpine@${PG17}" "17-alpine@${PG17_REBUILT}" \
			"18-alpine ${PG18} 2026-11-21T16:07:58Z" "17-alpine ${PG17_REBUILT} 2026-11-12T00:00:00Z"
		check_postgres malformed "$mode" "17-alpine@${PG17}" "17-alpine@${PG17_REBUILT}" \
			"18-alpine sha256:8888|s|x|evil 2026-11-15T10:00:00Z" "17-alpine ${PG17_REBUILT} 2026-11-12T00:00:00Z"
		assert_logged "postgres malformed (${mode})" "${WORK_DIR}/postgres_malformed_${mode}" postgres:18-alpine
		check_postgres pinned_young "$mode" "17-alpine@${PG17}" "17-alpine@${PG17}" \
			"18-alpine ${PG18} 2026-11-21T16:07:58Z" "17-alpine ${PG17} 2026-11-21T00:00:00.5Z"
		grep -q '^W: .*postgres:17-alpine.*2026-11-21T00:00:00Z' "${WORK_DIR}/postgres_pinned_young_${mode}/stderr" ||
			fail "postgres pinned_young (${mode}): no warning names the young pin and its push time"
		check_postgres lower_major "$mode" "18-alpine@${PG18}" "18-alpine@${PG18}" \
			"19-alpine ${PG19} 2026-11-21T16:08:20Z" "18-alpine ${PG17_REBUILT} 2026-11-21T16:07:58Z" \
			"17-alpine ${PG17} 2026-11-01T00:00:00Z" "16-alpine ${PG16} 2026-11-02T00:00:00Z"
	done
}

# check_postgres runs one Docker Hub page against a pin in one mode, in case
# directory postgres_<label>_<mode>, and holds the run to the pin it leaves
# in scripts/integration.sh or the report.
# Args: label, live or dry, pin before, pin after, then write_pg_tags records.
# Returns 0 always; records a failure through fail.
check_postgres() {
	local label="$1" mode="$2" pin="$3" want="$4" dir tags status=0
	shift 4
	dir="$(new_case "postgres_${label}_${mode}")"
	make_repo "$dir" >/dev/null
	printf 'readonly PG_IMAGE="postgres:%s"\n' "$pin" >"${dir}/repo/scripts/integration.sh"
	tags="$(write_pg_tags "$dir" "$@")"
	FAKE_PG_TAGS="$tags" run_in_mode "$dir" "$mode" || status=$?

	assert_succeeded "postgres ${label} (${mode})" "$dir" "$status"
	if [[ "$mode" == live ]]; then
		assert_contains "postgres ${label} (${mode})" "${dir}/repo/scripts/integration.sh" "\"postgres:${want}\""
	elif [[ "$want" == "$pin" ]]; then
		assert_not_reported "postgres ${label} (${mode})" "$dir" image postgres
	else
		assert_reported "postgres ${label} (${mode})" "$dir" image postgres "$pin" "$want"
	fi
}

# case_docker_hub_answer_not_json_stops: a Docker Hub answer that is not JSON
# stops either mode with scripts/integration.sh as it was and nothing printed.
# Returns 0 always.
case_docker_hub_answer_not_json_stops() {
	local name="docker_hub_answer_not_json_stops" mode dir repo status
	for mode in live dry; do
		dir="$(new_case "${name}_${mode}")"
		repo="$(make_repo "$dir")"
		printf '%s\n' '<html>rate limited</html>' >"${dir}/pg-tags.json"
		status=0
		FAKE_PG_TAGS="${dir}/pg-tags.json" run_in_mode "$dir" "$mode" || status=$?

		assert_stopped "${name} (${mode})" "$dir" "$status"
		assert_quiet "${name} (${mode})" "$dir"
		assert_contains "${name} (${mode})" "${repo}/scripts/integration.sh" "\"postgres:17-alpine@${PG17}\""
	done
}

# case_postgres_pin_malformed_stops: a PG_IMAGE that is not a digest pin stops
# either mode before scripts/integration.sh or the Bitwarden pin moves.
# Returns 0 always.
case_postgres_pin_malformed_stops() {
	local name="postgres_pin_malformed_stops" mode dir repo status
	for mode in live dry; do
		dir="$(new_case "${name}_${mode}")"
		repo="$(make_repo "$dir")"
		printf 'readonly PG_IMAGE="postgres:17-alpine"\n' >"${repo}/scripts/integration.sh"
		status=0
		run_in_mode "$dir" "$mode" || status=$?

		assert_stopped "${name} (${mode})" "$dir" "$status"
		assert_quiet "${name} (${mode})" "$dir"
		assert_contains "${name} (${mode})" "${repo}/scripts/integration.sh" '"postgres:17-alpine"'
		assert_contains "${name} (${mode})" "${repo}/internal/cli/bwpin_gen.go" 'bwVersion = "2026.8.0"'
	done
}

# ─── The cutoff ─────────────────────────────────────────────────────────────

# case_cutoff_comes_from_the_clock: the run takes its cutoff from date, three
# days before date's time, in UTC whatever TZ says, with GNU date and with BSD
# date alike, and hands that one cutoff to every helper that takes one, with
# npm's --before a millisecond earlier.
# Returns 0 always.
case_cutoff_comes_from_the_clock() {
	local name="cutoff_comes_from_the_clock" row flavor zone mode dir status
	for row in "gnu UTC dry" "bsd UTC dry" "gnu America/New_York dry" "bsd America/New_York live"; do
		read -r flavor zone mode <<<"$row"
		dir="$(new_case "${name}_${flavor}_${zone//\//_}_${mode}")"
		make_repo "$dir" >/dev/null
		status=0
		FAKE_NOW=1795410367 FAKE_DATE_FLAVOR="$flavor" CASE_TZ="$zone" run_in_mode "$dir" "$mode" || status=$?

		assert_succeeded "${name} (${row})" "$dir" "$status"
		check_cutoffs_handed "${name} (${row})" "$dir" 2026-11-20T05:06:07Z 2026-11-20T05:06:06.999Z
	done
}

# check_cutoffs_handed holds a run to having handed every helper that takes a
# cutoff the same one, and npm, when it ran, a --before.
# Args: label, case directory, the cutoff, the --before.
# Returns 0 always; records a failure through fail.
check_cutoffs_handed() {
	local label="$1" dir="$2" want="$3" before="$4" handed
	handed="$(grep -o -- '-cutoff [^ ]*' "${dir}/handed.log" | sort -u | paste -sd ' ' - || true)"
	[[ "$handed" == "-cutoff ${want}" ]] || fail "${label}: the helpers were handed '${handed}', want -cutoff ${want}"
	if grep -q '^npm ' "${dir}/handed.log"; then
		handed="$(grep -o -- '--before=[^ ]*' "${dir}/handed.log" | sort -u | paste -sd ' ' - || true)"
		[[ "$handed" == "--before=${before}" ]] || fail "${label}: npm was handed '${handed}', want --before=${before}"
	fi
}

# case_clock_unreadable_stops: a date that fails, or that answers in no form
# the script asked for, stops either mode before any request goes out or any
# file changes.
# Returns 0 always.
case_clock_unreadable_stops() {
	local name="clock_unreadable_stops" mode dir repo before status
	for mode in live dry; do
		dir="$(new_case "${name}_fails_${mode}")"
		repo="$(make_repo "$dir")"
		before="$(tree_digest "$repo")"
		status=0
		FAKE_FAIL="date *" run_in_mode "$dir" "$mode" || status=$?
		check_stopped_untouched "${name} (date fails, ${mode})" "$dir" "$status" "$before"
		[[ ! -s "${dir}/requests.log" ]] || fail "${name} (date fails, ${mode}): a request went out"

		dir="$(new_case "${name}_garbled_${mode}")"
		repo="$(make_repo "$dir")"
		before="$(tree_digest "$repo")"
		status=0
		FAKE_DATE_FLAVOR=broken run_in_mode "$dir" "$mode" || status=$?
		check_stopped_untouched "${name} (garbled date, ${mode})" "$dir" "$status" "$before"
		[[ ! -s "${dir}/requests.log" ]] || fail "${name} (garbled date, ${mode}): a request went out"
	done
}

# ─── npm-check-updates, Node, and the Dockerfile's images ───────────────────

# check_pin_stays holds a run to having moved nothing for one pin: the file a
# live run would rewrite still holds the text, and a dry run reports no line
# for the kind and name.
# Args: label, case directory, live or dry, repository-relative file, text,
#       report kind, report name.
# Returns 0 always; records a failure through fail.
check_pin_stays() {
	local label="$1" dir="$2" mode="$3" file="$4" text="$5" kind="$6" item="$7"
	if [[ "$mode" == dry ]]; then
		assert_not_reported "$label" "$dir" "$kind" "$item"
	else
		assert_contains "$label" "${dir}/repo/${file}" "$text"
	fi
}

# case_ncu_pin_held: a newer npm-check-updates release that is too young, or
# that the registry gives no publish time, leaves NCU_VERSION where it is in
# both modes, and the log names it.
# Returns 0 always.
case_ncu_pin_held() {
	local name="ncu_pin_held" released mode dir status
	for released in 2026-11-21T00:00:00Z undated; do
		for mode in live dry; do
			dir="$(new_case "${name}_${released%%-*}_${mode}")"
			make_repo "$dir" >/dev/null
			printf '%s\n' "npm-check-updates 23.3.0 ${released}" >"${dir}/npm-updates.txt"
			status=0
			FAKE_NPM_UPDATES="${dir}/npm-updates.txt" run_in_mode "$dir" "$mode" || status=$?

			assert_succeeded "${name} (${released}, ${mode})" "$dir" "$status"
			assert_logged "${name} (${released}, ${mode})" "$dir" npm-check-updates 23.3.0
			check_pin_stays "${name} (${released}, ${mode})" "$dir" "$mode" scripts/update-deps.sh \
				'readonly NCU_VERSION="23.1.1"' npm npm-check-updates
		done
	done
}

# case_node_held: Node stays at its pin in both modes when its only newer LTS
# release is too young, when GitHub has no release for it, and when the pin is
# already past every LTS release. Each hold is logged with the version it
# names.
# Returns 0 always.
case_node_held() {
	local name="node_held" variant mode dir status
	for variant in young undated newest; do
		for mode in live dry; do
			dir="$(new_case "${name}_${variant}_${mode}")"
			make_repo "$dir" >/dev/null
			write_node_variant "$dir" "$variant"
			status=0
			FAKE_NODE_INDEX="${dir}/node-index.json" FAKE_RELEASES="${dir}/releases" run_in_mode "$dir" "$mode" || status=$?

			assert_succeeded "${name} (${variant}, ${mode})" "$dir" "$status"
			assert_logged "${name} (${variant}, ${mode})" "$dir" "$(cat -- "${dir}/logged")"
			check_pin_stays "${name} (${variant}, ${mode})" "$dir" "$mode" .github/workflows/ci.yml \
				"node-version: $(cat -- "${dir}/pin")" node node
		done
	done
}

# write_node_variant writes one Node hold's fixtures into a case: the index,
# the GitHub releases, the version the hold's log has to name in <case>/logged,
# and the pin that has to stay in <case>/pin.
# Args: case directory, variant.
# Returns 0 on success.
write_node_variant() {
	local dir="$1" variant="$2" releases
	releases="$(copy_default_releases "$dir")"
	write_node_index "$dir" "v26.13.1 Lithium 2026-11-21" "v24.11.1 Krypton 2026-10-01" >/dev/null
	write_releases "$releases" nodejs/node "$(release v26.13.1 2026-11-21T00:00:00Z)" "$(release v24.11.1 2026-10-01T00:00:00Z)"
	printf '%s\n' 26.13.1 >"${dir}/logged"
	printf '%s\n' 24.11.1 >"${dir}/pin"
	case "$variant" in
	undated) write_releases "$releases" nodejs/node "$(release v24.11.1 2026-10-01T00:00:00Z)" ;;
	newest)
		sed -i.orig 's/node-version: 24.11.1$/node-version: 26.20.0/' "${dir}/repo/.github/workflows/ci.yml"
		printf '%s\n' 26.20.0 | tee "${dir}/logged" >"${dir}/pin"
		;;
	esac
	rm -f -- "${dir}/repo/.github/workflows/ci.yml.orig"
}

# case_node_quoted_pin: a node-version in double or single quotes is one exact
# pin, which the live run moves with its quotes kept and the dry run reports.
# Returns 0 always.
case_node_quoted_pin() {
	local name="node_quoted_pin" quote index=0 mode dir repo status
	for quote in '"' "'"; do
		index=$((index + 1))
		for mode in live dry; do
			dir="$(new_case "${name}_${index}_${mode}")"
			repo="$(make_repo "$dir")"
			sed -i.orig "s|node-version: 24.11.1$|node-version: ${quote}24.11.1${quote}|" "${repo}/.github/workflows/ci.yml"
			rm -f -- "${repo}/.github/workflows/ci.yml.orig"
			status=0
			run_in_mode "$dir" "$mode" || status=$?

			assert_succeeded "${name} (${quote}, ${mode})" "$dir" "$status"
			if [[ "$mode" == dry ]]; then
				assert_reported "${name} (${quote}, ${mode})" "$dir" node node 24.11.1 26.13.0
			else
				assert_contains "${name} (${quote}, ${mode})" "${repo}/.github/workflows/ci.yml" "node-version: ${quote}26.13.0${quote}"
			fi
		done
	done
}

# case_node_pin_must_be_exact: a ci.yml that asks for a Node line rather than
# one exact release stops either mode before the linters move.
# Returns 0 always.
case_node_pin_must_be_exact() {
	local name="node_pin_must_be_exact" mode dir repo status
	for mode in live dry; do
		dir="$(new_case "${name}_${mode}")"
		repo="$(make_repo "$dir")"
		sed -i.orig 's|node-version: 24.11.1$|node-version: lts/*|' "${repo}/.github/workflows/ci.yml"
		rm -f -- "${repo}/.github/workflows/ci.yml.orig"
		status=0
		run_in_mode "$dir" "$mode" || status=$?

		assert_stopped "${name} (${mode})" "$dir" "$status"
		assert_quiet "${name} (${mode})" "$dir"
		assert_contains "${name} (${mode})" "${repo}/.github/workflows/ci.yml" "node-version: lts/*"
		assert_contains "${name} (${mode})" "${repo}/Makefile" "GOLANGCI_LINT_VERSION := v2.14.0"
	done
}

# case_builder_image_follows_the_go_line: with no Go toolchain move, the
# builder keeps the go line's tag and takes the digest a rebuild of that tag
# carries once Docker Hub pushed it before the cutoff, in both modes.
# Returns 0 always.
case_builder_image_follows_the_go_line() {
	local name="builder_image_follows_the_go_line" mode dir repo tags status
	for mode in live dry; do
		dir="$(new_case "${name}_${mode}")"
		repo="$(make_repo "$dir")"
		grep -v '^go ' "${DEFAULTS}/updates.txt" >"${dir}/updates.txt"
		tags="$(write_hub_tags "${dir}/golang-tags.json" "1.27.2-alpine ${GOLANG_1274} 2026-11-12T00:00:00Z")"
		status=0
		FAKE_UPDATES="${dir}/updates.txt" FAKE_GOLANG_TAGS="$tags" run_in_mode "$dir" "$mode" || status=$?

		assert_succeeded "${name} (${mode})" "$dir" "$status"
		if [[ "$mode" == dry ]]; then
			assert_reported "${name} (${mode})" "$dir" image golang "1.27.2-alpine@${GOLANG_1272}" "1.27.2-alpine@${GOLANG_1274}"
		else
			assert_contains "${name} (${mode})" "${repo}/Dockerfile" "FROM golang:1.27.2-alpine@${GOLANG_1274} AS builder"
		fi
	done
}

# case_tidied_go_line_followed: when go mod tidy raises the go line past the
# plan and golang:<that line>-alpine is allowed, the live run goes on, go.mod
# keeps the raised line, and the builder follows it.
# Returns 0 always.
case_tidied_go_line_followed() {
	local name="tidied_go_line_followed" dir repo tags status=0
	dir="$(new_case "$name")"
	repo="$(make_repo "$dir")"
	printf '%s\n' "go 1.27.5" >"${dir}/tidy-adds.txt"
	tags="$(write_hub_tags "${dir}/golang-tags.json" "1.27.4-alpine ${GOLANG_1274} 2026-11-16T07:23:45Z" \
		"1.27.5-alpine ${GOLANG_1275} 2026-11-17T00:00:00Z")"
	FAKE_TIDY_ADDS="${dir}/tidy-adds.txt" FAKE_GOLANG_TAGS="$tags" run_subject "$dir" "$repo" || status=$?

	assert_succeeded "$name" "$dir" "$status"
	assert_contains "$name" "${repo}/go.mod" "go 1.27.5"
	assert_contains "$name" "${repo}/Dockerfile" "FROM golang:1.27.5-alpine@${GOLANG_1275} AS builder"
}

# case_tidied_go_line_held_stops: when go mod tidy raises the go line to one
# whose golang tag Docker Hub last pushed after the cutoff, the live run stops,
# names that line, and leaves the whole tree as it was, go.mod and go.sum
# included.
# Returns 0 always.
case_tidied_go_line_held_stops() {
	local name="tidied_go_line_held_stops" dir repo tags before status=0
	dir="$(new_case "$name")"
	repo="$(make_repo "$dir")"
	printf '%s\n' "go 1.27.5" >"${dir}/tidy-adds.txt"
	tags="$(write_hub_tags "${dir}/golang-tags.json" "1.27.4-alpine ${GOLANG_1274} 2026-11-16T07:23:45Z" \
		"1.27.5-alpine ${GOLANG_1275} 2026-11-21T06:00:00Z")"
	before="$(tree_digest "$repo")"
	FAKE_TIDY_ADDS="${dir}/tidy-adds.txt" FAKE_GOLANG_TAGS="$tags" run_subject "$dir" "$repo" || status=$?

	assert_stopped "$name" "$dir" "$status"
	assert_error_names "$name" "$dir" 1.27.5
	assert_quiet "$name" "$dir"
	assert_tree_unchanged "$name" "$repo" "$before"
}

# case_builder_image_held: when golang:<new go line>-alpine was last pushed
# after the cutoff, is not on Docker Hub, or has a malformed digest, both modes
# keep the go line and the builder where they are, and the log names the tag
# and the go line it holds.
# Returns 0 always.
case_builder_image_held() {
	local name="builder_image_held" row mode dir tags status
	for row in "1.27.4-alpine ${GOLANG_1274} 2026-11-21T06:00:00Z" "1.27.4-alpine3.22 ${GOLANG_1274} 2026-11-01T00:00:00Z" \
		"1.27.4-alpine sha256:12|evil 2026-11-01T00:00:00Z"; do
		for mode in live dry; do
			dir="$(new_case "${name}_${row//[^a-z0-9]/_}_${mode}")"
			make_repo "$dir" >/dev/null
			tags="$(write_hub_tags "${dir}/golang-tags.json" "$row" "1.27.2-alpine ${GOLANG_1272} 2026-10-10T10:23:34Z")"
			status=0
			FAKE_GOLANG_TAGS="$tags" run_in_mode "$dir" "$mode" || status=$?

			assert_succeeded "${name} (${row}, ${mode})" "$dir" "$status"
			assert_logged "${name} (${row}, ${mode})" "$dir" golang:1.27.4-alpine 1.27.2
			check_pin_stays "${name} (${row}, ${mode})" "$dir" "$mode" Dockerfile \
				"FROM golang:1.27.2-alpine@${GOLANG_1272} AS builder" image golang
			check_pin_stays "${name} (${row}, ${mode})" "$dir" "$mode" go.mod "go 1.27.2" go-toolchain go
		done
	done
}

# case_builder_empty_answer_holds_go_line: when Docker Hub answers the go line
# read with an empty page, both modes keep the go line and the builder where
# they are, and the log says the answer was empty rather than that the read
# failed.
# Returns 0 always.
case_builder_empty_answer_holds_go_line() {
	local name="builder_empty_answer_holds_go_line" mode dir status
	for mode in live dry; do
		dir="$(new_case "${name}_${mode}")"
		make_repo "$dir" >/dev/null
		printf '\n' >"${dir}/golang-tags.json"
		status=0
		FAKE_GOLANG_TAGS="${dir}/golang-tags.json" run_in_mode "$dir" "$mode" || status=$?

		assert_succeeded "${name} (${mode})" "$dir" "$status"
		assert_logged "${name} (${mode})" "$dir" "held the go line at 1.27.2" \
			"golang:1.27.4-alpine could not be judged, because Docker Hub's answer was empty"
		check_pin_stays "${name} (${mode})" "$dir" "$mode" Dockerfile \
			"FROM golang:1.27.2-alpine@${GOLANG_1272} AS builder" image golang
		check_pin_stays "${name} (${mode})" "$dir" "$mode" go.mod "go 1.27.2" go-toolchain go
	done
}

# case_runtime_image_moves: in both modes the runtime image moves to the
# newest alpine release Docker Hub pushed before the cutoff, past a newer one
# too young and across a minor or a major release alike, and a rebuild of the
# pinned release moves the digest alone. Rows are `<records> => <pin after>`.
# Returns 0 always.
case_runtime_image_moves() {
	local name="runtime_image_moves" row records want index=0 mode dir tags status
	local -a tag_records
	for row in "3.25.0 ${ALPINE_3250} 2026-11-21T06:00:00Z,3.24.4 ${ALPINE_3244} 2026-11-10T00:00:00Z => 3.24.4@${ALPINE_3244}" \
		"3.24.3 ${ALPINE_3243_REBUILT} 2026-11-12T00:00:00Z => 3.24.3@${ALPINE_3243_REBUILT}" \
		"3.25.0 ${ALPINE_3250} 2026-11-10T00:00:00Z,3.24.4 ${ALPINE_3244} 2026-11-10T00:00:00Z => 3.25.0@${ALPINE_3250}" \
		"4.0.0 ${ALPINE_4000} 2026-11-12T00:00:00Z,3.25.0 ${ALPINE_3250} 2026-11-10T00:00:00Z => 4.0.0@${ALPINE_4000}"; do
		index=$((index + 1))
		records="${row%% => *}"
		want="${row##* => }"
		IFS=, read -ra tag_records <<<"$records"
		for mode in live dry; do
			dir="$(new_case "${name}_${index}_${mode}")"
			make_repo "$dir" >/dev/null
			tags="$(write_hub_tags "${dir}/alpine-tags.json" ${tag_records[@]+"${tag_records[@]}"})"
			status=0
			FAKE_ALPINE_TAGS="$tags" run_in_mode "$dir" "$mode" || status=$?
			check_runtime_moved "${name} (${want}, ${mode})" "$dir" "$mode" "$status" "$want"
		done
	done
}

# check_runtime_moved holds a run to having moved the runtime image from
# 3.24.3 to the given pin: in the Dockerfile for a live run, in the report for
# a dry run.
# Args: label, case directory, live or dry, the run's exit status, the pin.
# Returns 0 always; records a failure through fail.
check_runtime_moved() {
	local label="$1" dir="$2" mode="$3" status="$4" want="$5"
	assert_succeeded "$label" "$dir" "$status"
	if [[ "$mode" == dry ]]; then
		assert_reported "$label" "$dir" image alpine "3.24.3@${ALPINE_3243}" "$want"
	else
		assert_contains "$label" "${dir}/repo/Dockerfile" "FROM alpine:${want}"
	fi
}

# case_runtime_image_held: in both modes the runtime image stays on 3.24.3 for
# each row: a newer release too young, lower releases only, tags that are not
# X.Y.Z releases, a malformed digest, the pinned tag pushed again too young
# with a new digest, and an empty list of tags. A row's log text has to appear.
# Returns 0 always.
case_runtime_image_held() {
	local name="runtime_image_held" row records logged index=0 mode dir tags status
	local -a tag_records
	for row in "3.24.4 ${ALPINE_3244} 2026-11-21T06:00:00Z => alpine:3.24.4" \
		"3.23.9 ${ALPINE_OTHER} 2026-11-10T00:00:00Z,3.21.12 ${ALPINE_OTHER} 2026-11-10T00:00:00Z => " \
		"latest ${ALPINE_OTHER} 2026-11-10T00:00:00Z,edge ${ALPINE_OTHER} 2026-11-10T00:00:00Z,20261110 ${ALPINE_OTHER} 2026-11-10T00:00:00Z,3.30 ${ALPINE_OTHER} 2026-11-10T00:00:00Z,3.30.0_rc1 ${ALPINE_OTHER} 2026-11-10T00:00:00Z,3.30.0-r1 ${ALPINE_OTHER} 2026-11-10T00:00:00Z,v3.30.0 ${ALPINE_OTHER} 2026-11-10T00:00:00Z => " \
		"3.24.4 sha256:3244|evil 2026-11-10T00:00:00Z => alpine:3.24.4" \
		"3.24.3 ${ALPINE_3243_REBUILT} 2026-11-21T06:00:00Z => skipped alpine:3.24.3: pushed 2026-11-21T06:00:00Z" \
		" => the runtime image stays at alpine:3.24.3@${ALPINE_3243}"; do
		index=$((index + 1))
		records="${row%% => *}"
		logged="${row##* => }"
		IFS=, read -ra tag_records <<<"$records"
		for mode in live dry; do
			dir="$(new_case "${name}_${index}_${mode}")"
			make_repo "$dir" >/dev/null
			tags="$(write_hub_tags "${dir}/alpine-tags.json" ${tag_records[@]+"${tag_records[@]}"})"
			status=0
			FAKE_ALPINE_TAGS="$tags" run_in_mode "$dir" "$mode" || status=$?

			assert_succeeded "${name} (${index}, ${mode})" "$dir" "$status"
			[[ -z "$logged" ]] || assert_logged "${name} (${index}, ${mode})" "$dir" "$logged"
			check_pin_stays "${name} (${index}, ${mode})" "$dir" "$mode" Dockerfile "FROM alpine:3.24.3@${ALPINE_3243}" image alpine
		done
	done
}

# case_runtime_answer_unreadable_stops: a Docker Hub alpine page that is not
# JSON, or that is JSON with no list of tags, stops either mode with nothing
# printed and the runtime pin unchanged.
# Returns 0 always.
case_runtime_answer_unreadable_stops() {
	local name="runtime_answer_unreadable_stops" answer index=0 mode dir status
	for answer in '<html>Service Unavailable</html>' '{"message": "too many requests"}'; do
		index=$((index + 1))
		for mode in live dry; do
			dir="$(new_case "${name}_${index}_${mode}")"
			make_repo "$dir" >/dev/null
			printf '%s\n' "$answer" >"${dir}/alpine-tags.json"
			status=0
			FAKE_ALPINE_TAGS="${dir}/alpine-tags.json" run_in_mode "$dir" "$mode" || status=$?

			assert_stopped "${name} (${answer}, ${mode})" "$dir" "$status"
			assert_quiet "${name} (${answer}, ${mode})" "$dir"
			assert_contains "${name} (${answer}, ${mode})" "${dir}/repo/Dockerfile" "FROM alpine:3.24.3@${ALPINE_3243}"
		done
	done
}

# case_young_pins_warned: when the builder's or the runtime image's tag still
# carries the pinned digest but its registry pushed it after the cutoff, both
# modes keep the pin and warn with the tag and the push time, as for postgres.
# Returns 0 always.
case_young_pins_warned() {
	local name="young_pins_warned" mode dir tags status
	for mode in live dry; do
		dir="$(new_case "${name}_builder_${mode}")"
		make_repo "$dir" >/dev/null
		grep -v '^go ' "${DEFAULTS}/updates.txt" >"${dir}/updates.txt"
		tags="$(write_hub_tags "${dir}/golang-tags.json" "1.27.2-alpine ${GOLANG_1272} 2026-11-21T06:00:00Z")"
		status=0
		FAKE_UPDATES="${dir}/updates.txt" FAKE_GOLANG_TAGS="$tags" run_in_mode "$dir" "$mode" || status=$?
		check_young_pin_warned "${name} (builder, ${mode})" "$dir" "$mode" "$status" golang:1.27.2-alpine \
			"FROM golang:1.27.2-alpine@${GOLANG_1272} AS builder" golang

		dir="$(new_case "${name}_runtime_${mode}")"
		make_repo "$dir" >/dev/null
		tags="$(write_hub_tags "${dir}/alpine-tags.json" "3.24.3 ${ALPINE_3243} 2026-11-21T06:00:00Z")"
		status=0
		FAKE_ALPINE_TAGS="$tags" run_in_mode "$dir" "$mode" || status=$?
		check_young_pin_warned "${name} (runtime, ${mode})" "$dir" "$mode" "$status" \
			alpine:3.24.3 "FROM alpine:3.24.3@${ALPINE_3243}" alpine
	done
}

# check_young_pin_warned holds a run to having succeeded, warned that the tag
# carries a pin pushed at 2026-11-21T06:00:00Z, after the cutoff, and kept the
# Dockerfile's pin.
# Args: label, case directory, live or dry, the run's exit status, the tag, the
#       FROM line that has to stay, the image's report name.
# Returns 0 always; records a failure through fail.
check_young_pin_warned() {
	local label="$1" dir="$2" mode="$3" status="$4" tag="$5" from="$6" image="$7"
	assert_succeeded "$label" "$dir" "$status"
	grep -q "^W: .*${tag}.*2026-11-21T06:00:00Z" "${dir}/stderr" ||
		fail "${label}: no warning names the young pin ${tag} and its push time"
	check_pin_stays "$label" "$dir" "$mode" Dockerfile "$from" image "$image"
}

# case_image_pins_required: a builder or runtime FROM line that is not pinned
# by digest stops either mode before the Bitwarden pin moves.
# Returns 0 always.
case_image_pins_required() {
	local name="image_pins_required" from mode index=0 dir repo status
	for from in "golang:1.27.2-alpine@${GOLANG_1272} AS builder|golang:alpine AS builder" \
		"alpine:3.24.3@${ALPINE_3243}|alpine:3.24.3"; do
		index=$((index + 1))
		for mode in live dry; do
			dir="$(new_case "${name}_${index}_${mode}")"
			repo="$(make_repo "$dir")"
			sed -i.orig "s|FROM ${from%%|*}|FROM ${from#*|}|" "${repo}/Dockerfile"
			rm -f -- "${repo}/Dockerfile.orig"
			status=0
			run_in_mode "$dir" "$mode" || status=$?

			assert_stopped "${name} (${from#*|}, ${mode})" "$dir" "$status"
			assert_quiet "${name} (${from#*|}, ${mode})" "$dir"
			assert_contains "${name} (${from#*|}, ${mode})" "${repo}/internal/cli/bwpin_gen.go" 'bwVersion = "2026.8.0"'
		done
	done
}

# case_answers_not_json_stop: a Node index or a Docker Hub page for golang that
# is not JSON stops either mode with nothing printed and the pin it serves
# unchanged. case_runtime_answer_unreadable_stops covers alpine's page.
# Returns 0 always.
case_answers_not_json_stop() {
	local name="answers_not_json_stop" row source file text mode dir status
	for row in "node|.github/workflows/ci.yml|node-version: 24.11.1" \
		"golang|Dockerfile|golang:1.27.2-alpine@${GOLANG_1272}"; do
		IFS='|' read -r source file text <<<"$row"
		for mode in live dry; do
			dir="$(new_case "${name}_${source}_${mode}")"
			make_repo "$dir" >/dev/null
			printf '%s\n' '<html>Service Unavailable</html>' >"${dir}/garbage"
			status=0
			run_with_garbage "$dir" "$mode" "$source" || status=$?

			assert_stopped "${name} (${source}, ${mode})" "$dir" "$status"
			assert_quiet "${name} (${source}, ${mode})" "$dir"
			assert_contains "${name} (${source}, ${mode})" "${dir}/repo/${file}" "$text"
		done
	done
}

# run_with_garbage runs a case with <case>/garbage served in place of one
# source's answer.
# Args: case directory, live or dry, node or golang.
# Returns the script's exit status.
run_with_garbage() {
	case "$3" in
	node) FAKE_NODE_INDEX="$1/garbage" run_in_mode "$1" "$2" ;;
	golang) FAKE_GOLANG_TAGS="$1/garbage" run_in_mode "$1" "$2" ;;
	esac
}

# case_pin_surviving_rewrite_stops: when a pin also appears where its rewrite
# does not reach, the live run stops with nothing on stdout, and the file holds
# the moved pin beside the old one the stop names, for npm-check-updates, Node,
# both Dockerfile images, and postgres. Each row is
# `<target>|<file>|<moved text>|<surviving text>`.
# Returns 0 always.
case_pin_surviving_rewrite_stops() {
	local name="pin_surviving_rewrite_stops" target file moved survived dir status
	while IFS='|' read -r target file moved survived; do
		dir="$(new_case "${name}_${target}")"
		make_repo "$dir" >/dev/null
		add_survivor "${dir}/repo" "$target"
		status=0
		run_subject "$dir" "${dir}/repo" || status=$?

		assert_stopped "${name} (${target})" "$dir" "$status"
		assert_quiet "${name} (${target})" "$dir"
		assert_contains "${name} (${target})" "${dir}/repo/${file}" "$moved"
		assert_contains "${name} (${target})" "${dir}/repo/${file}" "$survived"
	done <<ROWS
ncu|scripts/update-deps.sh|readonly NCU_VERSION="23.2.0"|NCU_VERSION="23.1.1" is the release
node|.github/workflows/ci.yml|          node-version: 26.13.0|node-version: 24.11.1 # a second job
builder|Dockerfile|FROM golang:1.27.4-alpine@${GOLANG_1274} AS builder|golang:1.27.2-alpine@${GOLANG_1272}
runtime|Dockerfile|FROM alpine:3.24.4@${ALPINE_3244}|alpine:3.24.3@${ALPINE_3243}
postgres|scripts/integration.sh|"postgres:18-alpine@${PG18}"|postgres:17-alpine@${PG17}
ROWS
}

# add_survivor writes a second copy of one pin where its rewrite does not
# reach: a comment line, or a second mention on one line, which the rewrite
# leaves alone.
# Args: repository path, ncu, node, builder, runtime, or postgres.
# Returns 0 on success.
add_survivor() {
	case "$2" in
	ncu) printf '%s\n' '# NCU_VERSION="23.1.1" is the release this run started with' >>"$1/scripts/update-deps.sh" ;;
	node) printf '%s\n' '          node-version: 24.11.1 # a second job' >>"$1/.github/workflows/ci.yml" ;;
	builder) printf '# golang:1.27.2-alpine@%s golang:1.27.2-alpine@%s\n' "$GOLANG_1272" "$GOLANG_1272" >>"$1/Dockerfile" ;;
	runtime) printf '# alpine:3.24.3@%s alpine:3.24.3@%s\n' "$ALPINE_3243" "$ALPINE_3243" >>"$1/Dockerfile" ;;
	postgres) printf '# postgres:17-alpine@%s postgres:17-alpine@%s\n' "$PG17" "$PG17" >>"$1/scripts/integration.sh" ;;
	esac
}

# ─── The report contract ────────────────────────────────────────────────────

# case_bad_report_line_stops_dry_run: a line that breaks the report contract
# stops the dry run before any line reaches stdout, one line for each check:
# a sixth field, a malformed name, from, to, or release time, and a release
# time at the cutoff. The line comes from bwpin, whose output the script
# passes through.
# Returns 0 always.
case_bad_report_line_stops_dry_run() {
	local name="bad_report_line_stops_dry_run" line index=0 dir repo status
	while IFS= read -r line; do
		index=$((index + 1))
		dir="$(new_case "${name}_${index}")"
		repo="$(make_repo "$dir")"
		printf '%s\n' "$line" | tr '|' '\t' >"${dir}/bw-report.txt"
		status=0
		FAKE_BW_REPORT="${dir}/bw-report.txt" run_subject "$dir" "$repo" --dry-run || status=$?

		assert_stopped "${name} (${line})" "$dir" "$status"
		assert_quiet "${name} (${line})" "$dir"
	done <<ROWS
bw|2026.8.0|2026.10.0|2026-11-01T00:00:00Z|extra
bw;rm|2026.8.0|2026.10.0|2026-11-01T00:00:00Z
bw|2026.8.0;rm|2026.10.0|2026-11-01T00:00:00Z
bw|2026.8.0|2026.10.0;rm|2026-11-01T00:00:00Z
bw|2026.8.0|2026.10.0|2026-11-01T00:00:00
bw|2026.8.0|2026.10.0|${CUTOFF}
ROWS
}

# ─── The real pin files ─────────────────────────────────────────────────────

# case_dry_run_reads_the_real_pin_files: a dry run over copies of this
# repository's real Makefile, workflows, go.mod, buf.yaml, integration.sh,
# package.json, and Bitwarden pin file, with a newer release of everything,
# reports each pin with the value those files hold today.
# Returns 0 always.
case_dry_run_reads_the_real_pin_files() {
	local name="dry_run_reads_the_real_pin_files" dir repo file releases status=0 path version
	dir="$(new_case "$name")"
	repo="$(make_repo "$dir")"
	rm -f -- "${repo}/.github/workflows/"*
	cp -- "${REPO_DIR}/.github/workflows/"* "${repo}/.github/workflows/"
	for file in Makefile go.mod buf.yaml Dockerfile scripts/integration.sh web/package.json internal/cli/bwpin_gen.go; do
		cp -- "${REPO_DIR}/${file}" "${repo}/${file}"
	done
	write_real_fixtures "$dir"
	releases="${dir}/releases"

	FAKE_IMPORTS="${dir}/imports.txt" FAKE_UPDATES="${dir}/updates.txt" FAKE_NPM_UPDATES="${dir}/npm-updates.txt" \
		FAKE_RELEASES="$releases" FAKE_BSR_HISTORY="${dir}/bsr-history.json" FAKE_PG_TAGS="${dir}/pg-tags.json" \
		FAKE_BW_RELEASES="${dir}/bw-releases.txt" FAKE_NODE_INDEX="${dir}/node-index.json" \
		FAKE_GOLANG_TAGS="${dir}/golang-tags.json" FAKE_ALPINE_TAGS="${dir}/alpine-tags.json" \
		run_subject "$dir" "$repo" --dry-run || status=$?
	assert_succeeded "$name" "$dir" "$status"

	while read -r path version; do
		case "$path" in
		modernc.org/libc | go.lsp.dev/* | github.com/bufbuild/buf) ;;
		*) assert_reported "$name" "$dir" go "$path" "$version" ;;
		esac
	done < <(go_requirements "${repo}/go.mod")
	assert_reported "$name" "$dir" go-toolchain go "$(awk '/^go [0-9]/ { print $2 }' "${repo}/go.mod")"
	assert_reported "$name" "$dir" linter github.com/golangci/golangci-lint/v2 \
		"$(sed -n 's/^GOLANGCI_LINT_VERSION := //p' "${repo}/Makefile")"
	assert_reported "$name" "$dir" linter github.com/securego/gosec/v2 "$(sed -n 's/^GOSEC_VERSION := //p' "${repo}/Makefile")"
	while read -r path version; do
		[[ "$path" == typescript ]] || assert_reported "$name" "$dir" npm "$path" "$version"
	done < <(jq -r '(.dependencies // {}) + (.devDependencies // {}) | to_entries[] | "\(.key) \(.value)"' "${repo}/web/package.json")
	while read -r path version; do
		assert_reported "$name" "$dir" action "$path" "$version"
	done < <(real_workflow_pins "$repo")
	assert_reported "$name" "$dir" buf buf.build/googleapis/googleapis "$(real_buf_pin "$repo")"
	assert_reported "$name" "$dir" image postgres \
		"$(sed -n 's/^readonly PG_IMAGE="postgres:\([^"]*\)"$/\1/p' "${repo}/scripts/integration.sh")"
	assert_reported "$name" "$dir" bitwarden bw "$(sed -n 's/^.*bwVersion *= *"\([^"]*\)".*$/\1/p' "${repo}/internal/cli/bwpin_gen.go")"
	assert_reported "$name" "$dir" npm npm-check-updates \
		"$(sed -n 's/^readonly NCU_VERSION="\([^"]*\)"$/\1/p' "${repo}/scripts/update-deps.sh")"
	assert_reported "$name" "$dir" node node "$(sed -n 's/^ *node-version: *\([^ #]*\).*$/\1/p' "${repo}/.github/workflows/ci.yml")"
	assert_reported "$name" "$dir" image golang \
		"$(sed -n 's/^FROM golang:\([^ ]*\) AS builder$/\1/p' "${repo}/Dockerfile")"
	assert_reported "$name" "$dir" image alpine "$(sed -n 's|^FROM alpine:\([^ ]*\)$|\1|p' "${repo}/Dockerfile")"
}

# real_workflow_pins prints `owner/repo vX.Y.Z` for each action the copied
# real workflows pin by commit.
# Args: repository path.
# Returns 0 and prints the pins.
real_workflow_pins() {
	grep -ho 'uses: [A-Za-z0-9_.-]*/[A-Za-z0-9_.-]*@[0-9a-f]\{40\} # v[0-9.]*' "$1/.github/workflows/"* |
		sed 's/^uses: \([^@]*\)@[0-9a-f]* # \(v.*\)$/\1 \2/' | LC_ALL=C sort -u
}

# real_buf_pin prints the registry commit the copied real buf.yaml pins.
# Args: repository path.
# Returns 0 and prints the commit.
real_buf_pin() {
	sed -n 's|^ *- buf.build/googleapis/googleapis:\([0-9a-f]*\).*$|\1|p' "$1/buf.yaml"
}

# write_real_fixtures writes a fixture set over the copied real files that has
# a newer, old-enough release of every pin they hold.
# Args: case directory.
# Returns 0 on success.
write_real_fixtures() {
	local dir="$1" repo="$1/repo" action _
	go_requirements "${repo}/go.mod" | cut -d' ' -f1 >"${dir}/imports.txt"
	{
		# buf has to list the version its hold names.
		printf 'github.com/bufbuild/buf v1.74.0 2026-10-14T16:49:57Z\n'
		go_requirements "${repo}/go.mod" | awk '{ print $1, "v999.0.0", "2026-11-01T00:00:00Z" }'
		printf '%s v999.0.0 2026-11-01T00:00:00Z\n' github.com/golangci/golangci-lint/v2 github.com/securego/gosec/v2
		printf 'go 1.999.0 2026-11-01T00:00:00Z\n'
	} >"${dir}/updates.txt"
	jq -r '(.dependencies // {}) + (.devDependencies // {}) | keys[] | "\(.) 999.0.0 2026-11-01T00:00:00Z"' \
		"${repo}/web/package.json" >"${dir}/npm-updates.txt"
	while read -r action _; do
		write_releases "${dir}/releases" "$action" "$(release v999.0.0 2026-11-01T00:00:00Z)"
	done < <(real_workflow_pins "$repo")
	write_history "$dir" "ffffffffffffffffffffffffffffffff 2026-11-01T00:00:00Z" \
		"$(real_buf_pin "$repo") 2026-01-01T00:00:00Z" >/dev/null
	write_pg_tags "$dir" "99-alpine ${PG19} 2026-11-01T00:00:00Z" >/dev/null
	printf '%s\n' "2099.1.0 2026-11-01T00:00:00Z" >"${dir}/bw-releases.txt"
	printf '%s\n' "npm-check-updates 999.0.0 2026-11-01T00:00:00Z" >>"${dir}/npm-updates.txt"
	write_node_index "$dir" "v99.0.0 Future 2026-11-01" >/dev/null
	write_releases "${dir}/releases" nodejs/node "$(release v99.0.0 2026-11-01T00:00:00Z)"
	write_hub_tags "${dir}/golang-tags.json" "1.999.0-alpine ${GOLANG_1274} 2026-11-01T00:00:00Z" >/dev/null
	write_hub_tags "${dir}/alpine-tags.json" "99.0.0 ${ALPINE_3244} 2026-11-01T00:00:00Z" >/dev/null
}

# ─── The Makefile's install fallback ────────────────────────────────────────

# case_makefile_install_pinned: the Makefile's install_pinned recipe installs
# the pinned version, falls back with a warning to a usable binary already
# there when the install fails, and fails when there is none.
# Returns 0 always.
case_makefile_install_pinned() {
	local name="makefile_install_pinned" variant dir work make_tool status
	make_tool="$(type -P make)" || die "make is required"
	for variant in installs fails_with_binary fails_without_binary; do
		dir="$(new_case "${name}_${variant}")"
		work="${dir}/work"
		mkdir -p -- "${work}/bin/tools"
		cp -- "${REPO_DIR}/Makefile" "${work}/Makefile"
		# shellcheck disable=SC2016 # make expands $(call ...), not the shell
		printf 'probe:\n\t$(call install_pinned,example.com/cmd/probe,v1.2.3)\n' >"${work}/probe.mk"
		if [[ "$variant" == fails_with_binary ]]; then
			printf '#!/bin/sh\necho v1.0.0\n' >"${work}/bin/tools/probe"
			chmod -- 755 "${work}/bin/tools/probe"
		fi
		status=0
		env -i PATH="${MAKE_STUB_DIR}:${SYS_DIR}" FAKE_INSTALL="${variant%%_*}" \
			"$make_tool" -C "$work" -f Makefile -f probe.mk probe >"${dir}/stdout" 2>"${dir}/stderr" || status=$?
		check_install "${name} (${variant})" "$variant" "$dir" "$status"
	done
}

# check_install holds one install_pinned run to its variant's outcome.
# Args: label, variant, case directory, make's exit status.
# Returns 0 always; records a failure through fail.
check_install() {
	local label="$1" variant="$2" dir="$3" status="$4" probe="$3/work/bin/tools/probe" ran=""
	if [[ -x "$probe" ]]; then
		ran="$("$probe")"
	fi
	case "$variant" in
	installs)
		[[ "$status" -eq 0 && "$ran" == v1.2.3 ]] || fail "${label}: make exited ${status} and the binary says '${ran}', want 0 and v1.2.3"
		;;
	fails_with_binary)
		[[ "$status" -eq 0 && "$ran" == v1.0.0 ]] || fail "${label}: make exited ${status} and the binary says '${ran}', want 0 and v1.0.0"
		grep -q '^W: .*probe' "${dir}/stderr" || fail "${label}: no warning names the binary it fell back to"
		;;
	fails_without_binary)
		[[ "$status" -ne 0 && -z "$ran" ]] || fail "${label}: make exited ${status} with binary '${ran}', want a failure and none"
		;;
	esac
}

# ─── Entry point ────────────────────────────────────────────────────────────

# main runs every case and reports the tally.
# Returns 0 when every case passed; 1 otherwise.
main() {
	local case_name failures_before passed=0 failed=0
	command -v jq >/dev/null 2>&1 || die "jq is required"
	[[ -x "$SUBJECT" ]] || die "not executable: ${SUBJECT}"
	write_stubs
	write_defaults
	# shellcheck source=/dev/null
	. "$FAKE_LIB"

	local cases=(
		case_live_run_moves_every_pin
		case_dry_run_reports_every_pin
		case_dry_run_nothing_pending
		case_every_hold_logged_in_both_modes
		case_no_token_sends_no_authorization
		case_bad_arguments_stop
		case_missing_tool_stops
		case_young_module_from_tidy_stops
		case_go_step_stops_restore_go_files
		case_go_plan_stops
		case_live_outside_step_failures
		case_dry_outside_step_failures
		case_silent_host_stops
		case_go_line_hold_read_failure_stops
		case_builder_step_read_failure_stops
		case_linter_pin_drift_stops
		case_held_action_releases_logged
		case_releases_at_the_cutoff_are_young
		case_action_versions_compare_as_numbers
		case_action_tag_not_a_commit_stops
		case_action_pin_survives_rewrite_stops
		case_action_not_pinned_stops
		case_workflows_dir_without_files_stops
		case_local_actions_only
		case_rewrite_failure_leaves_no_work_file
		case_buf_never_moves_backwards
		case_buf_follows_the_label_back
		case_buf_pin_off_history_page
		case_buf_hostile_history_held
		case_hostile_answers_never_reach_report
		case_buf_yaml_without_pin_stops
		case_npm_holds_follow_the_list
		case_postgres_tags
		case_docker_hub_answer_not_json_stops
		case_postgres_pin_malformed_stops
		case_bad_report_line_stops_dry_run
		case_dry_run_reads_the_real_pin_files
		case_makefile_install_pinned
		case_cutoff_comes_from_the_clock
		case_clock_unreadable_stops
		case_ncu_pin_held
		case_node_held
		case_node_pin_must_be_exact
		case_builder_image_follows_the_go_line
		case_builder_image_held
		case_builder_empty_answer_holds_go_line
		case_runtime_image_moves
		case_runtime_image_held
		case_runtime_answer_unreadable_stops
		case_young_pins_warned
		case_tidied_go_line_followed
		case_tidied_go_line_held_stops
		case_node_quoted_pin
		case_image_pins_required
		case_answers_not_json_stop
		case_pin_surviving_rewrite_stops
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
