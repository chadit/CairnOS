#!/usr/bin/env bash
# Upgrade everything this repository pins that can be upgraded by a command,
# to the newest version that has been public for at least three days.
#
# It writes files and nothing else: no commit, no push, no tests. The operator
# reads the diff, runs `make test` and `make lint`, and decides what to keep.
# A bump that breaks the build is a normal outcome of running this.
#
# The three-day wait keeps a hijacked release out of the tree, since one is
# usually found and pulled within days. A version released after the cutoff is
# skipped for the newest one before it, and a version with no trustworthy
# release date is held and logged. The cutoff is the start of the run, read
# from date, less three days, in UTC. tools/releaseage dates the Go versions
# and the npm-check-updates pin. In a live run npm-check-updates --cooldown and
# npm --before date the npm versions, and in a dry run tools/releaseage does.
# tools/bwpin dates the Bitwarden CLI. This script dates GitHub releases, the
# Node releases GitHub publishes, buf registry commits, and image digests.
#
# Usage:
#   scripts/update-deps.sh            move every pin the rule allows
#   scripts/update-deps.sh --dry-run  report those moves, write no tracked file
#
# A dry run reads metadata only. It builds tools/releaseage from this tree, and
# runs no fetched tool, no npm, and no lifecycle script. Its stdout is one line
# per pending move, sorted, with five tab-separated fields, and nothing else:
#   kind  name  from  to  released
# kind is go, go-toolchain, linter, npm, node, action, buf, image, or bitwarden. name
# is a module, package, repository, or image. from and to are versions, commit
# hashes, or `<tag>@sha256:<digest>` image pins, matching
# ^[A-Za-z0-9@._+:-]{1,100}$. released is the UTC release time as
# YYYY-MM-DDTHH:MM:SSZ, before the cutoff for every kind. For a Go module or
# the toolchain it is the commit time the proxy's .info gives; the index's
# first-seen time is the second gate a Go version passes, and is not printed.
# Progress and warnings go to stderr. With nothing pending it prints no line
# and exits 0.
#
# GH_TOKEN, when set, authenticates the GitHub API calls this script and
# tools/bwpin make. The script takes it out of the environment at start, so no
# other tool it runs inherits it, and hands it to curl on stdin, never on a
# command line or in the log.
# -E carries the ERR trap into functions, where every command here runs.
set -Eeuo pipefail

trap 'echo "E: update-deps failed on line $LINENO" >&2' ERR

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
readonly REPO_ROOT

WORKFLOWS_DIR="$REPO_ROOT/.github/workflows"
readonly WORKFLOWS_DIR

PG_IMAGE_FILE="$REPO_ROOT/scripts/integration.sh"
readonly PG_IMAGE_FILE

# SELF is this script, which pins the npm-check-updates release it runs.
SELF="$REPO_ROOT/scripts/$(basename "${BASH_SOURCE[0]}")"
readonly SELF

# API_TOKEN keeps GH_TOKEN for the two callers that need it. It is not
# exported, and GH_TOKEN leaves the environment, so npx, npm's install scripts,
# buf, and the protoc plugins never see it.
API_TOKEN="${GH_TOKEN:-}"
unset GH_TOKEN
readonly API_TOKEN

readonly MAKEFILE="$REPO_ROOT/Makefile"
readonly CI_WORKFLOW="$WORKFLOWS_DIR/ci.yml"
readonly BUF_YAML="$REPO_ROOT/buf.yaml"
readonly DOCKERFILE="$REPO_ROOT/Dockerfile"

# MIN_AGE_SECONDS is how long a version has to have been public: three days.
readonly MIN_AGE_SECONDS=$((72 * 60 * 60))

# The Node releases: nodejs.org lists each with its LTS codename, and the
# release GitHub publishes for its tag dates it. nodejs.org's own date is the
# day its first file reached the dist server, which the publisher controls.
readonly NODE_INDEX="https://nodejs.org/dist/index.json"
readonly NODE_REPO="nodejs/node"

# ALPINE_TAGS names its order, newest push first, instead of relying on Docker
# Hub's default. A release pushes its new X.Y.Z tags and pushes the floating
# tags, such as latest, 3, and 3.24, again. An older X.Y.Z tag is not pushed
# again, so the newest releases lead this first page, which reaches back years.
readonly ALPINE_TAGS="https://hub.docker.com/v2/repositories/library/alpine/tags?page_size=100&ordering=last_updated"

# The linters install by module path at the version the Makefile pins, and
# ci.yml asks golangci-lint-action for the same golangci-lint version.
readonly GOLANGCI_LINT_MODULE="github.com/golangci/golangci-lint/v2"
readonly GOSEC_MODULE="github.com/securego/gosec/v2"

# buf v1.75.0 requires google.golang.org/protobuf at an untagged commit,
# v1.36.13-0.20261016172727-e9ee2a76ab8e. protobuf is also the product's own
# runtime dependency, so following buf there would ship an untagged protobuf.
# v1.74.0 requires the tagged v1.36.12. Lift the hold once a buf release
# requires a tagged protobuf again, which needs protobuf to tag v1.36.13 or
# later and buf to move to it.
readonly BUF_MODULE="github.com/bufbuild/buf"
readonly BUF_HOLD="v1.74.0"

# The buf registry dependency buf.yaml pins by commit, and how many commits of
# its label history to read: googleapis publishes a few a year, so one page
# reaches back far past three days.
readonly BSR_DEP="buf.build/googleapis/googleapis"
readonly BSR_LABEL="main"
readonly BSR_PAGE_SIZE=20

# npm-check-updates runs through npx, which would otherwise fetch its newest
# release, younger than the cutoff or not, on every run. Move this by hand.
readonly NCU_VERSION="23.1.1"

# npm packages held at their package.json pin on every run, each with the
# dependant and peer range that hold it and what lifts the hold.
# typescript: typescript-eslint 8.71.2 through 8.74.0 declares the peer
# typescript ">=4.8.4 <6.1.0", and 6.0.3 is the newest release under it. Lift
# it once a typescript-eslint that admits typescript 7 is past the cutoff.
readonly -a NPM_HOLDS=(typescript)

# CURL_LIMITS bound every request this script sends: 15 seconds to connect,
# the TLS handshake included, and two minutes for the whole answer. The largest
# answer is a page of a hundred GitHub releases, a few megabytes, and a server
# that stops answering has to stop the run instead of holding it silent.
readonly -a CURL_LIMITS=(--connect-timeout 15 --max-time 120)

# CURL_TIMED_OUT is the status curl exits with when a limit runs out.
readonly CURL_TIMED_OUT=28

# TOO_YOUNG_EXIT is the status `releaseage check` exits with when the graph
# holds a version the rule refuses, as against any other failure.
readonly TOO_YOUNG_EXIT=3

# RELEASE_TIME is the form every release time takes once fractions of a second
# are trimmed. A registry answer in any other shape is held, never used.
readonly RELEASE_TIME='^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$'

