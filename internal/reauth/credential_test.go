package reauth_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chadit/CairnOS/internal/reauth"
	"github.com/chadit/CairnOS/internal/rootfile"
	"github.com/chadit/CairnOS/internal/symlinktest"
)

const (
	dirPerm  = 0o700
	filePerm = 0o600

	keyTokens      = "tokens"
	keyAccessToken = "access_token"
	keyIDToken     = "id_token"
	claimExpiry    = "exp"
	keyEmail       = "email"

	keyClaudeOAuth   = "claudeAiOauth"
	keyClaudeExpires = "expiresAt"

	codexAccount = "dev@example.com"
	qwenAccount  = "q@example.com"
)

func TestReadCredentialCodex(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	expiry := time.Now().Add(time.Hour)

	accessToken := makeJWT(t, map[string]any{claimExpiry: expiry.Unix()})
	idToken := makeJWT(t, map[string]any{keyEmail: codexAccount})

	writeCreds(t, filepath.Join(home, ".codex"), "auth.json", map[string]any{
		keyTokens: map[string]any{keyAccessToken: accessToken, keyIDToken: idToken},
	})

	cred, err := reauth.ReadCredential(reauth.ProviderCodex, home)
	if err != nil {
		t.Fatalf("ReadCredential: %v", err)
	}

	if cred.Account != codexAccount {
		t.Errorf("Account = %q, want %q", cred.Account, codexAccount)
	}

	if cred.ExpiresAt.Unix() != expiry.Unix() {
		t.Errorf("ExpiresAt = %d, want %d", cred.ExpiresAt.Unix(), expiry.Unix())
	}

	if !cred.Valid(time.Now()) {
		t.Error("Valid = false, want true for a future expiry")
	}
}

func TestReadCredentialQwen(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	expiryMs := time.Now().Add(time.Hour).UnixMilli()

	writeCreds(t, filepath.Join(home, ".qwen"), "oauth_creds.json", map[string]any{
		"expiry_date": expiryMs,
		keyEmail:      qwenAccount,
	})

	cred, err := reauth.ReadCredential(reauth.ProviderQwen, home)
	if err != nil {
		t.Fatalf("ReadCredential: %v", err)
	}

	if cred.Account != qwenAccount {
		t.Errorf("Account = %q, want %q", cred.Account, qwenAccount)
	}

	if cred.ExpiresAt.UnixMilli() != expiryMs {
		t.Errorf("ExpiresAt = %d ms, want %d ms", cred.ExpiresAt.UnixMilli(), expiryMs)
	}

	if !cred.Valid(time.Now()) {
		t.Error("Valid = false, want true for a future expiry")
	}
}

func TestReadCredentialClaude(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	expiryMs := time.Now().Add(time.Hour).UnixMilli()

	writeCreds(t, filepath.Join(home, ".claude"), ".credentials.json", map[string]any{
		keyClaudeOAuth: map[string]any{keyClaudeExpires: expiryMs},
	})

	cred, err := reauth.ReadCredential(reauth.ProviderClaude, home)
	if err != nil {
		t.Fatalf("ReadCredential: %v", err)
	}

	if cred.ExpiresAt.UnixMilli() != expiryMs {
		t.Errorf("ExpiresAt = %d ms, want %d ms", cred.ExpiresAt.UnixMilli(), expiryMs)
	}

	if !cred.Valid(time.Now()) {
		t.Error("Valid = false, want true for a future expiry")
	}
}

func TestReadCredentialMissingFileIsNoCredential(t *testing.T) {
	t.Parallel()

	_, err := reauth.ReadCredential(reauth.ProviderCodex, t.TempDir())
	if !errors.Is(err, reauth.ErrNoCredential) {
		t.Fatalf("err = %v, want ErrNoCredential", err)
	}
}

// TestReadCredentialLinks proves the probe reads a credential through the
// tool's own directory: a relative link to a file there is read, and a link
// out of it is a read failure that says why, never a login that could resume
// a held job.
func TestReadCredentialLinks(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name   string
		inside bool
	}{
		{name: "relative link in the provider directory is read", inside: true},
		{name: "link out of the provider directory is refused"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			base := t.TempDir()
			home := filepath.Join(base, "home")
			providerDir := filepath.Join(home, ".claude")
			expiry := time.Now().Add(time.Hour).UnixMilli()
			creds := map[string]any{keyClaudeOAuth: map[string]any{keyClaudeExpires: expiry}}

			target := "target.json"
			writeCreds(t, providerDir, target, creds)

			if !testCase.inside {
				writeCreds(t, base, target, creds)
				target = filepath.Join(base, target)
			}

			symlinktest.Link(t, target, filepath.Join(providerDir, ".credentials.json"))

			cred, err := reauth.ReadCredential(reauth.ProviderClaude, home)
			if testCase.inside {
				if err != nil || cred.ExpiresAt.UnixMilli() != expiry {
					t.Fatalf("ReadCredential = %+v, %v; want the linked credential read", cred, err)
				}

				return
			}

			if !errors.Is(err, rootfile.ErrEscapes) || errors.Is(err, reauth.ErrNoCredential) {
				t.Fatalf("err = %v, want a refusal (%v), not a missing login", err, rootfile.ErrEscapes)
			}
		})
	}
}

