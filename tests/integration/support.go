//go:build integration

package integration

import (
	"net"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// dsnEnv names the variable scripts/integration.sh sets to the address of the
// Postgres container it starts for the run.
const dsnEnv = "INTEGRATION_PG_DSN"

// DSN returns the address of the Postgres container scripts/integration.sh
// started for this run. A run without it fails the calling test instead of
// skipping, so a bare `go test -tags integration` cannot pass on no database.
// A host other than loopback fails too, because the suite creates and drops
// schemas and the script only publishes its container on 127.0.0.1.
func DSN(t *testing.T) string {
	t.Helper()

	dsn := os.Getenv(dsnEnv)
	if dsn == "" {
		t.Fatalf("%s is not set: run the suite through `make test-integration`, which starts Postgres and sets it", dsnEnv)
	}

	// pgx's parse error repeats the address with only best-effort redaction, and
	// an address can hold a password, so neither is printed.
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("%s could not be parsed as a Postgres address", dsnEnv)
	}

	hosts := make([]string, 0, 1+len(cfg.ConnConfig.Fallbacks))
	hosts = append(hosts, cfg.ConnConfig.Host)

	for _, fallback := range cfg.ConnConfig.Fallbacks {
		hosts = append(hosts, fallback.Host)
	}

	for _, host := range hosts {
		if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			t.Fatalf("%s names host %q, which is not loopback: the suite creates and drops schemas, "+
				"so it runs only against the container scripts/integration.sh publishes on 127.0.0.1", dsnEnv, host)
		}
	}

	return dsn
}
