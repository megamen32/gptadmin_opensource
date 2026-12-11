package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/fsacl"
)

// serveTransferFile serves the authorized revision from the open descriptor.
// Its caller authenticates the capability and supplies the signed attributes.
func serveTransferFile(w http.ResponseWriter, r *http.Request, policy *fsacl.Policy, path string, size, mtime int64) error {
	root, rel, err := transferOpen(policy, path, false)
	if err != nil {
		return err
	}
	defer root.Close()
	before, err := root.Lstat(rel)
	if err != nil {
		return err
	}
	if !before.Mode().IsRegular() {
		return errors.New("source must be a regular file")
	}
	file, err := transferOpenRead(root, rel)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(before, info) || info.Size() != size || info.ModTime().UnixNano() != mtime {
		return errors.New("source changed since link creation")
	}
	w.Header().Set("ETag", fmt.Sprintf(`"%x-%x"`, size, mtime))
	http.ServeContent(w, r, filepath.Base(path), info.ModTime(), file)
	return nil
}

// FileStreamSpec is supplied by the embedded Hub after file_transfer admission.
type FileStreamSpec struct {
	ID, Path, SHA256     string
	Roots                *[]string
	Size, Mtime, MaxSize int64
	Expires              time.Time
	Upload, Overwrite    bool
	// OwnerClass marks a stream opened for a caller that may run unrestricted
	// shell on this machine: the roots are additive to the configured inspect
	// roots instead of replacing them.
	OwnerClass bool
}

func (s *Server) fileStreamPolicy(spec FileStreamSpec) *fsacl.Policy {
	roots := spec.Roots
	if spec.OwnerClass && len(s.cfg.InspectRoots) != 0 {
		combined := append([]string(nil), derefRoots(roots)...)
		for _, root := range s.cfg.InspectRoots {
			if !slices.Contains(combined, root) {
				combined = append(combined, root)
			}
		}
		roots = &combined
	}
	if roots == nil {
		roots = &s.cfg.InspectRoots
	}
	return &fsacl.Policy{ReadRoots: roots, WriteRoots: roots, RequireCanonicalRoots: true}
}

func derefRoots(roots *[]string) []string {
	if roots == nil {
		return nil
	}
	return *roots
}

// PrepareFileStream checks owner-local roots and snapshots download metadata.
func (s *Server) PrepareFileStream(spec FileStreamSpec) (int64, int64, error) {
	policy := s.fileStreamPolicy(spec)
	if spec.Upload {
		upload, err := newStreamUpload(policy, spec.Path, spec.MaxSize, spec.Overwrite)
		if err != nil {
			return 0, 0, err
		}
		upload.close()
		return 0, 0, nil
	}
	root, rel, err := transferOpen(policy, spec.Path, false)
	if err != nil {
		return 0, 0, err
	}
	defer root.Close()
	info, err := root.Lstat(rel)
	if err != nil {
		return 0, 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, 0, errors.New("source must be a regular file")
	}
	return info.Size(), info.ModTime().UnixNano(), nil
}

// FileStreamDigest hashes the same source revision that the stream will serve.
func (s *Server) FileStreamDigest(spec FileStreamSpec) (string, error) {
	root, rel, err := transferOpen(s.fileStreamPolicy(spec), spec.Path, false)
	if err != nil {
		return "", err
	}
	defer root.Close()
	file, err := transferOpenRead(root, rel)
	if err != nil {
		return "", err
	}
	defer file.Close()
	matches := func() bool {
		info, err := file.Stat()
		return err == nil && info.Mode().IsRegular() && info.Size() == spec.Size && info.ModTime().UnixNano() == spec.Mtime
	}
	if !matches() {
		return "", errors.New("source changed before hashing")
	}
	digest := sha256.New()
	if _, err := io.CopyN(digest, io.NewSectionReader(file, 0, spec.Size), spec.Size); err != nil {
		return "", err
	}
	if !matches() {
		return "", errors.New("source changed while hashing")
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func (s *Server) ServeFileStream(w http.ResponseWriter, r *http.Request, spec FileStreamSpec) {
	if !spec.Upload {
		w.Header().Set("Content-Type", "application/octet-stream")
		if err := serveTransferFile(w, r, s.fileStreamPolicy(spec), spec.Path, spec.Size, spec.Mtime); err != nil {
			http.Error(w, "source is no longer available", http.StatusGone)
		}
		return
	}
	upload, err := s.getFileStreamUpload(spec)
	if err != nil {
		http.Error(w, "cannot stage upload", http.StatusConflict)
		return
	}
	if r.Method == http.MethodHead {
		upload.mu.Lock()
		w.Header().Set("Upload-Offset", strconv.FormatInt(upload.offset, 10))
		upload.mu.Unlock()
		return
	}
	length := r.ContentLength
	offset, total := int64(0), length
	if value := r.Header.Get("Content-Range"); value != "" {
		var end int64
		if n, _ := fmt.Sscanf(value, "bytes %d-%d/%d", &offset, &end, &total); n != 3 ||
			offset < 0 || end < offset || end >= total || length != end-offset+1 {
			http.Error(w, "invalid upload Content-Range", http.StatusBadRequest)
			return
		}
	}
	if length < 0 {
		http.Error(w, "Content-Length required", http.StatusLengthRequired)
		return
	}
	digest, err := upload.receive(r.Context(), offset, length, total, r.Body)
	if err != nil {
		http.Error(w, "upload failed; query offset with HEAD", http.StatusConflict)
		return
	}
	if digest == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"size": total, "sha256": digest})
}

func (s *Server) getFileStreamUpload(spec FileStreamSpec) (*streamUpload, error) {
	s.streamUploadsMu.Lock()
	defer s.streamUploadsMu.Unlock()
	if !time.Now().Before(spec.Expires) {
		return nil, errors.New("upload expired")
	}
	if upload := s.streamUploads[spec.ID]; upload != nil {
		return upload, nil
	}
	upload, err := newStreamUpload(s.fileStreamPolicy(spec), spec.Path, spec.MaxSize, spec.Overwrite)
	if err != nil {
		return nil, err
	}
	if s.streamUploads == nil {
		s.streamUploads = make(map[string]*streamUpload)
	}
	upload.expected = spec.SHA256
	s.streamUploads[spec.ID] = upload
	time.AfterFunc(time.Until(spec.Expires), func() { s.CloseFileStream(spec.ID) })
	return upload, nil
}

func (s *Server) CloseFileStream(id string) {
	s.streamUploadsMu.Lock()
	upload := s.streamUploads[id]
	delete(s.streamUploads, id)
	s.streamUploadsMu.Unlock()
	if upload != nil {
		upload.close()
	}
}

// PullFileStream runs the read from the destination executor. The callback
// opens exactly the requested source range on an authorized stream.
func (s *Server) PullFileStream(ctx context.Context, spec FileStreamSpec, open func(context.Context, int64, int64) (io.ReadCloser, error)) (int64, string, error) {
	upload, err := s.getFileStreamUpload(spec)
	if err != nil {
		return 0, "", err
	}
	upload.mu.Lock()
	offset, digest := upload.offset, upload.digest
	upload.mu.Unlock()
	if digest != "" {
		return offset, digest, nil
	}
	length := spec.Size - offset
	body := io.NopCloser(strings.NewReader(""))
	if length > 0 {
		body, err = open(ctx, offset, length)
		if err != nil {
			return offset, "", err
		}
	}
	defer body.Close()
	digest, err = upload.receive(ctx, offset, length, spec.Size, body)
	upload.mu.Lock()
	offset = upload.offset
	upload.mu.Unlock()
	return offset, digest, err
}
