package auth

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func writeFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "keys.yaml")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAuthenticate(t *testing.T) {
	keys, err := LoadKeys(writeFile(t, "keys:\n  - {id: demo, tenant: acme, sha256: "+Hash("tg-secret")+"}\n"))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		key     string
		want    Identity
		wantErr error
	}{
		{"tg-secret", Identity{KeyID: "demo", Tenant: "acme"}, nil},
		{"", Identity{}, ErrMissingKey},
		{"wrong", Identity{}, ErrUnknownKey},
	}
	for _, tt := range tests {
		got, err := keys.Authenticate(tt.key)
		if !errors.Is(err, tt.wantErr) || got != tt.want {
			t.Errorf("Authenticate(%q) = %+v, %v; want %+v, %v", tt.key, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestNilKeysIsAnonymous(t *testing.T) {
	var k *Keys
	got, err := k.Authenticate("")
	if err != nil || got != Anonymous {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestLoadKeysRejectsBadEntries(t *testing.T) {
	for name, content := range map[string]string{
		"short hash":  "keys:\n  - {id: a, tenant: t, sha256: abcd}\n",
		"bad id":      "keys:\n  - {id: 'A B', tenant: t, sha256: " + Hash("x") + "}\n",
		"duplicate":   "keys:\n  - {id: a, tenant: t, sha256: " + Hash("x") + "}\n  - {id: b, tenant: t, sha256: " + Hash("x") + "}\n",
		"invalid yml": "keys: [",
	} {
		if _, err := LoadKeys(writeFile(t, content)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestValidName(t *testing.T) {
	for s, want := range map[string]bool{
		"ticket-classifier": true, "rag_qa.v2": true, "a": true,
		"": false, "Upper": false, "-lead": false, "has space": false, "x/y": false,
	} {
		if got := ValidName(s); got != want {
			t.Errorf("ValidName(%q) = %v", s, got)
		}
	}
}
