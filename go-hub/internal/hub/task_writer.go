package hub

import (
	"database/sql"
	"errors"
	"os"
	"sync/atomic"
	"time"
)

// taskWriter is the one connection on which this process changes its task
// database. When the last connection closes, SQLite copies the journal into the
// database and deletes it, so a connection per change waited for the disk five
// times instead of once. It lives as long as the task owner lock.
//
// Nothing in this process may open and close the database file other than
// through SQLite: closing any descriptor of a file drops all POSIX locks that the
// process holds on it, and then another process may delete the journal in use.
type taskWriter struct {
	turn   chan struct{} // whoever holds the only token owns db and file
	db     *sql.DB
	file   os.FileInfo
	closed atomic.Bool
}

// taskWriterWait is as long as SQLite itself waits for another writer.
const taskWriterWait = 10 * time.Second

var errTaskWriterBusy = errors.New("another change of the task database takes too long: database is locked")

func newTaskWriter() *taskWriter { return &taskWriter{turn: make(chan struct{}, 1)} }

// begin starts a change. end must follow the end of tx, with its outcome.
func (w *taskWriter) begin(path string) (tx *sql.Tx, end func(error), err error) {
	select {
	case w.turn <- struct{}{}:
	case <-time.After(taskWriterWait):
		return nil, nil, errTaskWriterBusy
	}
	if err = w.open(path); err == nil {
		tx, err = w.db.Begin()
	}
	if err != nil {
		w.end(err)
		return nil, nil, err
	}
	return tx, w.end, nil
}

// end keeps the connection for the next change unless this one failed on it.
func (w *taskWriter) end(err error) {
	if err != nil || w.closed.Load() {
		_ = w.discard()
	}
	<-w.turn
	if w.closed.Load() {
		_ = w.close() // close came between the look above and the token
	}
}

// open makes db a connection to the file that path names now.
func (w *taskWriter) open(path string) error {
	if file, err := os.Stat(path); w.db != nil && err == nil && os.SameFile(file, w.file) {
		return nil
	}
	_ = w.discard()
	db, err := openTaskDatabase(path)
	if err != nil {
		return err
	}
	w.db = db
	w.file, err = os.Stat(path)
	return err
}

func (w *taskWriter) discard() error {
	db := w.db
	w.db, w.file = nil, nil
	if db == nil {
		return nil
	}
	return db.Close()
}

// close does not wait for a change that is still running: that one closes the
// connection itself when it ends. A later change opens one for itself alone.
func (w *taskWriter) close() error {
	w.closed.Store(true)
	select {
	case w.turn <- struct{}{}:
		err := w.discard()
		<-w.turn
		return err
	default:
		return nil
	}
}
