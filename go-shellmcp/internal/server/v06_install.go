package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority"
)

// InstallV06Rights is an offline operator action. Never start a server or
// generate an executor identity while importing an owner decision.
func InstallV06Rights(dir, domain, owner string, input io.Reader) (string, error) {
	id, err := loadExistingStandaloneIdentity(dir)
	if err != nil || filepath.Clean(dir) != dir {
		return "", errors.New("expected an existing executor identity in an absolute, clean 0700 directory")
	}
	binding := explicitV06LocalAnchor{Domain: domain, Executor: id.ServerID, Owner: owner}
	anchor, err := binding.anchor(id.ServerID)
	if err != nil {
		return "", errors.New("invalid trusted owner public key")
	}
	path := filepath.Join(dir, "v06-authority-anchor.json")
	_, statErr := os.Lstat(path)
	create := errors.Is(statErr, os.ErrNotExist)
	if !create {
		var existing explicitV06LocalAnchor
		if readStandaloneAuthorityFile(dir, path, &existing) != nil || existing != binding {
			return "", errors.New("existing V06 anchor is invalid or differs from the supplied trust binding")
		}
	}
	if err := authority.InstallV06Rights(dir, anchor, input); err != nil {
		return "", fmt.Errorf("install signed V06 rights: %w", err)
	}
	if create {
		if err := publishV06Anchor(dir, path, binding); err != nil {
			return "", fmt.Errorf("rights stored; retry anchor publication with the same inputs: %w", err)
		}
	}
	return path, nil
}

func publishV06Anchor(dir, path string, binding explicitV06LocalAnchor) error {
	f, err := os.CreateTemp(dir, ".v06-anchor-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(binding); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	// Publish the complete private file without replacing a concurrent pin.
	if err := os.Link(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
