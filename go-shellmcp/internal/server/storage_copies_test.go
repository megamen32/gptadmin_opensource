package server

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// copiesServer keeps one MiB in all, and its audit alone takes twice that.
func copiesServer(t *testing.T) (*Server, string) {
	t.Helper()
	home := t.TempDir()
	s := keeperServer(t, func(c *Config) { c.DefaultHome = home; c.StorageLimitBytes = 1 << 20 })
	if err := os.WriteFile(s.cfg.AuditLog, make([]byte, 2<<20), 0600); err != nil {
		t.Fatal(err)
	}
	return s, home
}

func walkStorage(t *testing.T, s *Server) {
	t.Helper()
	if err := s.enforceStorage(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.pruneHistory(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
}

func writeSized(t *testing.T, path string, fill byte, size int) {
	t.Helper()
	data := make([]byte, size)
	for i := range data { // does not compress
		data[i] = byte(i*i>>3) ^ byte(i>>8)*31 ^ fill
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func backup(t *testing.T, s *Server, path string) string {
	t.Helper()
	meta, err := s.fileBackupCreate(fileBackupArgs{Path: path, Label: filepath.Base(path)})
	if err != nil {
		t.Fatal(err)
	}
	return meta.BackupID
}

func backupIDs(t *testing.T, s *Server) map[string]bool {
	t.Helper()
	list, err := s.fileBackupList(0)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, meta := range list {
		ids[meta.BackupID] = true
		if _, err := os.Stat(meta.Artifact); err != nil {
			t.Errorf("backup %s is listed but cannot be restored: %v", meta.BackupID, err)
		}
	}
	return ids
}

// The audit and spills never go by themselves. They must not cost the owner the
// copy made before an edit, nor the answers of the last days.
func TestLargeAuditLeavesBackupsAndHistory(t *testing.T) {
	s, home := copiesServer(t)
	file := filepath.Join(home, "config")
	writeSized(t, file, 1, 1000)
	id := backup(t, s, file)
	saved, err := s.mcpFileCheckpoint(map[string]any{"path": file})
	if err != nil {
		t.Fatal(err)
	}
	fillHistory(t, s, 40, 48*time.Hour)
	walkStorage(t, s)
	if !backupIDs(t, s)[id] {
		t.Error("a large audit erased the backup")
	}
	if err := os.WriteFile(file, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	checkpoint := saved["structuredContent"].(map[string]any)["checkpoint_id"]
	if _, err := s.mcpFileCheckpoint(map[string]any{"action": "restore", "checkpoint_id": checkpoint}); err != nil {
		t.Errorf("a large audit broke the checkpoint: %v", err)
	}
	if left, err := os.ReadDir(s.historyDir()); err != nil || len(left) != 40 {
		t.Errorf("a large audit left %d of 40 history files, %v", len(left), err)
	}
	if s.storageOverflowBytes.Load() <= 0 {
		t.Error("the overflow is not reported")
	}
}

func TestBackupsKeepToTheirShare(t *testing.T) {
	s, home := copiesServer(t)
	var ids []string
	for i := range 6 {
		file := filepath.Join(home, fmt.Sprintf("file%d", i))
		writeSized(t, file, byte(i), 60<<10)
		ids = append(ids, backup(t, s, file))
	}
	walkStorage(t, s)
	left := backupIDs(t, s)
	if len(left) != 3 || !left[ids[3]] || !left[ids[4]] || !left[ids[5]] {
		t.Fatalf("a fifth of 1 MiB holds the newest three backups of 60 KiB; left %v of %v", left, ids)
	}
	// One backup above the whole share stays while it is the newest, and does
	// not push out the others.
	big := filepath.Join(home, "big")
	writeSized(t, big, 9, 300<<10)
	bigID := backup(t, s, big)
	walkStorage(t, s)
	if left = backupIDs(t, s); len(left) != 4 || !left[bigID] {
		t.Fatalf("after a backup of 300 KiB: %v", left)
	}
	next := backup(t, s, filepath.Join(home, "file0"))
	walkStorage(t, s)
	if left = backupIDs(t, s); left[bigID] || !left[next] {
		t.Fatalf("the large backup is not the newest any more: %v", left)
	}
}

// Checkpoints share equal files. One that stays must remain whole.
func TestCheckpointsGoWhole(t *testing.T) {
	s, home := copiesServer(t)
	dir := filepath.Join(home, "project")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	writeSized(t, filepath.Join(dir, "same"), 100, 50<<10)
	for i := range 6 {
		writeSized(t, filepath.Join(dir, "changing"), byte(i), 60<<10)
		if _, err := s.mcpFileCheckpoint(map[string]any{"path": dir}); err != nil {
			t.Fatal(err)
		}
	}
	walkStorage(t, s)
	left, err := s.checkpointList(0)
	if err != nil || len(left) == 0 || len(left) == 6 {
		t.Fatalf("%d checkpoints left, %v", len(left), err)
	}
	for _, m := range left {
		for _, e := range m.Entries {
			if e.SHA256 == "" {
				continue
			}
			if object, err := s.checkpointObjectPath(e.SHA256); err != nil {
				t.Error(err)
			} else if _, err := os.Stat(object); err != nil {
				t.Errorf("checkpoint %s lost a file: %v", m.CheckpointID, err)
			}
		}
	}
	use, err := s.measureStorage(t.Context())
	if err != nil || use.copies > use.copiesRoom(1<<20) {
		t.Errorf("checkpoints take %d bytes, %v", use.copies, err)
	}
}

// A backup is being written before it has its meta.json.
func TestUnfinishedBackupIsLeftAlone(t *testing.T) {
	s, _ := copiesServer(t)
	for name, age := range map[string]time.Duration{"writing": 0, "interrupted": 2 * copyInProgress} {
		path := filepath.Join(s.fileBackupRoot(), name, "artifact")
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		writeSized(t, path, 1, 300<<10)
		stamp := time.Now().Add(-age)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	walkStorage(t, s)
	if _, err := os.Stat(filepath.Join(s.fileBackupRoot(), "writing", "artifact")); err != nil {
		t.Errorf("a backup in progress lost its file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.fileBackupRoot(), "interrupted")); !os.IsNotExist(err) {
		t.Errorf("an interrupted backup stays: %v", err)
	}
}

// Restoring an old backup writes its meta.json again. That does not make it newer
// than the copy made before the next edit.
func TestRestoredBackupKeepsItsAge(t *testing.T) {
	s, home := copiesServer(t)
	var ids []string
	for i := range 4 {
		file := filepath.Join(home, fmt.Sprintf("file%d", i))
		writeSized(t, file, byte(i), 60<<10)
		ids = append(ids, backup(t, s, file))
	}
	if _, err := s.fileBackupRestore(fileBackupArgs{BackupID: ids[0], Overwrite: true}); err != nil {
		t.Fatal(err)
	}
	walkStorage(t, s)
	if left := backupIDs(t, s); len(left) != 3 || left[ids[0]] {
		t.Fatalf("the restored oldest backup %s pushed out a newer one: %v", ids[0], left)
	}
}

func TestCopiesToDrop(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	hour := func(ago int, size int64, finished bool) fileCopy {
		return fileCopy{made: now.Add(-time.Duration(ago) * time.Hour), size: size, finished: finished}
	}
	for name, c := range map[string]struct {
		copies []fileCopy
		want   []int // hours ago
	}{
		"all fit":                     {[]fileCopy{hour(1, 50, true), hour(2, 50, true)}, nil},
		"the oldest goes":             {[]fileCopy{hour(3, 50, true), hour(1, 50, true), hour(2, 50, true)}, []int{3}},
		"the newest stays though big": {[]fileCopy{hour(1, 500, true), hour(2, 60, true), hour(3, 60, true)}, []int{3}},
		"a big old one goes":          {[]fileCopy{hour(1, 60, true), hour(2, 500, true), hour(3, 40, true)}, []int{2}},
		"unfinished":                  {[]fileCopy{hour(0, 500, false), hour(2, 1, false), hour(3, 500, true)}, []int{2}},
	} {
		var got []int
		for _, d := range copiesToDrop(c.copies, 100, now) {
			got = append(got, int(now.Sub(d.made)/time.Hour))
		}
		if fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("%s: dropped those of %v hours ago, want %v", name, got, c.want)
		}
	}
}

func TestStorageShares(t *testing.T) {
	for _, c := range []struct {
		use             storageUse
		copies, history int64
	}{
		{storageUse{}, 100, 100},
		{storageUse{mandatory: 300}, 20, 40},
		{storageUse{mandatory: 10, history: 90}, 50, 90},             // history yields
		{storageUse{mandatory: 10, history: 90, copies: 50}, 50, 40}, // down to its share
		{storageUse{mandatory: 10, history: 20, copies: 70}, 70, 40},
	} {
		if copies, history := c.use.copiesRoom(100), c.use.historyRoom(100); copies != c.copies || history != c.history {
			t.Errorf("%+v leaves %d for copies and %d for history, want %d and %d", c.use, copies, history, c.copies, c.history)
		}
	}
}
