package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chadit/CairnOS/internal/cli"
	"github.com/chadit/CairnOS/internal/symlinktest"
)

// Command names and flags the vault and rules CLI tests reference, named so
// the assertions read as the command surface rather than scattered literals.
const (
	vaultCmd = "vault"
	rulesCmd = "rules"
	langGo   = "go"
)

func TestVaultPutGetQueryLifecycle(t *testing.T) {
	t.Parallel()

	dir := initDir(t)

	code, stdout, stderr := runCLI(t, vaultCmd, "put",
		"--title", "design", "--body", "kafka lag note", "--tags", "infra", flagDirArg, dir)
	if code != cli.ExitOK {
		t.Fatalf("vault put exited %d: %s", code, stderr)
	}

	id := strings.TrimSpace(stdout)
	if id == "" {
		t.Fatal("vault put printed no id")
	}

	code, stdout, _ = runCLI(t, vaultCmd, "get", id, flagDirArg, dir)
	if code != cli.ExitOK || !strings.Contains(stdout, "kafka lag note") {
		t.Fatalf("vault get (exit %d) missing body:\n%s", code, stdout)
	}

	code, stdout, _ = runCLI(t, vaultCmd, "query", "--text", "kafka", flagDirArg, dir)
	if code != cli.ExitOK || !strings.Contains(stdout, id) {
		t.Fatalf("vault query (exit %d) missing the document:\n%s", code, stdout)
	}
}

func TestRulesSetGetMerge(t *testing.T) {
	t.Parallel()

	dir := initDir(t)

	// A language default and a project override on the same key.
	if code, _, stderr := runCLI(t, rulesCmd, "set", langGo, "max_line", "120", flagDirArg, dir); code != cli.ExitOK {
		t.Fatalf("rules set default exited %d: %s", code, stderr)
	}

	if code, _, stderr := runCLI(t, rulesCmd, "set", langGo, "finance-app", "max_line", "100", flagDirArg, dir); code != cli.ExitOK {
		t.Fatalf("rules set override exited %d: %s", code, stderr)
	}

	code, stdout, _ := runCLI(t, rulesCmd, "get", langGo, "finance-app", flagDirArg, dir)
	if code != cli.ExitOK {
		t.Fatalf("rules get exited %d", code)
	}

	// The project override wins, so the merged value is 100, not 120.
	if !strings.Contains(stdout, "100") || strings.Contains(stdout, "120") {
		t.Fatalf("rules get merged output = %q, want the 100 override not the 120 default", stdout)
	}
}

func TestRulesImportSeedsFromStaticFiles(t *testing.T) {
	t.Parallel()

	dir := initDir(t)

	// A static rules dir in the old <lang>[.<project>].toml stub format.
	srcDir := filepath.Join(t.TempDir(), "rules")
	if err := os.MkdirAll(srcDir, 0o750); err != nil {
		t.Fatalf("create rules src dir: %v", err)
	}

	writeRuleFile(t, srcDir, "go.toml", "formatting = \"gofmt\"\nerrors = \"wrap\"\n")
	writeRuleFile(t, srcDir, "go.finance-app.toml", "errors = \"apperr\"\n")

	code, stdout, stderr := runCLI(t, rulesCmd, "import", srcDir, flagDirArg, dir)
	if code != cli.ExitOK {
		t.Fatalf("rules import exited %d: %s", code, stderr)
	}

	if !strings.Contains(stdout, "imported") {
		t.Fatalf("rules import output = %q, want a count line", stdout)
	}

	// The imported override must win the merge: errors=apperr, not the wrap default.
	code, stdout, _ = runCLI(t, rulesCmd, "get", langGo, "finance-app", flagDirArg, dir)
	if code != cli.ExitOK || !strings.Contains(stdout, "apperr") {
		t.Fatalf("rules get after import (exit %d) missing the imported override:\n%s", code, stdout)
	}
}

// TestRulesImportNamesTheFailingStep pins the message an import failure prints:
// the step that failed, then the underlying error with the path it hit.
func TestRulesImportNamesTheFailingStep(t *testing.T) {
	t.Parallel()

	dir := initDir(t)
	missing := filepath.Join(t.TempDir(), "absent")

	code, _, stderr := runCLI(t, rulesCmd, "import", missing, flagDirArg, dir)
	if code != cli.ExitFailure {
		t.Fatalf("rules import of a missing dir exited %d, want %d: %s", code, cli.ExitFailure, stderr)
	}

	if want := "rules import: read rules dir: open " + missing; !strings.Contains(stderr, want) {
		t.Errorf("rules import stderr = %q, want it to contain %q", stderr, want)
	}
}

