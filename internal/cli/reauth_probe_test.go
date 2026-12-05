package cli_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/cli"
	"github.com/chadit/CairnOS/internal/symlinktest"
)

// TestReauthResumeProbeWarnsOnARefusedCredential covers a credential file the
// probe refuses: a link out of the tool's directory, whose target holds a
// fresh login. The job stays held, and one warn names the file and the reason,
// so the operator can see why it never resumes without a line every sweep.
func TestReauthResumeProbeWarnsOnARefusedCredential(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	home := filepath.Join(base, "home")
	providerDir := filepath.Join(home, ".claude")

	if err := os.MkdirAll(providerDir, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", providerDir, err)
	}

	fresh, err := json.Marshal(map[string]any{"claudeAiOauth": map[string]any{"expiresAt": time.Now().Add(time.Hour).UnixMilli()}})
	if err != nil {
		t.Fatalf("marshal the credential: %v", err)
	}

	target := filepath.Join(base, "credentials.json")
	if err := os.WriteFile(target, fresh, 0o600); err != nil {
		t.Fatalf("write the link target: %v", err)
	}

	link := filepath.Join(providerDir, ".credentials.json")
	symlinktest.Link(t, target, link)

	var logs bytes.Buffer

	probe := cli.ReauthResumeProbeFor(home, slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))

	if probe("claude", time.Now()) {
		t.Fatal("the probe resumed a job on a credential file it should refuse")
	}

	for _, want := range []string{warnLevel, link, "symlink"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("the probe's log is missing %q:\n%s", want, logs.String())
		}
	}

	// The next sweep finds the same cause, so it stays quiet.
	probe("claude", time.Now())

	if count := strings.Count(logs.String(), warnLevel); count != 1 {
		t.Errorf("two sweeps over the same refusal logged %d warnings, want 1:\n%s", count, logs.String())
	}

	// Once the login is a regular file again the job resumes, and a later
	// refusal is a new cause that is reported again.
	if err := os.Remove(link); err != nil {
		t.Fatalf("remove the link: %v", err)
	}

	if err := os.WriteFile(link, fresh, 0o600); err != nil {
		t.Fatalf("write the credential: %v", err)
	}

	if !probe("claude", time.Now()) {
		t.Fatal("the probe did not resume on a fresh regular credential file")
	}

	if err := os.Remove(link); err != nil {
		t.Fatalf("remove the credential: %v", err)
	}

	symlinktest.Link(t, target, link)
	probe("claude", time.Now())

	if count := strings.Count(logs.String(), warnLevel); count != 2 {
		t.Errorf("a refusal after a resume logged %d warnings in all, want 2:\n%s", count, logs.String())
	}
}