# DRY_RUN is true for --dry-run. SCRATCH holds the module graphs, the plan, the
# dry run's report, and the age checker's binary, and goes away on exit.
# GO_FILES_SAVED is true from the copies of go.mod and go.sum to the module
# check that passes, and while it is, the EXIT trap puts both files back.
DRY_RUN=false
GO_FILES_SAVED=false
SCRATCH=""
RELEASEAGE=""
CUTOFF=""
GO_PLAN=""
PENDING=""

# WORK holds a rewritten file while sed produces it, and is cleared once the
# rewrite lands. It is a file rather than a directory so the EXIT trap has one
# thing to remove, and it sits beside its target so replacing it is a rename on
# the same filesystem rather than a truncate and copy.
WORK=""

# info logs a progress line on stderr, which leaves stdout to the git status
# report at the end, or to the dry run's report. Returns 0.
info() { echo "I: $*" >&2; }

# warn logs something the operator should look at that does not stop the run.
# Returns 0.
warn() { echo "W: $*" >&2; }

# die logs why the run cannot go on and stops it. Exits 1, never returns.
die() {
	echo "E: $*" >&2
	exit 1
}

# cleanup puts go.mod and go.sum back when the Go step stopped before its
# module check passed, since nothing has age-checked what they hold then. It
# also removes the scratch file and directory on every exit path, including a
# failure part way through a rewrite. Returns 0.
cleanup() {
	if [[ "$GO_FILES_SAVED" == true ]]; then
		cp -p -- "$SCRATCH/go.mod" "$REPO_ROOT/go.mod"
		cp -p -- "$SCRATCH/go.sum" "$REPO_ROOT/go.sum"
		warn "the Go step stopped before its module check passed, so go.mod and go.sum are back as they were"
	fi

	if [[ -n "$WORK" ]]; then
		rm -f -- "$WORK"
	fi

	if [[ -n "$SCRATCH" ]]; then
		rm -rf -- "$SCRATCH"
	fi
}

trap cleanup EXIT

# dry_run reports whether this run only reports. Returns 0 for a dry run.
dry_run() { [[ "$DRY_RUN" == true ]]; }

# parse_args reads the one flag this takes. Returns 0 or dies.
parse_args() {
	case "$#:${1:-}" in
	0:) ;;
	1:--dry-run) DRY_RUN=true ;;
	*) die "usage: scripts/update-deps.sh [--dry-run]" ;;
	esac
}

# require_tools stops before the first step when something is missing. A step
# that fails later leaves the steps before it applied, which `git status`
# lists, except that a Go step stopped before its module check passed has
# go.mod and go.sum put back. A dry run needs only what reads metadata.
# Returns 0 or dies.
require_tools() {
	local tool
	local -a tools=(go curl jq date)

	if ! dry_run; then
		tools+=(make npm npx git)
	fi

	for tool in "${tools[@]}"; do
		command -v "$tool" >/dev/null 2>&1 || die "$tool is required and is not on PATH"
	done
}

# prepare builds the age checker before any module moves, so every step judges
# with the code in this tree rather than code the update fetched, and takes
# the one cutoff the whole run shares. Returns 0 or dies.
prepare() {
	SCRATCH="$(mktemp -d)"
	RELEASEAGE="$SCRATCH/releaseage"
	GO_PLAN="$SCRATCH/go-plan.txt"
	PENDING="$SCRATCH/pending.txt"
	: >"$PENDING"

	info "building tools/releaseage from this tree"
	go build -o "$RELEASEAGE" ./tools/releaseage
	CUTOFF="$(cutoff_time)"
	[[ "$CUTOFF" =~ $RELEASE_TIME ]] || die "date gave no cutoff in the form ${RELEASE_TIME}: ${CUTOFF}"
	info "taking only versions released before $CUTOFF"
}

# cutoff_time prints the start of the run less MIN_AGE_SECONDS, in UTC, as RFC
# 3339 with a Z, to the second. GNU date reads an epoch with -d @<seconds> and
# BSD date with -r <seconds>, and only GNU date answers --version. Returns
# non-zero when date does not give the time.
cutoff_time() {
	local now
	now="$(date -u +%s)" || return
	[[ "$now" =~ ^[0-9]+$ ]] || return 1
	if date --version >/dev/null 2>&1; then
		date -u -d "@$((now - MIN_AGE_SECONDS))" +%Y-%m-%dT%H:%M:%SZ
	else
		date -u -r "$((now - MIN_AGE_SECONDS))" +%Y-%m-%dT%H:%M:%SZ
	fi
}

# record adds the dry run's report lines for one kind of pin. Each line it is
# given is `<name> <from> <to> <released>`, split by spaces or tabs, and lands
# tab-separated behind the kind. Returns 0.
record() {
	local kind="$1" lines="$2"

	if [[ -n "$lines" ]]; then
		awk -v kind="$kind" 'BEGIN { OFS = "\t" } { $1 = $1; print kind, $0 }' <<<"$lines" >>"$PENDING"
	fi
}

# pin_to_requirements sets each requirement of module $1 that starts with $2
# to the version $1's selected release names, undoing what the planned get did
# to it. $2 is a module path ending in @ or a path prefix ending in /. Matching
# nothing dies, so a hold nobody needs gets noticed and dropped. Returns 0 or
# dies.
pin_to_requirements() {
	local requirer="$1" prefix="$2" version requirements requirement
	local -a pins=()

	version="$(go list -m -f '{{.Version}}' "$requirer")"
	requirements="$(go mod graph | awk -v node="${requirer}@${version}" -v prefix="$prefix" \
		'$1 == node && index($2, prefix) == 1 { print $2 }')"
	[[ -n "$requirements" ]] || die "${requirer}@${version} requires nothing under ${prefix}, so its hold can go"

	while IFS= read -r requirement; do
		pins+=("$requirement")
	done <<<"$requirements"

	go get "${pins[@]}"
	info "held ${pins[*]} at what ${requirer}@${version} requires"
}

# planned_modules prints the modules `go get -u -t ./...` and `go get -u tool`
# would move: each one that provides a package the tree, its tests, or a tool
# directive builds. libc and go.lsp.dev are left out, because they follow what
# sqlite and buf require, and pin_to_requirements sets them after the get.
# Returns non-zero when go list fails.
planned_modules() {
	local format='{{with .Module}}{{if not .Main}}{{.Path}}{{end}}{{end}}'

	{
		go list -mod=readonly -deps -test -f "$format" ./...
		go list -mod=readonly -deps -f "$format" tool
	} | awk 'NF && $0 != "modernc.org/libc" && index($0, "go.lsp.dev/") != 1' | sort -u
}

# makefile_pin prints the version the Makefile assigns to variable $1. Returns
# 0 or dies.
makefile_pin() {
	local variable="$1" version

	version="$(sed -n "s/^${variable} := \(v[0-9][0-9.]*\)$/\1/p" "$MAKEFILE")"
	[[ -n "$version" ]] || die "the Makefile pins no ${variable}"
	printf '%s\n' "$version"
}

