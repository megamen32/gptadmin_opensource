package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/fsacl"
)

// streamUpload keeps the parent directory and staging file open across requests.
// The owner closes the staging area when the capability expires or is revoked.
type streamUpload struct {
	mu                     sync.Mutex
	parent                 *os.Root
	file                   *os.File
	temp, name, expected   string
	overwrite              bool
	maxSize, total, offset int64
	published              bool
	digest                 string
}

func newStreamUpload(policy *fsacl.Policy, path string, maxSize int64, overwrite bool) (*streamUpload, error) {
	root, rel, err := transferOpen(policy, path, true)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	existing, err := root.Lstat(rel)
	if err == nil && (!overwrite || !existing.Mode().IsRegular()) {
		return nil, errors.New("destination already exists or is not a regular file")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	parent, err := root.OpenRoot(filepath.Dir(rel))
	if err != nil {
		return nil, err
	}
	temp := ".gptadmin-upload-" + rand.Text()
	file, err := parent.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		parent.Close()
		return nil, err
	}
	return &streamUpload{parent: parent, file: file, temp: temp, name: filepath.Base(rel), overwrite: overwrite, maxSize: maxSize, total: -1}, nil
}

func (u *streamUpload) close() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.parent == nil {
		return
	}
	u.file.Close()
	u.parent.Remove(u.temp)
	u.parent.Close()
	u.parent = nil
}

// receive accepts a validated contiguous range. A short HTTP body advances
// the offset only by bytes actually written, so the client can resume.
func (u *streamUpload) receive(ctx context.Context, offset, length, total int64, body io.Reader) (string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.parent == nil || u.published {
		return "", errors.New("upload is closed")
	}
	if offset != u.offset || total < offset || length < 0 || length > total-offset || (u.maxSize >= 0 && total > u.maxSize) || (u.total >= 0 && total != u.total) {
		return "", errors.New("invalid upload offset, length or total")
	}
	u.total = total
	n, err := io.CopyN(u.file, body, length)
	u.offset += n
	if err == io.EOF {
		return "", io.ErrUnexpectedEOF
	}
	if err != nil {
		return "", err
	}
	if u.offset != total {
		return "", nil
	}
	parentInfo, err := u.parent.Stat(".")
	if err != nil {
		return "", err
	}
	if err = applyOpenFileOwnership(u.file, ownershipFromInfo(parentInfo)); err != nil {
		return "", err
	}
	if err = u.file.Sync(); err != nil {
		return "", err
	}
	current, err := u.parent.Lstat(u.temp)
	if err != nil {
		return "", err
	}
	info, err := u.file.Stat()
	if err != nil {
		return "", err
	}
	if !os.SameFile(current, info) || info.Size() != total {
		return "", errors.New("temporary upload file changed")
	}
	digest := sha256.New()
	if _, err = io.CopyN(digest, io.NewSectionReader(u.file, 0, total), total); err != nil {
		return "", err
	}
	sum := hex.EncodeToString(digest.Sum(nil))
	if u.expected != "" && sum != u.expected {
		return "", errors.New("source SHA-256 mismatch")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if u.overwrite {
		err = u.parent.Rename(u.temp, u.name)
	} else {
		err = u.parent.Link(u.temp, u.name)
	}
	if err != nil {
		return "", err
	}
	u.published = true
	u.digest = sum
	return sum, nil
}
