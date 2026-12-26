package hub

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func taskWriterFixture(t *testing.T) (*Server, func(key string) error) {
	t.Helper()
	s := New(Config{ConfigDir: t.TempDir()})
	s.mu.Lock()
	_, err := s.ensureTaskOwnerLocked()
	s.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, func(key string) error {
		return s.withTaskDatabase(func(tx *taskTransaction) error {
			_, err := tx.tx.Exec(`INSERT INTO task_records(kind,key,updated,done,payload,revision) VALUES('shell',?,1,0,'{}',1)`, key)
			return err
		})
	}
}

func countTaskRecords(t *testing.T, path string) (n int) {
	t.Helper()
	db, err := openTaskDatabase(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRow(`SELECT count(*) FROM task_records`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Closing the last connection copies the journal into the database and deletes
// it: four more waits for the disk after the one that made the change durable.
func TestTaskChangesDoNotRebuildTheJournal(t *testing.T) {
	s, change := taskWriterFixture(t)
	if err := change("1"); err != nil {
		t.Fatal(err)
	}
	path := s.taskDatabasePath()
	journal, err := os.Stat(path + "-wal")
	if err != nil {
		t.Fatalf("the journal was deleted after a change: %v", err)
	}
	database, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		if err := change(fmt.Sprint("more", i)); err != nil {
			t.Fatal(err)
		}
	}
	if now, err := os.Stat(path + "-wal"); err != nil || !os.SameFile(now, journal) {
		t.Fatalf("the journal was rebuilt: %v", err)
	}
	if now, err := os.ReadFile(path); err != nil || string(now) != string(database) {
		t.Fatalf("small changes rewrote the database: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + "-wal"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the journal outlived the runtime: %v", err)
	}
	if err := change("after close"); err != nil {
		t.Fatal(err)
	}
	if n := countTaskRecords(t, path); n != 7 {
		t.Fatalf("%d of 7 changes were kept", n)
	}
}

// The database and its journal as they are right after an answer are all that a
// killed process leaves. Every answered change must be in them.
func TestAnsweredTaskChangesSurviveKill(t *testing.T) {
	s, change := taskWriterFixture(t)
	path := s.taskDatabasePath()
	for i := range 30 {
		if err := change(fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
		if i%10 != 9 {
			continue
		}
		left := filepath.Join(t.TempDir(), taskDatabaseFilename)
		for _, suffix := range []string{"", "-wal"} {
			data, err := os.ReadFile(path + suffix)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(left+suffix, data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if n := countTaskRecords(t, left); n != i+1 {
			t.Fatalf("%d of %d answered changes survived", n, i+1)
		}
	}
}

// The kept journal is folded into the database by size, also while readers
// come and go, and does not grow with every change.
func TestTaskJournalStaysBounded(t *testing.T) {
	s, _ := taskWriterFixture(t)
	payload := `{"pad":"` + strings.Repeat("x", 100<<10) + `"}`
	for i := range 150 {
		if err := s.withTaskDatabase(func(tx *taskTransaction) error {
			_, err := tx.tx.Exec(`INSERT INTO task_records(kind,key,updated,done,payload,revision) VALUES('shell',?,1,0,?,1)`, fmt.Sprint(i), payload)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.withTaskReadDatabase(func(*sql.Tx) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	journal, err := os.Stat(s.taskDatabasePath() + "-wal")
	if err != nil || journal.Size() > 6<<20 {
		t.Fatalf("the journal holds %d bytes of 15 MB written: %v", journal.Size(), err)
	}
}

func TestTaskChangeAfterFailureAndReplacedFile(t *testing.T) {
	s, change := taskWriterFixture(t)
	if err := change("1"); err != nil {
		t.Fatal(err)
	}
	if err := change("1"); err == nil {
		t.Fatal("a duplicate key was accepted")
	}
	if err := change("2"); err != nil {
		t.Fatalf("a failed change broke the next one: %v", err)
	}
	path := s.taskDatabasePath()
	for _, suffix := range []string{"-wal", "-shm", ""} {
		if err := os.Rename(path+suffix, path+suffix+".old"); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Skipf("an open database cannot be replaced here: %v", err)
		}
	}
	if err := change("3"); err != nil {
		t.Fatal(err)
	}
	if n := countTaskRecords(t, path); n != 1 {
		t.Fatalf("the change went to the replaced file: %d records", n)
	}
}

func TestTaskChangesAtOnce(t *testing.T) {
	s, change := taskWriterFixture(t)
	var all sync.WaitGroup
	for i := range 40 {
		all.Go(func() {
			if err := change(fmt.Sprint(i % 20)); errors.Is(err, errTaskWriterBusy) {
				t.Error(err)
			}
		})
	}
	all.Wait()
	if n := countTaskRecords(t, s.taskDatabasePath()); n != 20 {
		t.Fatalf("%d of 20 changes were kept", n)
	}
}