// TestReadCredentialThroughALinkedProviderDirectory proves a tool directory
// that is itself a link, such as ~/.claude kept in a dotfiles repo, is read:
// the probe confines the read to that directory, wherever it lives.
func TestReadCredentialThroughALinkedProviderDirectory(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	home := filepath.Join(base, "home")
	elsewhere := filepath.Join(base, "dotfiles", "claude")
	expiry := time.Now().Add(time.Hour).UnixMilli()

	writeCreds(t, elsewhere, ".credentials.json", map[string]any{keyClaudeOAuth: map[string]any{keyClaudeExpires: expiry}})

	if err := os.MkdirAll(home, dirPerm); err != nil {
		t.Fatalf("mkdir %s: %v", home, err)
	}

	symlinktest.Link(t, elsewhere, filepath.Join(home, ".claude"))

	cred, err := reauth.ReadCredential(reauth.ProviderClaude, home)
	if err != nil || cred.ExpiresAt.UnixMilli() != expiry {
		t.Fatalf("ReadCredential = %+v, %v; want the credential in the linked directory", cred, err)
	}
}

func TestReadCredentialUnknownProvider(t *testing.T) {
	t.Parallel()

	_, err := reauth.ReadCredential(reauth.Provider("bogus"), t.TempDir())
	if !errors.Is(err, reauth.ErrUnknownProvider) {
		t.Fatalf("err = %v, want ErrUnknownProvider", err)
	}
}

func TestExpiredCredentialIsNotValid(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	past := time.Now().Add(-time.Hour)

	writeCreds(t, filepath.Join(home, ".codex"), "auth.json", map[string]any{
		keyTokens: map[string]any{keyAccessToken: makeJWT(t, map[string]any{claimExpiry: past.Unix()})},
	})

	cred, err := reauth.ReadCredential(reauth.ProviderCodex, home)
	if err != nil {
		t.Fatalf("ReadCredential: %v", err)
	}

	if cred.Valid(time.Now()) {
		t.Error("Valid = true, want false for a past expiry")
	}
}

func TestMalformedTokenYieldsNotValid(t *testing.T) {
	t.Parallel()

	home := t.TempDir()

	// A non-JWT access token must not crash the reader; the expiry is simply
	// unknown, so the credential reports itself not valid and the job stays held.
	writeCreds(t, filepath.Join(home, ".codex"), "auth.json", map[string]any{
		keyTokens: map[string]any{keyAccessToken: "not-a-jwt", keyIDToken: ""},
	})

	cred, err := reauth.ReadCredential(reauth.ProviderCodex, home)
	if err != nil {
		t.Fatalf("ReadCredential: %v", err)
	}

	if !cred.ExpiresAt.IsZero() {
		t.Errorf("ExpiresAt = %v, want zero for an unreadable token", cred.ExpiresAt)
	}

	if cred.Valid(time.Now()) {
		t.Error("Valid = true, want false when the expiry could not be read")
	}
}

// zeroCredentialIsNotValid guards the safe default: a credential the reader could
// not populate must never look fresh.
func TestZeroCredentialIsNotValid(t *testing.T) {
	t.Parallel()

	if (reauth.Credential{}).Valid(time.Now()) {
		t.Error("zero Credential reported valid, want not valid")
	}
}

// makeJWT builds an unsigned three-part JWT carrying claims, enough for the probe
// which decodes the payload without verifying the signature.
func makeJWT(t *testing.T, claims map[string]any) string {
	t.Helper()

	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}

	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	body := base64.RawURLEncoding.EncodeToString(payload)
	signature := base64.RawURLEncoding.EncodeToString([]byte("signature"))

	return header + "." + body + "." + signature
}

// writeCreds writes value as JSON to dir/name, creating dir.
func writeCreds(t *testing.T, dir, name string, value any) {
	t.Helper()

	if err := os.MkdirAll(dir, dirPerm); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}

	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal creds: %v", err)
	}

	if err := os.WriteFile(filepath.Join(dir, name), data, filePerm); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}
