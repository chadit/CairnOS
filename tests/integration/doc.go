// Package integration holds CairnOS's live-Postgres tests. They build and run
// only under the `integration` build tag and need a running container runtime
// (Docker or podman): `make test-integration` (or `make test`) runs
// scripts/integration.sh, which starts one Postgres container, hands its
// address to the tests in INTEGRATION_PG_DSN, and removes it afterwards, so
// the binary these tests build into starts and stops nothing. Plain
// `go test ./...` (no tag) skips all of this and needs no container.
//
// This file carries the package clause for the default (untagged) build so
// `go build ./...` has something to compile when the tag is off; the real
// support code lives in support.go behind the tag.
package integration