# hold_buf caps buf at BUF_HOLD in the go list records, so the plan never
# offers a newer buf and a dry run reports the move the live run makes. A hold
# on a module nothing builds, or at a version buf does not list, stops the run.
# Returns jq's status.
hold_buf() {
	info "held ${BUF_MODULE} at ${BUF_HOLD}; the comment on BUF_HOLD in this script says why"
	jq -s --arg module "$BUF_MODULE" --arg hold "$BUF_HOLD" '
		if all(.[]; .Path != $module) then error("nothing builds \($module), so its hold can go") else . end
		| .[]
		| if .Path != $module then .
		  elif (.Versions | index($hold)) == null then error("\($module) lists no \($hold)")
		  else (.Versions |= .[: index($hold) + 1])
		    | .Update = (if .Version == $hold then null else {Version: $hold} end)
		  end'
}

# go_plan writes to GO_PLAN the newest allowed version of every module
# `go get -u` would consider, of both linters, and of the toolchain line. It is
# one call, because each call reads three days of the module index. Returns 0
# or dies.
go_plan() {
	local listed module golangci_lint gosec go_line
	local -a modules=()

	listed="$(planned_modules)"
	while IFS= read -r module; do
		modules+=("$module")
	done <<<"$listed"

	golangci_lint="$(makefile_pin GOLANGCI_LINT_VERSION)"
	gosec="$(makefile_pin GOSEC_VERSION)"
	go_line="$(go list -mod=readonly -m -f '{{.GoVersion}}')"

	{
		go list -mod=readonly -m -u -versions -json "${modules[@]}"
		go list -mod=readonly -m -u -versions -json "${GOLANGCI_LINT_MODULE}@${golangci_lint}" "${GOSEC_MODULE}@${gosec}"
	} | hold_buf | "$RELEASEAGE" plan -cutoff "$CUTOFF" -go "$go_line" >"$GO_PLAN"
}

# plan_lines prints the plan's lines for the Go toolchain, the linters, or the
# modules, as $1 says. Returns 0.
plan_lines() {
	awk -v part="$1" -v lint="$GOLANGCI_LINT_MODULE" -v sec="$GOSEC_MODULE" '
		$1 == "go" { if (part == "toolchain") print; next }
		$1 == lint || $1 == sec { if (part == "linters") print; next }
		part == "modules" { print }' "$GO_PLAN"
}

# go_line_after prints the go line go.mod carries once the Go step is done. A
# dry run leaves go.mod alone, so there it is the line the plan moves to, if
# any. Returns non-zero when go list fails.
go_line_after() {
	local toolchain next
	toolchain="$(plan_lines toolchain)"
	if dry_run && [[ -n "$toolchain" ]]; then
		read -r _ _ next _ <<<"$toolchain"
		printf '%s\n' "$next"
		return
	fi
	go list -mod=readonly -m -f '{{.GoVersion}}'
}

# builder_hold_reason prints why the Dockerfile's builder could not follow go
# line $1, and nothing when golang:$1-alpine is allowed. The official golang
# images set GOTOOLCHAIN=local, so a builder older than the go line fails the
# build, and the go line moves only where the builder can follow. Returns 0,
# or non-zero when Docker Hub can't be read.
builder_hold_reason() {
	local verdict status
	# A caller reads this through $(...), where bash drops errexit, so a failed
	# read has to be returned rather than taken as a reason to hold.
	verdict="$(builder_verdict "$1")" || return
	read -r status _ <<<"$verdict"
	case "$status" in
	allowed) ;;
	young) printf '%s\n' "was last pushed after the cutoff" ;;
	missing) printf '%s\n' "is not on Docker Hub" ;;
	malformed) printf '%s\n' "has a malformed digest or push time on Docker Hub" ;;
	# A read that failed has already returned above, so the only way here is
	# an empty answer, on which jq prints nothing.
	*) printf '%s\n' "could not be judged, because Docker Hub's answer was empty" ;;
	esac
}

# hold_go_line_for_builder takes the toolchain move out of the plan, and logs
# why, when the Dockerfile's builder could not follow the go line there.
# Returns 0 or dies.
hold_go_line_for_builder() {
	local toolchain current next reason
	toolchain="$(plan_lines toolchain)"
	[[ -n "$toolchain" ]] || return 0

	read -r _ current next _ <<<"$toolchain"
	reason="$(builder_hold_reason "$next")"
	[[ -n "$reason" ]] || return 0

	info "held the go line at ${current}: golang:${next}-alpine ${reason}, so the Dockerfile's builder could not follow it to ${next}"
	awk '$1 != "go"' "$GO_PLAN" >"${GO_PLAN}.held"
	mv -- "${GO_PLAN}.held" "$GO_PLAN"
}

# check_tidied_go_line stops the run when go mod tidy moved the go line past $1,
# the line the plan left, to one the Dockerfile's builder can't follow. A
# module that requires a newer Go raises it there, out of the plan's sight, so
# a dry run can't see this. Returns 0 or dies, and dying puts go.mod and go.sum
# back.
check_tidied_go_line() {
	local planned="$1" tidied reason
	tidied="$(go list -mod=readonly -m -f '{{.GoVersion}}')"
	if [[ "$tidied" == "$planned" ]]; then
		return 0
	fi

	reason="$(builder_hold_reason "$tidied")"
	if [[ -n "$reason" ]]; then
		die "go mod tidy moved the go line from ${planned} to ${tidied}, which a module requires, and golang:${tidied}-alpine ${reason}, so the Dockerfile's builder could not follow it"
	fi
	info "go mod tidy moved the go line from ${planned} to ${tidied}, which a module requires, and the builder can follow it"
}

# update_go_modules moves the module graph, the tool directives, and the
# toolchain line to the plan, holds what follows its requirer, and then checks
# the graph module resolution produced. Returns 0 or dies.
update_go_modules() {
	local before="$SCRATCH/graph-before.json" after="$SCRATCH/graph-after.json"
	local modules toolchain module next check_status planned
	local -a pins=()

	info "planning Go module, tool, linter, and toolchain moves"
	go list -mod=readonly -m -json all >"$before"
	go_plan
	hold_go_line_for_builder

	modules="$(plan_lines modules)"
	toolchain="$(plan_lines toolchain)"

	if dry_run; then
		# A live run sets these two holds with a go get below, and logs them there.
		info "held modernc.org/libc at what modernc.org/sqlite requires"
		info "held the go.lsp.dev modules at what ${BUF_MODULE} requires"
		record go "$modules"
		record go-toolchain "$toolchain"
		return
	fi

	while read -r module _ next _; do
		[[ -z "$module" ]] || pins+=("${module}@${next}")
	done <<<"$modules"

	# Kept so a graph nobody age-checked can be put back, rather than left in
	# the tree, whichever command below stops the run.
	cp -p -- "$REPO_ROOT/go.mod" "$SCRATCH/go.mod"
	cp -p -- "$REPO_ROOT/go.sum" "$SCRATCH/go.sum"
	GO_FILES_SAVED=true

	if ((${#pins[@]} > 0)); then
		info "upgrading ${#pins[@]} Go modules"
		go get "${pins[@]}"
	fi

	# modernc.org/sqlite tells downstream modules to require exactly the libc
	# its own go.mod lists. buf 1.73 stopped building once go.lsp.dev/protocol
	# reached v1, and jsonrpc2 and uri move with it, so the whole go.lsp.dev
	# family stays where buf's go.mod puts it.
	pin_to_requirements modernc.org/sqlite modernc.org/libc@
	pin_to_requirements "$BUF_MODULE" go.lsp.dev/

	if [[ -n "$toolchain" ]]; then
		read -r _ _ next _ <<<"$toolchain"
		info "moving the Go toolchain line to $next"
		go get "go@${next}"
	fi

	planned="$(go list -mod=readonly -m -f '{{.GoVersion}}')"
	info "tidying go.mod and go.sum"
	go mod tidy
	check_tidied_go_line "$planned"

	go list -mod=readonly -m -json all >"$after"
	info "checking the release dates of the module versions that resolution produced"
	# check reads the module index again from the cutoff rather than reusing
	# the plan's read. A version an index read does not see passes as old, so
	# an entry that reached the feed after the plan's read would be accepted,
	# and the feed is not documented to only append.
	check_status=0
	"$RELEASEAGE" check -cutoff "$CUTOFF" "$before" "$after" || check_status=$?
	case "$check_status" in
	0) GO_FILES_SAVED=false ;;
	"$TOO_YOUNG_EXIT") die "module resolution pulled in a version released after $CUTOFF or with no release date, see above" ;;
	*) die "the module check could not finish, see its error above" ;;
	esac
}

