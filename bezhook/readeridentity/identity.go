// Package readeridentity manages the private, stable identity of one Reader installation.
package readeridentity

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Identity is private installation material; callers must never log Key.
type Identity struct {
	Key   string
	Label string
}

// Prepare creates a new private identity only when create is true and the
// installation directory does not exist. Existing identities are never replaced.
func Prepare(dir string, create bool) (Identity, error) {
	if dir == "" {
		return Identity{}, errors.New("identity directory required")
	}
	created := false
	if create {
		err := createPrivateDir(dir)
		if err == nil {
			created = true
		} else if !os.IsExist(err) {
			return Identity{}, err
		}
	}
	if err := checkPrivate(dir, true); err != nil {
		return Identity{}, fmt.Errorf("identity directory unavailable: %w", err)
	}
	path := filepath.Join(dir, "reader.key")
	if created {
		var key [32]byte
		if _, err := rand.Read(key[:]); err != nil {
			return Identity{}, err
		}
		tmp, err := os.CreateTemp(dir, ".reader-key-")
		if err != nil {
			return Identity{}, err
		}
		name := tmp.Name()
		defer os.Remove(name)
		if err = checkPrivate(name, false); err == nil {
			_, err = tmp.WriteString(hex.EncodeToString(key[:]))
		}
		if err == nil {
			err = tmp.Sync()
		}
		if closeErr := tmp.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return Identity{}, err
		}
		if err = os.Link(name, path); err != nil {
			return Identity{}, err
		}
	}
	if err := checkPrivate(path, false); err != nil {
		return Identity{}, fmt.Errorf("identity key unavailable: %w", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Identity{}, err
	}
	key := strings.TrimSpace(string(data))
	if len(key) != 64 || key != strings.ToLower(key) {
		return Identity{}, errors.New("invalid reader identity")
	}
	raw, err := hex.DecodeString(key)
	if err != nil {
		return Identity{}, errors.New("invalid reader identity")
	}
	sum := sha256.Sum256(raw)
	return Identity{Key: key, Label: "u-" + hex.EncodeToString(sum[:16])}, nil
}
