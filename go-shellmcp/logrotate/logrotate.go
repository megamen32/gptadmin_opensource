// Package logrotate bounds an append-only journal: a full file is set aside,
// compressed in the background and deleted from the oldest part on. The path
// always names a journal that can be appended to.
package logrotate

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// Grace is how long a file set aside is left alone: a writer that opened it
	// before may still finish its line.
	Grace = 10 * time.Minute
	// pieceBytes of journal become one compressed file, the unit of deletion.
	pieceBytes  = 16 << 20
	readBytes   = 256 << 10
	asideSuffix = ".aside"
)

// Options say when to rotate and what the new file starts with.
type Options struct {
	Segment int64  // rotate at this size
	Tail    int64  // carry about this much of the newest text over, for readers of the recent part
	Header  []byte // first line of the new file, with its newline
	Durable bool   // writers sync every line: the swap syncs what it moves, too
	// Swap runs replace while nobody appends. It must call replace once.
	Swap func(replace func() error) error
}

// Rotate sets the journal aside when it has reached the segment size. Only the
// swap itself needs writers to wait; the tail is copied before it.
func Rotate(path string, now time.Time, o Options) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) || err == nil && (!info.Mode().IsRegular() || info.Size() < o.Segment) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	source, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer source.Close()
	cut, err := lineStart(source, max(info.Size()-o.Tail, 0), info.Size())
	if err != nil {
		return false, err
	}
	fresh := path + ".new"
	target, err := os.OpenFile(fresh, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return false, err
	}
	done := false
	defer func() {
		target.Close()
		if !done {
			os.Remove(fresh)
		}
	}()
	if _, err := target.Write(o.Header); err != nil {
		return false, err
	}
	copied, err := io.Copy(target, io.NewSectionReader(source, cut, info.Size()-cut))
	if err == nil {
		err = target.Sync()
	}
	if err != nil {
		return false, err
	}
	aside := fmt.Sprintf("%s.%d-%d%s", path, now.UnixMilli(), cut, asideSuffix)
	err = o.Swap(func() error {
		// What was appended while the tail was copied.
		if _, err := io.Copy(target, io.NewSectionReader(source, cut+copied, 1<<62)); err != nil {
			return err
		}
		if o.Durable {
			if err := target.Sync(); err != nil {
				return err
			}
		}
		if err := target.Close(); err != nil {
			return err
		}
		if runtime.GOOS == "windows" {
			source.Close() // an open file cannot be renamed there
			if err := os.Rename(path, aside); err != nil {
				return err
			}
			if err := os.Rename(fresh, path); err != nil {
				return errors.Join(err, os.Rename(aside, path))
			}
			return nil
		}
		// Another process may append at any moment: the path never disappears.
		if err := os.Link(path, aside); err != nil {
			return err
		}
		if err := os.Rename(fresh, path); err != nil {
			return errors.Join(err, os.Remove(aside))
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	done = true
	return true, syncDir(filepath.Dir(path))
}

// lineStart returns the start of the first whole line at or after from.
func lineStart(f *os.File, from, size int64) (int64, error) {
	if from == 0 {
		return 0, nil
	}
	buf := make([]byte, 32<<10)
	for at := from - 1; at < size; {
		n, err := f.ReadAt(buf, at)
		if i := slices.Index(buf[:n], '\n'); i >= 0 {
			return at + int64(i) + 1, nil
		}
		at += int64(n)
		if errors.Is(err, io.EOF) || n == 0 {
			break
		}
		if err != nil {
			return 0, err
		}
	}
	return size, nil
}

type asideFile struct {
	path  string
	at    time.Time
	bytes int64 // the rest was carried over to the next file
}

func parseAside(path, name string) (asideFile, bool) {
	stem, ok := strings.CutSuffix(name, asideSuffix)
	stamp, bytes, both := strings.Cut(strings.TrimPrefix(stem, path+"."), "-")
	at, errAt := strconv.ParseInt(stamp, 10, 64)
	n, errN := strconv.ParseInt(bytes, 10, 64)
	return asideFile{path: name, at: time.UnixMilli(at), bytes: n}, ok && both && errAt == nil && errN == nil && n >= 0
}

// Files lists what belongs to the journal beside the journal itself, compressed
// parts from the oldest.
func Files(path string) (aside, packed []string) {
	dir, base := filepath.Split(path)
	entries, _ := os.ReadDir(filepath.Clean(dir + "."))
	for _, entry := range entries {
		rest, ours := strings.CutPrefix(entry.Name(), base+".")
		if !ours || rest == "" || rest[0] < '0' || rest[0] > '9' {
			continue
		}
		name := path + "." + rest
		if _, ok := parseAside(path, name); ok {
			aside = append(aside, name)
		} else if strings.HasSuffix(name, ".gz") {
			packed = append(packed, name)
		}
	}
	return aside, packed // ReadDir sorts, and the stamps have equal length
}

// Bytes is what the files of Files take.
func Bytes(path string) (total int64) {
	aside, packed := Files(path)
	for _, name := range append(aside, packed...) {
		if info, err := os.Lstat(name); err == nil {
			total += info.Size()
		}
	}
	return total
}

// Compact compresses what was set aside and keeps at most keep bytes of it. It
// reads no faster than rate bytes a second, so that a slow disk stays usable.
// An interrupted run goes on with the next call.
func Compact(ctx context.Context, path string, now time.Time, keep, rate int64) error {
	aside, _ := Files(path)
	for _, name := range aside {
		file, _ := parseAside(path, name)
		if now.Sub(file.at) < Grace {
			continue
		}
		if err := pack(ctx, path, file, keep, rate); err != nil {
			return err
		}
	}
	return prune(path, keep)
}

func pack(ctx context.Context, path string, file asideFile, keep, rate int64) error {
	source, err := os.Open(file.path)
	if err != nil {
		return err
	}
	defer source.Close()
	for from, i := int64(0), 0; from < file.bytes; i++ {
		to := file.bytes
		if from+pieceBytes < to {
			if to, err = lineStart(source, from+pieceBytes, file.bytes); err != nil {
				return err
			}
		}
		name := fmt.Sprintf("%s.%d-%05d.gz", path, file.at.UnixMilli(), i)
		if _, err := os.Lstat(name); errors.Is(err, os.ErrNotExist) {
			if err := packPiece(ctx, name, io.NewSectionReader(source, from, to-from), rate); err != nil {
				return err
			}
			if err := prune(path, keep); err != nil {
				return err
			}
		}
		from = to
	}
	source.Close()
	return os.Remove(file.path)
}

func packPiece(ctx context.Context, name string, source io.Reader, rate int64) (err error) {
	target, err := os.OpenFile(name+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			target.Close()
			os.Remove(name + ".tmp")
		}
	}()
	packer, err := gzip.NewWriterLevel(target, gzip.BestSpeed)
	if err != nil {
		return err
	}
	for {
		began := time.Now()
		n, err := io.CopyN(packer, source, readBytes)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if rate > 0 {
			wait := time.Duration(float64(n)/float64(rate)*float64(time.Second)) - time.Since(began)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(max(wait, 0)):
			}
		}
	}
	if err := errors.Join(packer.Close(), target.Sync(), target.Close()); err != nil {
		return err
	}
	if err := os.Rename(name+".tmp", name); err != nil {
		return err
	}
	return syncDir(filepath.Dir(name))
}

// prune deletes the oldest compressed parts until the rest fit.
func prune(path string, keep int64) error {
	_, packed := Files(path)
	room := keep
	for i := len(packed) - 1; i >= 0; i-- {
		info, err := os.Lstat(packed[i])
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if room -= info.Size(); room < 0 {
			if err := os.Remove(packed[i]); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
