package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/megamen32/gptadmin/bezhook/publisher/lease"
)

type snapshot struct {
	Version int                    `json:"version"`
	Grants  map[string]lease.Grant `json:"grants"`
}

func validHex(s string, n int) bool {
	if len(s) != n || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func validateSnapshot(s snapshot) bool {
	if s.Version != 1 || s.Grants == nil {
		return false
	}
	identities := make(map[string]bool)
	for name, grant := range s.Grants {
		if !lease.ValidName(name, nil) || grant.Name != name || !strings.HasPrefix(grant.Identity, "u-") || !validHex(strings.TrimPrefix(grant.Identity, "u-"), 32) || !validHex(grant.RunID, 64) || grant.Expires.IsZero() || identities[grant.Identity] {
			return false
		}
		identities[grant.Identity] = true
	}
	return true
}

func loadState(path string) (map[string]lease.Grant, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]lease.Grant{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 16<<20+1))
	if err != nil || len(data) > 16<<20 {
		return nil, errors.New("cannot read state")
	}
	var s snapshot
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&s) != nil || dec.Decode(new(any)) != io.EOF || !validateSnapshot(s) {
		return nil, errors.New("invalid state")
	}
	return s.Grants, nil
}

func saveState(path string, grants map[string]lease.Grant) error {
	data, err := json.Marshal(snapshot{Version: 1, Grants: grants})
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".reader-gate-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
