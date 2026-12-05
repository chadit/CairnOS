package auth

import (
	"cmp"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	"github.com/oklog/ulid/v2"
	"golang.org/x/crypto/argon2"
)

// Plaintext key shape: ck_<ulid>_<base64url secret>. Carrying the id in
// the plaintext lets login do one indexed lookup instead of an argon2id
// comparison against every stored hash.
const (
	keyPrefix      = "ck"
	keySeparator   = "_"
	keySecretBytes = 32
)

// Argon2id parameters, the x/crypto-documented sensible defaults from RFC
// 9106 (64 MiB, 1 pass, 4 lanes). They are baked into each stored hash's
// PHC string, so raising them later only affects new keys while old hashes
// keep verifying with the parameters they were created under.
const (
	argonTime    = 1
	argonMemory  = 64 * 1024
	argonThreads = 4
	argonKeyLen  = 32
	argonSaltLen = 16
)

// HashCost is the argon2id work one derivation pays. Each zero field takes its
// production value above, so the zero value is the production cost. A key stores the cost it was minted under, so
// verifying never needs it; minting and the unknown-key decoy do.
type HashCost struct {
	MemoryKiB uint32
	Time      uint32
	Threads   uint8
}

// withDefault fills each zero field with its production value. Defaulting
// only the all-zero cost let {Time: 3} keep m=0, which argon2 silently raises
// to its floor while the stored hash still records m=0. It also keeps a zero
// pass or lane count, on which argon2 panics, from reaching it.
func (c HashCost) withDefault() HashCost {
	c.MemoryKiB = cmp.Or(c.MemoryKiB, argonMemory)
	c.Time = cmp.Or(c.Time, argonTime)
	c.Threads = cmp.Or(c.Threads, argonThreads)

	return c
}

// phcPrefix opens every stored hash; the version and parameters follow.
const phcPrefix = "$argon2id$"

// phcFieldCount is the field count of a split PHC string:
// "", "argon2id", "v=19", "m=...,t=...,p=...", salt, hash.
const phcFieldCount = 6

// decoySecret feeds verifyDecoy a fixed comparison input so a login with
// an unknown key id burns the same argon2id work as a real mismatch.
const decoySecret = "decoy"

// defaultWorkspace names the tenant an access key falls into when none is
// configured, matching store.DefaultWorkspace. It is a local literal rather
// than an import so the auth package stays free of the store dependency; the
// two constants are pinned equal by TestKeyWorkspaceDefaults.
const defaultWorkspace = "default"

// Key is one admin-managed access key: id, label, scope set, enabled flag, the
// workspace the key acts in, and the argon2id hash of its secret. The plaintext
// exists only in the one `cairnos keys add` printout. An empty Workspace means
// the default workspace, so a key created before tenancy still behaves as one.
type Key struct {
	CreatedAt time.Time
	ID        string
	Label     string
	Workspace string
	Hash      string
	Scopes    []string
	Enabled   bool
}

// keyWorkspace resolves the tenant a token minted from key acts in, mapping an
// empty key workspace onto the default so a pre-tenancy key still mints
// default-workspace tokens.
func keyWorkspace(key *Key) string {
	return workspaceOrDefault(key.Workspace)
}

// workspaceOrDefault maps an empty workspace onto the default, the reading
// every pre-tenancy key, token and ledger row gets.
func workspaceOrDefault(workspace string) string {
	if workspace == "" {
		return defaultWorkspace
	}

	return workspace
}

// KeySpec is what an admin chooses for a new access key. Label and Workspace
// are both strings, so naming them keeps a swapped pair from minting a key in a
// workspace named after its label.
type KeySpec struct {
	Label     string
	Workspace string
	Scopes    []string
}

// NewKey mints an access key in the spec's workspace: a ULID id, a 32-byte
// random secret, and the argon2id hash that is all the store ever sees. An
// empty workspace becomes the default, and a zero cost the production one. It
// returns the key record and the plaintext to print exactly once.
func NewKey(spec KeySpec, now time.Time, cost HashCost) (*Key, string) {
	secretRaw := make([]byte, keySecretBytes)
	rand.Read(secretRaw)

	id := ulid.Make().String()
	secret := base64.RawURLEncoding.EncodeToString(secretRaw)

	hash := hashSecret(secret, cost.withDefault())

	workspace := spec.Workspace
	if workspace == "" {
		workspace = defaultWorkspace
	}

	key := &Key{
		ID:        id,
		Label:     spec.Label,
		Scopes:    spec.Scopes,
		Workspace: workspace,
		Hash:      hash,
		Enabled:   true,
		CreatedAt: now,
	}

	return key, strings.Join([]string{keyPrefix, id, secret}, keySeparator)
}

