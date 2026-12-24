// Package links is the catalog of links that this computer's BezHook processes
// keep open. Each link is one small file owned by the process that serves it,
// so the command line and MCP servers see and stop each other's links without a
// background service or a shared lock.
package links

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/bezhook/publisher"
)

// Beat is how often an owner refreshes its files; a file that missed several
// beats belongs to a process that died without cleaning up.
const (
	Beat  = 2 * time.Second
	stale = 15 * time.Second
	gone  = 24 * time.Hour
)

// Dir is the catalog directory. The empty value is a catalog that is always
// empty, for a home directory that cannot be written.
type Dir string

var validID = regexp.MustCompile(`^[a-z2-7]{12}$`)

// Default is ~/.bezhook/links.
func Default() Dir {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return Dir(filepath.Join(home, ".bezhook", "links"))
}

func (d Dir) path(id string) (string, bool) {
	return filepath.Join(string(d), id+".json"), d != "" && validID.MatchString(id)
}

// Put writes one link. Callers may ignore the error: the link still works, it
// is only invisible to other processes.
func (d Dir) Put(g publisher.Grant) error {
	path, ok := d.path(g.ID)
	if !ok {
		return errors.New("no catalog for this link")
	}
	if err := os.MkdirAll(string(d), 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(g)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(string(d), ".link-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(raw)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Update rewrites a link that is still wanted. It writes into the existing file
// and never creates one, so a link withdrawn at the same moment stays withdrawn.
// The error is os.ErrNotExist when the link is gone.
func (d Dir) Update(g publisher.Grant) error {
	path, ok := d.path(g.ID)
	if !ok {
		return errors.New("no catalog for this link")
	}
	raw, err := json.Marshal(g)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if _, err = f.WriteAt(raw, 0); err == nil {
		err = f.Truncate(int64(len(raw)))
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// Remove withdraws a link; its owner notices within one beat and closes it.
func (d Dir) Remove(id string) bool {
	path, ok := d.path(id)
	return ok && os.Remove(path) == nil
}

// Touch refreshes a link and reports whether it is still wanted.
func (d Dir) Touch(id string, now time.Time) bool {
	path, ok := d.path(id)
	return ok && !errors.Is(os.Chtimes(path, now, now), os.ErrNotExist)
}

// List returns the links whose owners are alive.
func (d Dir) List(now time.Time) map[string]publisher.Grant {
	out := map[string]publisher.Grant{}
	entries, err := os.ReadDir(string(d))
	if d == "" || err != nil {
		return out
	}
	for _, entry := range entries {
		id, isLink := strings.CutSuffix(entry.Name(), ".json")
		path, ok := d.path(id)
		info, err := entry.Info()
		if !isLink || !ok || err != nil {
			continue
		}
		age := now.Sub(info.ModTime())
		if age > gone {
			_ = os.Remove(path)
		}
		if age > stale {
			continue
		}
		var g publisher.Grant
		if raw, err := os.ReadFile(path); err == nil && json.Unmarshal(raw, &g) == nil && g.ID == id {
			out[id] = g
		}
	}
	return out
}
