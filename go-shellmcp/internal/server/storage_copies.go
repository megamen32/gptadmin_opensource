package server

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// fileCopy is one whole backup or checkpoint. Its files go together: a backup
// without its artifact or a checkpoint without an object restores nothing.
type fileCopy struct {
	made     time.Time // of an unfinished one: when its newest file was written
	size     int64
	finished bool
	drop     func() error
}

// copyInProgress is how long an unfinished backup may still be in the making.
// An older one is what an interrupted backup left.
const copyInProgress = time.Hour

// copiesToDrop returns the copies that go, the oldest first in line. The newest
// finished one always stays, even when it alone is larger than the room.
func copiesToDrop(copies []fileCopy, room int64, now time.Time) []fileCopy {
	ordered := slices.Clone(copies)
	slices.SortStableFunc(ordered, func(a, b fileCopy) int { return b.made.Compare(a.made) })
	var drop []fileCopy
	newest := true
	for _, c := range ordered {
		switch {
		case !c.finished:
			if now.Sub(c.made) > copyInProgress {
				drop = append(drop, c)
			}
			continue
		case c.size <= room:
			room -= c.size
		case !newest:
			drop = append(drop, c)
		}
		newest = false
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
	var copies []fileCopy
	var err error
	roots := s.storageRoots()
	if slices.Contains(roots, s.fileBackupRoot()) {
		copies, err = s.backupCopies()
	}
	checkpoints := slices.Contains(roots, s.fileCheckpointRoot())
	if checkpoints {
		saved, listErr := s.checkpointCopies()
		copies, err = append(copies, saved...), errors.Join(err, listErr)
	}
	for _, c := range copiesToDrop(copies, room, time.Now()) {
		err = errors.Join(err, c.drop())
	}
	if checkpoints {
		_, _, gcErr := s.checkpointGC()
		err = errors.Join(err, gcErr)
	}
	return err
}

// backupCopies lists the backups as they lie on the disk. meta.json is written
// last, so a backup with it is finished.
func (s *Server) backupCopies() ([]fileCopy, error) {
	root := s.fileBackupRoot()
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var copies []fileCopy
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		c := fileCopy{drop: func() error { return os.RemoveAll(dir) }}
		c.size, c.made = treeSize(dir)
		if meta, err := readBackupMeta(dir); err == nil {
			c.finished = true
			// A restore writes meta.json again, so its file time is not the age.
			if created, err := time.Parse(time.RFC3339, meta.CreatedAt); err == nil {
				c.made = created
			}
			c.drop = func() error {
				if err := os.RemoveAll(dir); err != nil {
					return err
				}
				return appendBackupManifest(root, map[string]any{"event": "quota", "backup_id": meta.BackupID, "time": time.Now().UTC().Format(time.RFC3339)})
			}
		}
		copies = append(copies, c)
	}
	return copies, err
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
		copies = append(copies, fileCopy{made: made, size: size, finished: true, drop: func() error { return os.Remove(path) }})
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