// SplitKey parses a plaintext access key into its id and secret parts.
// SplitN bounds the cut because the base64url secret may itself contain the
// "_" separator; the ULID id never does (Crockford base32).
func SplitKey(plaintext string) (string, string, error) {
	parts := strings.SplitN(plaintext, keySeparator, 3)
	if len(parts) != 3 || parts[0] != keyPrefix || parts[1] == "" || parts[2] == "" {
		return "", "", ErrKeyMalformed
	}

	return parts[1], parts[2], nil
}

// VerifyKey compares a presented secret against a stored PHC argon2id
// hash in constant time, deriving with the parameters the hash itself
// carries so parameter bumps never invalidate old keys.
func VerifyKey(secret, encoded string) error {
	salt, want, params, err := parsePHC(encoded)
	if err != nil {
		return err
	}

	got := argon2.IDKey([]byte(secret), salt, params.Time, params.MemoryKiB, params.Threads, argonKeyLen)

	if subtle.ConstantTimeCompare(got, want) != 1 {
		return ErrKeyMismatch
	}

	return nil
}

// hashSecret derives the argon2id digest of one key secret and renders it
// as a PHC string: $argon2id$v=19$m=...,t=...,p=...$<salt>$<hash>.
func hashSecret(secret string, cost HashCost) string {
	salt := make([]byte, argonSaltLen)
	rand.Read(salt)

	digest := argon2.IDKey([]byte(secret), salt, cost.Time, cost.MemoryKiB, cost.Threads, argonKeyLen)

	return fmt.Sprintf("%sv=%d$m=%d,t=%d,p=%d$%s$%s",
		phcPrefix, argon2.Version, cost.MemoryKiB, cost.Time, cost.Threads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(digest))
}

// parsePHC splits a stored hash back into salt, digest, and parameters.
func parsePHC(encoded string) ([]byte, []byte, HashCost, error) {
	fields := strings.Split(encoded, "$")
	if len(fields) != phcFieldCount || fields[1] != "argon2id" {
		return nil, nil, HashCost{}, fmt.Errorf("%w: %q", ErrHashMalformed, redactHash(encoded))
	}

	var version int
	if _, err := fmt.Sscanf(fields[2], "v=%d", &version); err != nil || version != argon2.Version {
		return nil, nil, HashCost{}, fmt.Errorf("%w: unsupported version", ErrHashMalformed)
	}

	var params HashCost
	if _, err := fmt.Sscanf(fields[3], "m=%d,t=%d,p=%d", &params.MemoryKiB, &params.Time, &params.Threads); err != nil {
		return nil, nil, HashCost{}, fmt.Errorf("%w: parameters: %w", ErrHashMalformed, err)
	}

	// hashSecret never writes a zero cost, because withDefault fills each one,
	// and argon2 panics on a zero pass or lane count.
	if params.MemoryKiB == 0 || params.Time == 0 || params.Threads == 0 {
		return nil, nil, HashCost{}, fmt.Errorf("%w: zero cost in %q", ErrHashMalformed, fields[3])
	}

	salt, err := base64.RawStdEncoding.DecodeString(fields[4])
	if err != nil {
		return nil, nil, HashCost{}, fmt.Errorf("%w: salt: %w", ErrHashMalformed, err)
	}

	digest, err := base64.RawStdEncoding.DecodeString(fields[5])
	if err != nil {
		return nil, nil, HashCost{}, fmt.Errorf("%w: digest: %w", ErrHashMalformed, err)
	}

	// hashSecret writes only argonKeyLen-byte digests, so any other length is a
	// damaged hash, and deriving at an empty one would panic inside argon2.
	if len(digest) != argonKeyLen {
		return nil, nil, HashCost{}, fmt.Errorf("%w: digest is %d bytes, want %d", ErrHashMalformed, len(digest), argonKeyLen)
	}

	return salt, digest, params, nil
}

// redactHash keeps a malformed hash out of error messages beyond its
// shape-identifying head; the value is still a credential derivative.
func redactHash(encoded string) string {
	const head = 12

	if len(encoded) <= head {
		return encoded
	}

	return encoded[:head] + "..."
}

// verifyDecoy burns an argon2id derivation against a fixed salt so the
// unknown-key login path costs the same as a real comparison. Login passes the
// cost its Authenticator mints under, so raising the defaults raises both
// costs and keeps the timing oracle closed.
func verifyDecoy(secret string, cost HashCost) {
	salt := make([]byte, argonSaltLen)

	if secret == "" {
		secret = decoySecret
	}

	_ = argon2.IDKey([]byte(secret), salt, cost.Time, cost.MemoryKiB, cost.Threads, argonKeyLen)
}
