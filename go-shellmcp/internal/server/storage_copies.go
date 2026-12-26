package server

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"
)

// fileCopy is one whole backup or checkpoint. Its files go together: a backup
// without its artifact or a checkpoint without an object restores nothing.
type fileCopy struct {
	made time.Time
	size int64
	drop func() error
}

// copyInProgress is how long a backup without meta.json may still be in the
// making. An older one is what an interrupted backup left.
const copyInProgress = time.Hour

// copiesToDrop chooses among copies ordered from the newest. The newest one
// always stays, even when it alone is larger than the room.
func copiesToDrop(copies []fileCopy, room int64) []fileCopy {
	var drop []fileCopy
	for i, c := range copies {
		switch {
		case c.size <= room:
			room -= c.size
		case i > 0:
			drop = append(drop, c)
		}
	}
	return drop
}

// reclaimCopies removes the oldest backups and checkpoints until the rest fit.
func (s *Server) reclaimCopies(room int64) error {
	if !checkpointMu.TryLock() {
		s.storageChanged() // a checkpoint is being saved or restored
		return nil
	}
	defer checkpointMu.Unlock()
	// The roots of copies count, and are ours to clean, only when configured.
	var copies, drop []fileCopy
	var err error
	roots := s.storageRoots()
	if slices.Contains(roots, s.fileBackupRoot()) {
		copies, drop, err = s.backupCopies(time.Now())
	}
	checkpoints := slices.Contains(roots, s.fileCheckpointRoot())
	if checkpoints {
		saved, listErr := s.checkpointCopies()
		copies, err = append(copies, saved...), errors.Join(err, listErr)
	}
	sort.SliceStable(copies, func(i, j int) bool { return copies[i].made.After(copies[j].made) })
	for _, c := range append(drop, copiesToDrop(copies, room)...) {
		err = errors.Join(err, c.drop())
	}
	if checkpoints {
		_, _, gcErr := s.checkpointGC()
		err = errors.Join(err, gcErr)
	}
	return err
}

// backupCopies returns the finished backups and what interrupted ones left.
func (s *Server) backupCopies(now time.Time) (copies, leftovers []fileCopy, err error) {
	root := s.fileBackupRoot()
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		id, dir := entry.Name(), filepath.Join(root, entry.Name())
		size, touched := treeSize(dir)
		remove := func() error { return os.RemoveAll(dir) }
		if _, err := readBackupMeta(dir); err != nil {
			if now.Sub(touched) > copyInProgress {
				leftovers = append(leftovers, fileCopy{drop: remove})
			}
			continue
		}
		copies = append(copies, fileCopy{made: touched, size: size, drop: func() error {
			if err := remove(); err != nil {
				return err
			}
			return appendBackupManifest(root, map[string]any{"event": "quota", "backup_id": id, "time": now.UTC().Format(time.RFC3339)})
		}})
	}
	return copies, leftovers, err
}

// checkpointCopies counts an object that several checkpoints share once, for the
// newest of them. The objects themselves go with checkpointGC.
func (s *Server) checkpointCopies() ([]fileCopy, error) {
	manifests, err := s.checkpointList(0)
	counted := map[string]bool{}
	var copies []fileCopy
	for _, m := range manifests { // from the newest
		path := s.checkpointManifestPath(m.CheckpointID)
		made, timeErr := time.Parse(time.RFC3339Nano, m.CreatedAt)
		if timeErr != nil {
			continue
		}
		size := fileSize(path)
		for _, e := range m.Entries {
			if object, err := s.checkpointObjectPath(e.SHA256); err == nil && !counted[object] {
				counted[object] = true
				size += fileSize(object)
			}
		}
		copies = append(copies, fileCopy{made: made, size: size, drop: func() error { return os.Remove(path) }})
	}
	return copies, err
}

func fileSize(path string) int64 {
	if info, err := os.Lstat(path); err == nil {
		return info.Size()
	}
	return 0
}

// treeSize returns the bytes below dir and when its newest file was written.
func treeSize(dir string) (size int64, touched time.Time) {
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		info, err := d.Info()
		if err != nil || d.IsDir() {
			return nil
		}
		size += info.Size()
		if info.ModTime().After(touched) {
			touched = info.ModTime()
		}
		return nil
	})
	if touched.IsZero() { // an empty directory: a backup has just begun, or never went on
		if info, err := os.Lstat(dir); err == nil {
			touched = info.ModTime()
		}
	}
	return size, touched
}