# bsr_history prints the label history of BSR_DEP, newest first: each commit the
# label has pointed at, with the time the registry created it. Returns 0 or
# dies.
bsr_history() {
	local path="${BSR_DEP#buf.build/}" request

	request="$(jq -nc --arg owner "${path%%/*}" --arg module "${path#*/}" --arg label "$BSR_LABEL" \
		--argjson size "$BSR_PAGE_SIZE" \
		'{pageSize: $size, labelRef: {name: {owner: $owner, module: $module, label: $label}}}')"

	fetch -fsSL -X POST -H 'Content-Type: application/json' -H 'Connect-Protocol-Version: 1' \
		-d "$request" "https://buf.build/buf.registry.module.v1.LabelService/ListLabelHistory"
}

# bsr_verdicts prints `invalid <entry> <id>` per history entry with a malformed
# id or create time, the id as JSON so it stays one line. Then `unknown` when
# the pin, $1, is off the page, or `allowed <commit> <created>` for the latest
# entry made before the cutoff, if newer than the pin. Returns non-zero when
# the history can't be read.
bsr_verdicts() {
	local current="$1" history

	# A caller reads this through $(...), where bash drops errexit, so a failed
	# fetch has to be returned rather than read as an empty history.
	history="$(bsr_history)" || return

	# The most recent entry rather than the newest-created, so a label moved
	# back off a bad commit stays moved back.
	jq -r --arg current "$current" --arg cutoff "$CUTOFF" --arg form "$RELEASE_TIME" '
		def created: .commit.createTime | tostring | sub("\\.[0-9]+Z$"; "Z");
		def valid: (.commit.id | tostring | test("^[0-9a-f]{32}$")) and (created | test($form));
		[.values[]] as $history
		| ($history | map(.commit.id) | index($current)) as $pinned
		| ($history | to_entries[] | select(.value | valid | not) | "invalid \(.key) \(.value.commit.id | tojson)"),
		  if $pinned == null then "unknown"
		  else ([$history | to_entries[] | select(.value | valid) | select(.value | created < $cutoff)] | first) as $pick
		    | if $pick == null or $pinned <= $pick.key then empty
		      else "allowed \($pick.value.commit.id) \($pick.value | created)" end
		  end' <<<"$history"
}

# update_buf moves the registry dependency buf.yaml pins to the newest commit
# the rule allows, then regenerates, since a googleapis bump or a new plugin
# can change what the plugins write. Returns 0 or dies.
update_buf() {
	local current verdicts status commit created

	info "checking the buf registry dependency"
	current="$(sed -n "s|^ *- ${BSR_DEP}:\([0-9a-f]*\)\( #.*\)\{0,1\}$|\1|p" "$BUF_YAML")"
	[[ "$current" =~ ^[0-9a-f]{32}$ ]] || die "buf.yaml does not pin ${BSR_DEP} to a commit"

	verdicts="$(bsr_verdicts "$current")"
	while read -r status commit created; do
		case "$status" in
		invalid) info "held ${BSR_DEP} history entry ${commit}: its commit id or create time is malformed: ${created}" ;;
		unknown) info "held ${BSR_DEP} at ${current}: the pin is not in the label's last ${BSR_PAGE_SIZE} commits, so newer and older can't be told apart" ;;
		esac
	done <<<"$verdicts"

	read -r status commit created <<<"$(awk '$1 == "allowed"' <<<"$verdicts")"
	if [[ "$status" != allowed ]]; then
		info "${BSR_DEP} stays at ${current}"
	fi

	if dry_run; then
		[[ "$status" != allowed ]] || record buf "${BSR_DEP} ${current} ${commit} ${created}"
		return
	fi

	if [[ "$status" == allowed ]]; then
		rewrite_file "$BUF_YAML" "s|${BSR_DEP}:${current}|${BSR_DEP}:${commit}|"
		go tool buf dep update
		info "${BSR_DEP} ${current} -> ${commit}, created ${created}"
	fi

	info "regenerating protobuf code"
	make proto
}

# cooldown_minutes prints how long ago the cutoff was, rounded up to whole
# minutes in the form npm-check-updates takes, so its window starts no later
# than the run's cutoff. Returns jq's status.
cooldown_minutes() {
	jq -nr --arg cutoff "$CUTOFF" '(now - ($cutoff | fromdate)) / 60 | ceil | "\(.)m"'
}

# npm_before prints the latest publish time npm may take. npm's --before admits
# a version published at that very instant, while every other check here
# treats the cutoff itself as young, so this is one millisecond earlier: the
# registry records times to the millisecond. Returns jq's status.
npm_before() {
	jq -nr --arg cutoff "$CUTOFF" '$cutoff | fromdate - 1 | todate | sub("Z$"; ".999Z")'
}

# drop_npm_holds removes the packages NPM_HOLDS names from releaseage's npm
# lines on stdin. Returns awk's status.
drop_npm_holds() {
	awk -v holds="${NPM_HOLDS[*]+${NPM_HOLDS[*]}}" 'BEGIN { split(holds, list, " "); for (i in list) held[list[i]] = 1 } !($1 in held)'
}

