package owlet

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// TokenFile keeps the newest refresh token across restarts. It remembers
// which OWLET_REFRESH_TOKEN it started from: a new token in the environment
// (after babycam login) wins over the saved one.
type TokenFile struct {
	Path string
}

type tokenFile struct {
	Seed  string `json:"seed"` // hash of the OWLET_REFRESH_TOKEN it came from
	Token string `json:"token"`
}

func seedOf(s string) string {
	h := sha256.Sum256([]byte(strings.TrimSpace(s)))
	return hex.EncodeToString(h[:8])
}

// Load returns the token to start with: the saved one when it descends from
// env, otherwise env itself.
func (f TokenFile) Load(env string) (string, error) {
	if b, err := os.ReadFile(f.Path); err == nil {
		var saved tokenFile
		if json.Unmarshal(b, &saved) == nil && saved.Seed == seedOf(env) && saved.Token != "" {
			return saved.Token, nil
		}
	}
	if env = strings.TrimSpace(env); env == "" {
		return "", errors.New("empty refresh token")
	}
	return env, nil
}

// Save stores token as the successor of env, readable by the agent only.
func (f TokenFile) Save(env, token string) error {
	b, err := json.Marshal(tokenFile{Seed: seedOf(env), Token: token})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(f.Path), 0o750); err != nil {
		return err
	}
	tmp := f.Path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, f.Path)
}
