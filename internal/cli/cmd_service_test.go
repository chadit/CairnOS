package cli_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chadit/CairnOS/internal/cli"
	"github.com/chadit/CairnOS/internal/environ"
	"github.com/chadit/CairnOS/internal/service"
)

// The service command and the subcommand the dry-run case drives.
const (
	cmdServiceName = "service"
	setupSub       = "setup"
)

func TestServiceWithoutSubcommandPrintsUsage(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer

	code := cli.New(&stdout, &stderr).Run(t.Context(), []string{cmdServiceName})
	if code != cli.ExitUsage {
		t.Fatalf("exit = %d, want %d", code, cli.ExitUsage)
	}

	if !strings.Contains(stderr.String(), "setup") || !strings.Contains(stderr.String(), "uninstall") {
		t.Errorf("usage missing subcommands:\n%s", stderr.String())
	}
}

func TestServiceUnknownSubcommandIsUsageError(t *testing.T) {
	t.Parallel()

	var stdout, stderr bytes.Buffer

	code := cli.New(&stdout, &stderr).Run(t.Context(), []string{cmdServiceName, "restart"})
	if code != cli.ExitUsage {
		t.Fatalf("exit = %d, want %d", code, cli.ExitUsage)
	}

	if !strings.Contains(stderr.String(), `unknown service subcommand "restart"`) {
		t.Errorf("stderr = %s", stderr.String())
	}
}

func TestServiceSetupDryRunPrintsPlanAndWritesNothing(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	var stdout, stderr bytes.Buffer

	code := cli.New(&stdout, &stderr).Run(t.Context(),
		[]string{cmdServiceName, setupSub, flagDryRunArg, flagDirArg, dir})

	// Hosts without a supported supervisor (or a root test runner) refuse
	// with a mode or support error; the dry-run contract only applies where
	// setup itself would run.
	if code != cli.ExitOK {
		t.Skipf("host does not support a user service install here: %s", stderr.String())
	}

	if !strings.Contains(stdout.String(), "plan:") {
		t.Errorf("dry-run must print the plan:\n%s", stdout.String())
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}

	if len(entries) != 0 {
		t.Errorf("dry-run wrote into the home dir: %v", entries)
	}
}

// TestServiceSetupLoadsTheFileThePullWrites covers the env file setup points the
// unit at: the one `secrets pull` writes for the same mode. A configured
// env_file reaches a user unit, cleaned as the pull cleans it, and a system unit
// always loads the /etc/cairnos default, since every later root pull against
// the service account's home is restricted.
func TestServiceSetupLoadsTheFileThePullWrites(t *testing.T) {
	t.Parallel()

	// vaultBlock is a config whose env_file is the given path, as a TOML
	// literal string so a Windows path needs no escaping.
	vaultBlock := func(envFile string) string {
		return "[secrets.bitwarden]\nitem = \"" + pullItem + "\"\n" +
			envFileKey + " = '" + envFile + "'\n\n" +
			"[secrets.bitwarden.fields]\n" + pullVarOne + " = \"" + pullFieldOne + "\"\n"
	}

	underHome := func(string) string { return vaultBlock("~/vault/cairnos.env") }

	for _, testCase := range []struct {
		config func(userHome string) string
		want   func(userHome, dataHome string) string
		name   string
		system bool
		root   bool
	}{
		{
			name: "user mode loads env_file", config: underHome,
			want: func(userHome, _ string) string { return filepath.Join(userHome, "vault", "cairnos.env") },
		},
		{
			name: "user mode cleans an absolute env_file",
			config: func(userHome string) string {
				return vaultBlock(strings.Join([]string{userHome, "vault", "..", "cairnos.env"}, string(filepath.Separator)))
			},
			want: func(userHome, _ string) string { return filepath.Join(userHome, "cairnos.env") },
		},
		{
			name: "system mode as root loads the restricted default", config: underHome, system: true, root: true,
			want: func(_, dataHome string) string { return service.SecretsEnvFile(dataHome, true) },
		},
		{
			name: "system mode loads the default whatever the home's owner check says", config: underHome, system: true,
			want: func(_, dataHome string) string { return service.SecretsEnvFile(dataHome, true) },
		},
		{
			name: "no vault block loads the default",
			want: func(_, dataHome string) string { return service.SecretsEnvFile(dataHome, false) },
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			userHome := t.TempDir()
			dataHome := filepath.Join(userHome, ".cairnos")

			if testCase.config != nil {
				writeFile(t, filepath.Join(dataHome, cli.ConfigFileName), testCase.config(userHome))
			}

			// A non-root uid makes the home's owner check answer unrestricted,
			// so only the system flag can restrict the run.
			uid := 1000
			if testCase.root {
				uid = 0
			}

			app := cli.New(&bytes.Buffer{}, &bytes.Buffer{}).
				WithEnv(environ.Map(map[string]string{cli.HomeEnvName(): userHome})).
				WithEffectiveUID(uid)

			opts, err := app.ServiceOptions(testCase.system, dataHome)
			if err != nil {
				t.Fatalf("ServiceOptions: %v", err)
			}

			if want := testCase.want(userHome, dataHome); opts.SecretsFile != want {
				t.Fatalf("SecretsFile = %q, want %q", opts.SecretsFile, want)
			}
		})
	}
}