# update_web rewrites web/package.json to the newest versions the rule allows,
# then moves the packages those pull in. Each entry is an exact version, so ncu
# has to move it. `npm update` lifts the lockfile's transitive packages as far
# as their dependants accept, so a fix deep in the tree arrives. Returns 0 or
# dies.
update_web() {
	local pending cooldown before package
	local -a reject=()

	info "checking web dependencies"
	# The ${...+...} form keeps an empty list usable under bash 3.2's set -u.
	for package in ${NPM_HOLDS[@]+"${NPM_HOLDS[@]}"}; do
		info "held npm package ${package} at its package.json pin; NPM_HOLDS in this script says why"
	done

	# What npm update would pick needs npm's own resolver, so a dry run reports
	# the package.json moves alone.
	if dry_run; then
		pending="$("$RELEASEAGE" npm -cutoff "$CUTOFF" "$REPO_ROOT/web/package.json")"
		record npm "$(drop_npm_holds <<<"$pending")"
		return
	fi

	cooldown="$(cooldown_minutes)"
	before="$(npm_before)"
	if ((${#NPM_HOLDS[@]} > 0)); then
		reject=(--reject "$(
			IFS=,
			printf '%s' "${NPM_HOLDS[*]}"
		)")
	fi

	(
		cd "$REPO_ROOT/web" || die "cannot enter $REPO_ROOT/web"
		# --peer holds a package at the newest version its dependants accept;
		# typescript-eslint caps typescript, and npm install refuses the tree past it.
		npx --yes "npm-check-updates@${NCU_VERSION}" -u --peer --cooldown "$cooldown" ${reject[@]+"${reject[@]}"}
		# --before holds both npm steps to versions published before the cutoff.
		npm install --before="$before"
		npm update --before="$before"
	)
}

# update_ncu moves NCU_VERSION, the npm-check-updates release update_web runs,
# to the newest one published before the cutoff. tools/releaseage dates it from
# the npm registry and logs each newer release it holds or skips. The move
# takes effect on the next run. Returns 0 or dies.
update_ncu() {
	local manifest="$SCRATCH/ncu-package.json" move name current next released

	info "checking the npm-check-updates pin"
	jq -n --arg version "$NCU_VERSION" '{dependencies: {"npm-check-updates": $version}}' >"$manifest"
	move="$("$RELEASEAGE" npm -cutoff "$CUTOFF" "$manifest")"
	if [[ -z "$move" ]]; then
		info "npm-check-updates stays at ${NCU_VERSION}"
		return
	fi

	if dry_run; then
		record npm "$move"
		return
	fi

	read -r name current next released <<<"$move"
	rewrite_file "$SELF" "s|^readonly NCU_VERSION=\"${current}\"$|readonly NCU_VERSION=\"${next}\"|"
	if grep -qF "NCU_VERSION=\"${current}\"" "$SELF"; then
		die "an NCU_VERSION=\"${current}\" line survived the rewrite of ${SELF##*/}"
	fi

	info "${name} ${current} -> ${next}, published ${released}"
}

# fetch runs curl under CURL_LIMITS with the arguments it is given, the last
# of them the URL. curl -s prints nothing of its own, so a failed request, one
# that ran out of time included, stops the run with an error naming the host.
# Returns 0 or dies.
fetch() {
	local url="${*: -1}" host status=0
	host="${url#*://}"
	host="${host%%/*}"

	curl "${CURL_LIMITS[@]}" "$@" || status=$?
	case "$status" in
	0) ;;
	"$CURL_TIMED_OUT") die "${host} did not answer within the time limit, curl exit ${status}" ;;
	*) die "the request to ${host} failed, curl exit ${status}" ;;
	esac
}

# github_api prints one GitHub API response, as $2 or JSON. The token goes to
# curl as config on stdin rather than as an argument, where any user on the
# host could read it in the process list. Returns 0 or dies.
github_api() {
	local path="$1" accept="${2:-application/vnd.github+json}"

	{
		if [[ -n "$API_TOKEN" ]]; then
			printf 'header = "Authorization: Bearer %s"\n' "$API_TOKEN"
		fi
	} | fetch -fsSL -K - -H "Accept: ${accept}" "https://api.github.com/${path}"
}

# rewrite_file applies one sed expression to a file. The scratch file starts as
# a copy so it carries the target's own mode, and lands by rename, so an
# interrupted run leaves the previous file whole. Returns 0 or dies.
rewrite_file() {
	local file="$1" expression="$2" rewritten

	rewritten="$(mktemp "${file}.XXXXXX")"
	WORK="$rewritten"

	cp -p -- "$file" "$rewritten"
	sed "$expression" "$file" >"$rewritten"
	mv -- "$rewritten" "$file"

	WORK=""
}

# workflow_actions prints each distinct action the workflow files $@ use, as
# `owner/repo <commit> <version>`, so an action three jobs share costs one
# lookup. Each has to be pinned as `owner/repo@<40-hex commit> # vX.Y.Z`: CI
# runs whatever a movable tag points at, whatever this script decided. Returns
# non-zero when a workflow can't be read or names an action any other way.
workflow_actions() {
	awk '
		/^[[:space:]]*(- )?uses: / && !/uses: \.\// {
			pinned = match($0, /uses: [A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+@[0-9a-f]+ # v[0-9]+\.[0-9]+\.[0-9]+$/)
			if (pinned) {
				split(substr($0, RSTART + 6), field, /[@ ]/)
				pinned = length(field[2]) == 40
			}
			if (!pinned) {
				printf "E: %s:%d is not pinned to a commit: %s\n", FILENAME, FNR, $0 > "/dev/stderr"
				failed = 1
				next
			}
			print field[1], field[2], field[4]
		}
		END { exit failed }' "$@" | sort -u
}

# RELEASE_FILTER sorts finished vX.Y.Z releases newer than $current into
# `undated`, `young` at or after $cutoff, and `mutable` for an older release
# not marked immutable, whose tag can move while its date stays put. Each line
# is `<verdict> <tag> <published>`. Last comes `allowed`, the highest immutable
# release older than $cutoff.
# shellcheck disable=SC2016 # jq expands $current and $cutoff, not the shell
readonly RELEASE_FILTER='
	def numbers: ltrimstr("v") | split(".") | map(tonumber);
	def published: .published_at // "" | sub("\\.[0-9]+Z$"; "Z");
	[.[] | select((.draft | not) and (.prerelease | not))
		| select(.tag_name | test("^v[0-9]+\\.[0-9]+\\.[0-9]+$"))
		| select((.tag_name | numbers) > ($current | numbers))]
	| (.[] | select(published == "") | "undated \(.tag_name)"),
	  (.[] | select(published != "" and published >= $cutoff) | "young \(.tag_name) \(published)"),
	  (.[] | select(published != "" and published < $cutoff and .immutable != true)
		| "mutable \(.tag_name) \(published)"),
	  ([.[] | select(published != "" and published < $cutoff and .immutable == true)] | max_by(.tag_name | numbers)
		| select(. != null) | "allowed \(.tag_name) \(published)")'

# update_action moves one action to its highest immutable release published
# before the cutoff, pinned to the commit that release's tag names, in the
# workflow files after its first three arguments. It never moves an action
# backwards, and logs each newer release it passes over. Returns 0 or dies.
update_action() {
	local repo="$1" commit="$2" current="$3" releases verdicts status tag published next file
	shift 3

	releases="$(github_api "repos/${repo}/releases?per_page=100")"
	verdicts="$(jq -r --arg current "$current" --arg cutoff "$CUTOFF" "$RELEASE_FILTER" <<<"$releases")"

	while read -r status tag published; do
		case "$status" in
		undated) info "held $repo $tag: the release has no publish date" ;;
		young) info "skipped $repo $tag: published $published, after the cutoff" ;;
		mutable) info "held $repo $tag: the release is not immutable, so its tag can name a newer commit than its date of $published" ;;
		esac
	done <<<"$verdicts"

	read -r status tag published <<<"$(awk '$1 == "allowed"' <<<"$verdicts")"
	if [[ "$status" != allowed ]]; then
		info "$repo stays at $current: no newer release was published before $CUTOFF"
		return
	fi

	if dry_run; then
		record action "$repo $current $tag $published"
		return
	fi

	next="$(github_api "repos/${repo}/commits/refs/tags/${tag}" application/vnd.github.sha)"
	[[ "$next" =~ ^[0-9a-f]{40}$ ]] || die "$repo tag $tag resolved to something that is not a commit: $next"

	# A step written as `- uses:` and one under a `- name:` both match.
	for file in "$@"; do
		rewrite_file "$file" "s|uses: ${repo}@${commit} # ${current}$|uses: ${repo}@${next} # ${tag}|"
	done

	if grep -q "uses: ${repo}@${commit} " "$@"; then
		die "a ${repo}@${commit} reference survived the rewrite"
	fi

	info "$repo $current -> $tag ($next)"
}