// TestRulesImportRefusesALineWithNoPair covers a rules file whose second line
// has no = sign. Skipping that line would drop a rule without a word, so the
// import fails and stores nothing from the file, not even its valid line.
func TestRulesImportRefusesALineWithNoPair(t *testing.T) {
	t.Parallel()

	dir := initDir(t)

	// A rule set before the import keeps rules get answering for go, so the
	// check below can show what the import left out.
	if code, _, stderr := runCLI(t, rulesCmd, "set", langGo, "max_line", "120", flagDirArg, dir); code != cli.ExitOK {
		t.Fatalf("rules set exited %d: %s", code, stderr)
	}

	srcDir := filepath.Join(t.TempDir(), "rules")
	if err := os.MkdirAll(srcDir, 0o750); err != nil {
		t.Fatalf("create rules src dir: %v", err)
	}

	writeRuleFile(t, srcDir, "go.toml", "formatting = \"gofmt\"\nerrors \"wrap\"\n")

	code, _, stderr := runCLI(t, rulesCmd, "import", srcDir, flagDirArg, dir)
	if code != cli.ExitFailure {
		t.Fatalf("rules import of a line with no = exited %d, want %d: %s", code, cli.ExitFailure, stderr)
	}

	// The message tells the operator which file to fix, and names it once.
	if count := strings.Count(stderr, "go.toml"); count != 1 {
		t.Fatalf("rules import stderr = %q, want go.toml named once, not %d times", stderr, count)
	}

	code, stdout, stderr := runCLI(t, rulesCmd, "get", langGo, flagDirArg, dir)
	if code != cli.ExitOK {
		t.Fatalf("rules get after the failed import exited %d: %s", code, stderr)
	}

	if !strings.Contains(stdout, "max_line") || strings.Contains(stdout, "gofmt") {
		t.Fatalf("rules get after the failed import = %q, want max_line and no rule from the refused file", stdout)
	}
}

// writeRuleFile drops a static rules file into srcDir.
func writeRuleFile(t *testing.T, srcDir, name, content string) {
	t.Helper()

	if err := os.WriteFile(filepath.Join(srcDir, name), []byte(content), 0o600); err != nil {
		t.Fatalf("write rules file %s: %v", name, err)
	}
}

// TestRulesImportLinks covers a .toml entry in the import dir that is a link.
// The import reads confined to that dir: a relative link to a sibling there is
// imported, and a link out of it fails the import and stores nothing the link
// points at.
func TestRulesImportLinks(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name   string
		inside bool
	}{
		{name: "relative link to a sibling in the import dir", inside: true},
		{name: "link out of the import dir"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			dir := initDir(t)

			srcDir := filepath.Join(t.TempDir(), "rules")
			if err := os.MkdirAll(srcDir, 0o750); err != nil {
				t.Fatalf("create rules src dir: %v", err)
			}

			target := "linked.txt"
			writeRuleFile(t, srcDir, target, "formatting = \"linked\"\n")

			if !testCase.inside {
				outside := t.TempDir()
				writeRuleFile(t, outside, target, "formatting = \"linked\"\n")
				target = filepath.Join(outside, target)
			}

			symlinktest.Link(t, target, filepath.Join(srcDir, "go.toml"))

			wantCode := cli.ExitFailure
			if testCase.inside {
				wantCode = cli.ExitOK
			}

			code, _, stderr := runCLI(t, rulesCmd, "import", srcDir, flagDirArg, dir)
			if code != wantCode {
				t.Fatalf("rules import of a linked file exited %d, want %d: %s", code, wantCode, stderr)
			}

			_, stdout, _ := runCLI(t, rulesCmd, "get", langGo, flagDirArg, dir)
			if imported := strings.Contains(stdout, "linked"); imported != testCase.inside {
				t.Fatalf("rules get after the import = %q, want the linked rule imported: %t", stdout, testCase.inside)
			}
		})
	}
}
