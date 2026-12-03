// Package auth resolves Tokengate API keys to a key id and tenant. Only SHA-256 hashes
// of keys are stored.
package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"

	"go.yaml.in/yaml/v3"
)

// Header carries the client's Tokengate key.
const Header = "X-Tokengate-Key"

// Identity is the caller resolved from a key.
type Identity struct {
	KeyID  string
	Tenant string
}

// Anonymous is used when authentication is disabled (local development only).
var Anonymous = Identity{KeyID: "anonymous", Tenant: "default"}

// Errors returned by Authenticate.
var (
	ErrMissingKey = errors.New("missing " + Header + " header")
	ErrUnknownKey = errors.New("invalid Tokengate key")
)

// Keys maps key hashes to identities. A nil *Keys disables authentication.
type Keys struct {
	byHash map[[sha256.Size]byte]Identity
}

type keysFile struct {
	Keys []struct {
		ID     string `yaml:"id"`
		Tenant string `yaml:"tenant"`
		SHA256 string `yaml:"sha256"`
	} `yaml:"keys"`
}

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// ValidName reports whether s is a valid key id, tenant or feature name. Names become
// metric labels and ClickHouse keys, so they are restricted to a small safe alphabet.
func ValidName(s string) bool { return namePattern.MatchString(s) }

// LoadKeys reads a YAML file of hashed keys.
func LoadKeys(path string) (*Keys, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f keysFile
	if err := yaml.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	k := &Keys{byHash: make(map[[sha256.Size]byte]Identity, len(f.Keys))}
	for i, e := range f.Keys {
		if !ValidName(e.ID) || !ValidName(e.Tenant) {
			return nil, fmt.Errorf("%s: key %d: invalid id or tenant", path, i)
		}
		raw, err := hex.DecodeString(e.SHA256)
		if err != nil || len(raw) != sha256.Size {
			return nil, fmt.Errorf("%s: key %q: sha256 must be 64 hex characters", path, e.ID)
		}
		var h [sha256.Size]byte
		copy(h[:], raw)
		if _, dup := k.byHash[h]; dup {
			return nil, fmt.Errorf("%s: key %q: duplicate hash", path, e.ID)
		}
		k.byHash[h] = Identity{KeyID: e.ID, Tenant: e.Tenant}
	}
	return k, nil
}

// Authenticate resolves the presented key. With a nil receiver every caller is Anonymous.
func (k *Keys) Authenticate(presented string) (Identity, error) {
	if k == nil {
		return Anonymous, nil
	}
	if presented == "" {
		return Identity{}, ErrMissingKey
	}
	id, ok := k.byHash[sha256.Sum256([]byte(presented))]
	if !ok {
		return Identity{}, ErrUnknownKey
	}
	return id, nil
}

// Hash returns the hex SHA-256 of a key, as stored in the keys file.
func Hash(key string) string {
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:])
}