# update_actions walks every action the workflows pin. Dependabot would do
# this too, but it opens one pull request per action, and this keeps a
# dependency bump to one branch. The list is captured before the loop because
# bash drops a process substitution's exit status, so a scan that failed would
# pass as one that found nothing. Returns 0 or dies.
update_actions() {
	info "checking GitHub Action versions"
	local actions repo commit version file
	local -a workflows=()

	# GitHub runs workflow files under either extension.
	for file in "$WORKFLOWS_DIR"/*.yml "$WORKFLOWS_DIR"/*.yaml; do
		if [[ -f "$file" ]]; then
			workflows+=("$file")
		fi
	done
	((${#workflows[@]} > 0)) || die "could not read the pinned actions in $WORKFLOWS_DIR: it holds no workflow file"

	actions="$(workflow_actions "${workflows[@]}")" || die "could not read the pinned actions in $WORKFLOWS_DIR"
	if [[ -z "$actions" ]]; then
		info "no workflow uses a remote action"
		return
	fi

	while read -r repo commit version; do
		update_action "$repo" "$commit" "$version" "${workflows[@]}"
	done <<<"$actions"
}

# NODE_FILTER sorts the releases newer than $current that nodejs.org names an
# LTS codename for into `undated`, with no GitHub release on the page, and
# `young`, published at or after $cutoff, for each one newer than the pick.
# Last comes `allowed <version> <published>`, the highest dated earlier.
# shellcheck disable=SC2016 # jq expands its own variables, not the shell
readonly NODE_FILTER='
	def numbers: split(".") | map(tonumber);
	def published: .published_at // "" | tostring | sub("\\.[0-9]+Z$"; "Z");
	($releases[0] | map(select((.draft | not) and (.prerelease | not)) | {key: (.tag_name | tostring), value: published})
		| from_entries) as $dated
	| [$index[0][] | select((.lts | type) == "string" and (.version | tostring | test("^v[0-9]+\\.[0-9]+\\.[0-9]+$")))
		| (.version | ltrimstr("v")) as $version
		| select(($version | numbers) > ($current | numbers))
		| {version: $version, published: ($dated["v" + $version] // "")}] as $candidates
	| ([$candidates[] | select((.published | test($form)) and .published < $cutoff)] | max_by(.version | numbers)) as $pick
	| [$candidates[] | select($pick == null or (.version | numbers) > ($pick.version | numbers))] as $passed
	| ($passed[] | select(.published | test($form) | not) | "undated \(.version)"),
	  ($passed[] | select(.published | test($form)) | "young \(.version) \(.published)"),
	  ($pick | select(. != null) | "allowed \(.version) \(.published)")'

# update_node moves the one Node version ci.yml pins, bare or in one pair of
# quotes, to the newest LTS release GitHub published before the cutoff, and
# keeps its quotes. It never moves Node backwards, and logs each newer release
# it passes over. Returns 0 or dies.
update_node() {
	local pinned verdicts status version published

	info "checking the Node version ci.yml pins"
	pinned="$(sed -n 's/^ *node-version: *\([^ #]*\).*$/\1/p' "$CI_WORKFLOW" |
		sed -e 's/^"\(.*\)"$/\1/' -e "s/^'\(.*\)'$/\1/" | sort -u)"
	if [[ -z "$pinned" ]]; then
		info "${CI_WORKFLOW##*/} pins no Node version"
		return
	fi
	[[ "$pinned" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] ||
		die "${CI_WORKFLOW##*/} has to pin one exact Node version, not: $(paste -sd ' ' - <<<"$pinned")"

	fetch -fsSL -o "$SCRATCH/node-index.json" "$NODE_INDEX"
	github_api "repos/${NODE_REPO}/releases?per_page=100" >"$SCRATCH/node-releases.json"
	verdicts="$(jq -nr --slurpfile index "$SCRATCH/node-index.json" --slurpfile releases "$SCRATCH/node-releases.json" \
		--arg current "$pinned" --arg cutoff "$CUTOFF" --arg form "$RELEASE_TIME" "$NODE_FILTER")"

	while read -r status version published; do
		case "$status" in
		undated) info "held Node ${version}: GitHub lists no published release for it" ;;
		young) info "skipped Node ${version}: published ${published}, after the cutoff" ;;
		esac
	done <<<"$verdicts"

	read -r status version published <<<"$(awk '$1 == "allowed"' <<<"$verdicts")"
	if [[ "$status" != allowed ]]; then
		info "Node stays at ${pinned}"
		return
	fi

	if dry_run; then
		record node "node ${pinned} ${version} ${published}"
		return
	fi

	rewrite_file "$CI_WORKFLOW" "s|^\( *node-version: *\)\([\"']\{0,1\}\)${pinned}\2$|\1\2${version}\2|"
	if grep -Eq "^ *node-version: *[\"']?${pinned}[\"']?( |$)" "$CI_WORKFLOW"; then
		die "a node-version ${pinned} line survived the rewrite of ${CI_WORKFLOW##*/}"
	fi

	info "Node ${pinned} -> ${version}, published ${published}"
}

# update_linters moves the golangci-lint and gosec pins to the plan. The
# golangci-lint version lives in both the Makefile and ci.yml, so a ci.yml that
# does not ask for the Makefile's version stops the run before either moves.
# Returns 0 or dies.
update_linters() {
	local linters pinned name current next released

	info "checking the linter pins"
	pinned="$(makefile_pin GOLANGCI_LINT_VERSION)"
	grep -q "^ *version: ${pinned}$" "$CI_WORKFLOW" ||
		die "${CI_WORKFLOW##*/} does not ask golangci-lint-action for ${pinned}, the version the Makefile pins"

	linters="$(plan_lines linters)"
	if dry_run; then
		record linter "$linters"
		return
	fi

	while read -r name current next released; do
		case "$name" in
		"$GOLANGCI_LINT_MODULE")
			rewrite_file "$MAKEFILE" "s|^GOLANGCI_LINT_VERSION := ${current}$|GOLANGCI_LINT_VERSION := ${next}|"
			rewrite_file "$CI_WORKFLOW" "s|^\( *version: \)${current}$|\1${next}|"
			;;
		"$GOSEC_MODULE")
			rewrite_file "$MAKEFILE" "s|^GOSEC_VERSION := ${current}$|GOSEC_VERSION := ${next}|"
			;;
		*) continue ;;
		esac

		info "$name $current -> $next, released $released"
	done <<<"$linters"
}

# HUB_TAG_DEFS defines what every Docker Hub tag filter reads from a tag record:
# pushed, its last push trimmed to the second, and valid, whether its digest
# and push time are well formed.
# shellcheck disable=SC2016 # jq expands its own variables, not the shell
readonly HUB_TAG_DEFS='
	def pushed: .tag_last_pushed // "" | tostring | sub("\\.[0-9]+Z$"; "Z");
	def valid: (.digest // "" | tostring | test("^sha256:[0-9a-f]{64}$")) and (pushed | test($form));'

# PG_FILTER sorts the `<major>-alpine` tags at or above $major into
# `malformed`, `young` for one pushed at or after $cutoff with another digest,
# and `pinned-young` for one that carries the pin but was pushed then. Last
# comes `allowed <major> <digest> <pushed>`, the highest major pushed earlier.
# shellcheck disable=SC2016 # jq expands its own variables, not the shell
readonly PG_FILTER='
	[.results[] | select(.name | test("^[0-9]+-alpine$"))
		| . + {major: (.name | capture("^(?<major>[0-9]+)").major | tonumber)}
		| select(.major >= $major)]
	| (.[] | select(valid | not) | "malformed \(.name)"),
	  (.[] | select(valid and pushed >= $cutoff and .digest != $digest) | "young \(.name) \(pushed)"),
	  (.[] | select(valid and pushed >= $cutoff and .digest == $digest) | "pinned-young \(.name) \(pushed)"),
	  ([.[] | select(valid and pushed < $cutoff)] | max_by(.major)
		| select(. != null) | "allowed \(.major) \(.digest) \(pushed)")'

# update_postgres moves the integration tests' digest-pinned image to the
# digest the highest alpine major's tag carries, once Docker Hub last pushed
# that tag before the cutoff. A tag is rebuilt in place, so its push time dates
# its current digest. It never moves to a lower major. Returns 0 or dies.
update_postgres() {
	info "checking the postgres image the integration script starts"
	local pin major digest tags verdicts status tag pushed next

	pin="$(sed -n 's/^readonly PG_IMAGE="postgres:\([0-9]*-alpine@sha256:[0-9a-f]*\)"$/\1/p' "$PG_IMAGE_FILE")"
	[[ "$pin" =~ ^([0-9]+)-alpine@(sha256:[0-9a-f]{64})$ ]] ||
		die "PG_IMAGE in $PG_IMAGE_FILE is not a postgres:<major>-alpine@sha256:<digest> pin"
	major="${BASH_REMATCH[1]}"
	digest="${BASH_REMATCH[2]}"

	tags="$(fetch -fsSL 'https://hub.docker.com/v2/repositories/library/postgres/tags?page_size=100&name=-alpine')"
	verdicts="$(jq -r --argjson major "$major" --arg digest "$digest" --arg cutoff "$CUTOFF" --arg form "$RELEASE_TIME" \
		"${HUB_TAG_DEFS} ${PG_FILTER}" <<<"$tags")"

	log_image_verdicts postgres "$verdicts"

	read -r status tag digest pushed <<<"$(awk '$1 == "allowed"' <<<"$verdicts")"
	next="${tag}-alpine@${digest}"
	if [[ "$status" != allowed || "$next" == "$pin" ]]; then
		info "PG_IMAGE stays at postgres:${pin}"
		return
	fi

	pin_image postgres "$PG_IMAGE_FILE" "$pin" "$next" "$pushed"
}

# log_image_verdicts logs the tags of image $1 that the `malformed`, `young`,
# and `pinned-young` lines in $2 hold back. Returns 0.
log_image_verdicts() {
	local image="$1" status tag pushed
	while read -r status tag pushed; do
		case "$status" in
		malformed) info "held ${image}:${tag}: Docker Hub gave it a malformed digest or push time" ;;
		young) info "skipped ${image}:${tag}: pushed ${pushed}, after the cutoff" ;;
		pinned-young) warn_young_pin "${image}:${tag}" "$pushed" ;;
		esac
	done <<<"$2"
}

# warn_young_pin warns that image tag $1 still carries the pinned digest, which
# its registry pushed at $2, after the cutoff. Returns 0.
warn_young_pin() {
	warn "$1 still carries the pinned digest, which the registry pushed at $2, after the cutoff, so the pin is younger than three days"
}

# pin_image moves image $1's pin from $3 to $4 in file $2, or reports the move
# in a dry run. $5 is when the registry pushed the digest $4 names. Returns 0
# or dies.
pin_image() {
	local image="$1" file="$2" from="$3" to="$4" pushed="$5"

	if dry_run; then
		record image "${image} ${from} ${to} ${pushed}"
		return
	fi

	rewrite_file "$file" "s|${image}:${from}|${image}:${to}|"
	if grep -qF "${image}:${from}" "$file"; then
		die "a ${image}:${from} reference survived the rewrite of ${file##*/}"
	fi

	info "${image}:${from} -> ${image}:${to}, pushed ${pushed}"
}

# BUILDER_FILTER reads Docker Hub's page for the golang tag $tag: `missing`,
# `malformed`, `young <digest> <pushed>` for a push at or after $cutoff, or
# `allowed <digest> <pushed>`.
# shellcheck disable=SC2016 # jq expands its own variables, not the shell
readonly BUILDER_FILTER='
	[.results[] | select(.name == $tag)] | first
	| if . == null then "missing"
	  elif valid | not then "malformed"
	  elif pushed >= $cutoff then "young \(.digest) \(pushed)"
	  else "allowed \(.digest) \(pushed)" end'

# builder_verdict prints BUILDER_FILTER's verdict on golang:$1-alpine. Returns
# non-zero when Docker Hub can't be read or answers with something not JSON.
builder_verdict() {
	fetch -fsSL "https://hub.docker.com/v2/repositories/library/golang/tags?page_size=100&name=$1-alpine" |
		jq -r --arg tag "$1-alpine" --arg cutoff "$CUTOFF" --arg form "$RELEASE_TIME" "${HUB_TAG_DEFS} ${BUILDER_FILTER}"
}

# update_builder_image moves the Dockerfile's builder to golang:<go line>-alpine
# for the go line this run leaves, which hold_go_line_for_builder keeps to a
# line the builder can follow. The tag is rebuilt in place, so the pin takes
# the digest it carries only once Docker Hub last pushed it before the cutoff.
# Returns 0 or dies.
update_builder_image() {
	local pin line verdict status digest pushed

	info "checking the Dockerfile's Go builder image"
	pin="$(sed -n 's/^FROM golang:\([0-9][0-9.]*-alpine@sha256:[0-9a-f]*\) AS builder$/\1/p' "$DOCKERFILE")"
	[[ "$pin" =~ ^[0-9]+\.[0-9]+\.[0-9]+-alpine@sha256:[0-9a-f]{64}$ ]] ||
		die "the Dockerfile's builder is not a golang:<go line>-alpine@sha256:<digest> pin"

	line="$(go_line_after)"
	verdict="$(builder_verdict "$line")"

	read -r status digest pushed <<<"$verdict"
	case "$status" in
	missing) info "held the builder at golang:${pin}: Docker Hub lists no golang:${line}-alpine" ;;
	malformed) info "held the builder at golang:${pin}: Docker Hub gave golang:${line}-alpine a malformed digest or push time" ;;
	young)
		if [[ "${line}-alpine@${digest}" == "$pin" ]]; then
			warn_young_pin "golang:${line}-alpine" "$pushed"
		else
			info "skipped golang:${line}-alpine: pushed ${pushed}, after the cutoff"
		fi
		;;
	esac
	if [[ "$status" != allowed || "${line}-alpine@${digest}" == "$pin" ]]; then
		info "the builder stays at golang:${pin}"
		return
	fi

	pin_image golang "$DOCKERFILE" "$pin" "${line}-alpine@${digest}" "$pushed"
}

# ALPINE_FILTER sorts the plain X.Y.Z alpine tags at or above the pinned
# release $current into `malformed`, `young` for one pushed at or after
# $cutoff, and `pinned-young` for the pinned tag and digest pushed then. Last
# comes `allowed <tag> <digest> <pushed>`, the highest release pushed earlier.
# shellcheck disable=SC2016 # jq expands its own variables, not the shell
readonly ALPINE_FILTER='
	def numbers: split(".") | map(tonumber);
	[.results[] | select(.name | tostring | test("^[0-9]+\\.[0-9]+\\.[0-9]+$"))
		| select((.name | numbers) >= ($current | numbers))]
	| (.[] | select(valid | not) | "malformed \(.name)"),
	  (.[] | select(valid and pushed >= $cutoff and (.name != $current or .digest != $digest)) | "young \(.name) \(pushed)"),
	  (.[] | select(valid and pushed >= $cutoff and .name == $current and .digest == $digest) | "pinned-young \(.name) \(pushed)"),
	  ([.[] | select(valid and pushed < $cutoff)] | max_by(.name | numbers)
		| select(. != null) | "allowed \(.name) \(.digest) \(pushed)")'

# update_runtime_image moves the Dockerfile's alpine runtime image to the
# newest X.Y.Z release Docker Hub last pushed before the cutoff, at the digest
# its tag carries. A tag is rebuilt in place, so its push time dates its digest,
# and a rebuild of the pinned release moves the digest alone. It never moves to
# a lower release. Returns 0 or dies.
update_runtime_image() {
	local pin current digest tags verdicts status tag pushed

	info "checking the Dockerfile's runtime image"
	pin="$(sed -n 's/^FROM alpine:\([0-9][0-9.]*@sha256:[0-9a-f]*\)$/\1/p' "$DOCKERFILE")"
	[[ "$pin" =~ ^([0-9]+\.[0-9]+\.[0-9]+)@(sha256:[0-9a-f]{64})$ ]] ||
		die "the Dockerfile's runtime image is not an alpine:<X.Y.Z>@sha256:<digest> pin"
	current="${BASH_REMATCH[1]}"
	digest="${BASH_REMATCH[2]}"

	tags="$(fetch -fsSL "$ALPINE_TAGS")"
	verdicts="$(jq -r --arg current "$current" --arg digest "$digest" --arg cutoff "$CUTOFF" --arg form "$RELEASE_TIME" \
		"${HUB_TAG_DEFS} ${ALPINE_FILTER}" <<<"$tags")"
	log_image_verdicts alpine "$verdicts"

	read -r status tag digest pushed <<<"$(awk '$1 == "allowed"' <<<"$verdicts")"
	if [[ "$status" != allowed || "${tag}@${digest}" == "$pin" ]]; then
		info "the runtime image stays at alpine:${pin}"
		return
	fi

	pin_image alpine "$DOCKERFILE" "$pin" "${tag}@${digest}" "$pushed"
}

# update_bitwarden refreshes the pinned Bitwarden CLI to the newest release
# published before the cutoff. Upstream publishes no checksum file, so a bump
# downloads both platform archives and hashes them, which is around 90 MB. A
# pin that is already newest, and a dry run, download nothing. Returns 0 or
# dies.
update_bitwarden() {
	local pending

	info "checking the Bitwarden CLI pin"
	if dry_run; then
		pending="$(GH_TOKEN="$API_TOKEN" go run ./tools/bwpin -cutoff "$CUTOFF" -dry-run)"
		record bitwarden "$pending"
		return
	fi

	GH_TOKEN="$API_TOKEN" go run ./tools/bwpin -cutoff "$CUTOFF"
}

# report_next prints the working tree and the two commands that decide whether
# any of this is keepable. Nothing here is committed: a dependency bump is a
# change to review, not one to trust. Returns 0 or dies.
report_next() {
	info "changed files:"
	git status --short

	info "run 'make test' and 'make lint' before committing"
}

# check_report holds the dry run's report to its output contract before a line
# of it reaches stdout, since a scheduled job acts on what it reads there: five
# tab-separated fields of the patterns the header names, and a release time
# before the cutoff, which every kind now promises. Returns non-zero, naming
# each bad line on stderr.
check_report() {
	awk -F '\t' -v cutoff="$CUTOFF" '
		{
			problem = ""
			if (NF != 5) problem = "does not have five tab-separated fields"
			else if ($1 !~ /^(go|go-toolchain|npm|node|action|image|bitwarden|buf|linter)$/) problem = "has an unknown kind"
			else if ($2 !~ /^[A-Za-z0-9@._\/+-]+$/ || length($2) > 200) problem = "has a malformed name"
			else if ($3 !~ /^[A-Za-z0-9@._+:-]+$/ || length($3) > 100) problem = "has a malformed from version"
			else if ($4 !~ /^[A-Za-z0-9@._+:-]+$/ || length($4) > 100) problem = "has a malformed to version"
			else if ($5 !~ /^[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9]Z$/) problem = "has a malformed release time"
			else if ($5 >= cutoff) problem = "has a release time at or after the cutoff"
			if (problem != "") {
				printf "E: report line %d %s\n", NR, problem > "/dev/stderr"
				failed = 1
			}
		}
		END { exit failed }' "$PENDING"
}

# report_pending prints the dry run's report, sorted so two runs that found the
# same moves print the same bytes. Returns 0 or dies.
report_pending() {
	check_report || die "the dry run's report breaks its output contract, so none of it was printed"
	LC_ALL=C sort -- "$PENDING"
}

# main runs every step in order, Go first so the buf and Bitwarden steps build
# against the new module graph, and the linters after the actions so a missing
# workflow is reported as such. Returns 0 or dies.
main() {
	parse_args "$@"
	cd "$REPO_ROOT" || die "cannot enter $REPO_ROOT"

	require_tools
	prepare
	update_go_modules
	update_buf
	update_web
	update_ncu
	update_actions
	update_node
	update_linters
	update_postgres
	update_builder_image
	update_runtime_image
	update_bitwarden

	if dry_run; then
		report_pending
	else
		report_next
	fi
}

main "$@"
