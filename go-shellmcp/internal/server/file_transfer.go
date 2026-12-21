package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/megamen32/gptadmin/go-shellmcp/effectschema"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/fsacl"
	"github.com/megamen32/gptadmin/go-shellmcp/transferlimits"
)

const transferChunkLimit = transferlimits.DefaultChunkBytes
const transferSlots = transferlimits.DefaultConcurrency
const transferListLimit = 1000

type binaryTransfer struct {
	path, owner, direction, digest string
	expected                       string
	replace                        bool
	size, received                 int64
	dataFile                       *os.File
	dataPath                       string
	parent                         *os.Root
	parentInfo                     os.FileInfo
	name                           string
	completed                      bool
	timer                          *time.Timer
	expires                        time.Time
	chunkBytes                     int
}
type binaryTransfers struct {
	sync.Mutex
	items                                  map[string]*binaryTransfer
	closed                                 bool
	chunkBytes, concurrency, expirySeconds int
}
type transferArgs struct {
	Action              string `json:"action"`
	Path                string `json:"path"`
	ID                  string `json:"transfer_id"`
	Size                int64  `json:"size"`
	SHA256              string `json:"sha256"`
	Offset              int64  `json:"offset"`
	Data                string `json:"data_base64"`
	MaxBytes            int    `json:"max_bytes"`
	Pattern             string `json:"pattern"`
	Expected            string `json:"expected_sha256"`
	Hash                bool   `json:"hash"`
	RecordEffectReceipt bool   `json:"record_effect_receipt"`
}

// A transfer handle is not an authorization grant. Every operation rechecks
// current roots, profile identity/version, direction and exact caller path.
func (s *Server) transferScope(ctx context.Context) (*fsacl.Policy, string) {
	if p, ok := filesystemACLFromContext(ctx); ok {
		return &fsacl.Policy{ReadRoots: p.ReadRoots, WriteRoots: p.WriteRoots, RequireCanonicalRoots: true},
			fmt.Sprintf("%s:%d:%s", p.ProfileID, p.ProfileVersion, p.RootsDigest)
	}
	// A job without a filesystem policy keeps the executor's configured roots:
	// fine-grained transfers stay contained, while owner-class file_share and
	// fleet_transfer streams run unrestricted (see fileStreamPolicy).
	roots := append([]string(nil), s.cfg.InspectRoots...)
	return &fsacl.Policy{ReadRoots: &roots, WriteRoots: &roots, RequireCanonicalRoots: true}, "authenticated-node-owner"
}

func transferOpen(policy *fsacl.Policy, path string, write bool) (*os.Root, string, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, "", errors.New("file_transfer requires a clean absolute path without traversal")
	}
	if policy == nil {
		root, rel, err := transferReadOpen(path)
		if err != nil {
			return nil, "", err
		}
		if rel == "." {
			root.Close()
			return nil, "", errors.New("file_transfer requires a file")
		}
		return root, rel, nil
	}
	root, rel, err := policy.Open(path, write)
	if err != nil {
		return nil, "", err
	}
	if rel == "." {
		root.Close()
		return nil, "", errors.New("file_transfer requires a file")
	}
	if err = fsacl.RejectSymlinkComponents(root, rel); err != nil {
		root.Close()
		return nil, "", err
	}
	return root, rel, nil
}
func transferDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// transferReadOpen resolves one path for a read-only metadata or listing
// operation. A nil policy runs unrestricted under the OS permissions, the
// same class shell_exec has always had.
func transferReadOpen(path string) (*os.Root, string, error) {
	clean := filepath.Clean(path)
	root, err := os.OpenRoot(filepath.Dir(clean))
	if err != nil {
		return nil, "", err
	}
	return root, filepath.Base(clean), nil
}

func transferReadAction(action string) bool { return strings.HasPrefix(action, "download_") }
func (t *binaryTransfer) close() {
	if t.timer != nil {
		t.timer.Stop()
	}
	if t.parent != nil {
		t.parent.Close()
		t.parent = nil
	}
	t.closeData()
}

func (t *binaryTransfer) closeData() {
	if t.dataFile != nil {
		_ = t.dataFile.Close()
		t.dataFile = nil
	}
	if t.dataPath != "" {
		_ = os.Remove(t.dataPath)
		t.dataPath = ""
	}
}
func (s *Server) closeBinaryTransfers() {
	s.transfers.Lock()
	defer s.transfers.Unlock()
	s.transfers.closed = true
	for id, t := range s.transfers.items {
		t.close()
		delete(s.transfers.items, id)
	}
}
func (s *Server) transferReceipt(id string, t *binaryTransfer) map[string]any {
	receipt := map[string]any{"transfer_id": id, "path": t.path, "direction": t.direction,
		"size": t.size, "sha256": t.digest, "received": t.received, "completed": t.completed,
		"chunk_bytes": t.chunkBytes, "expires_at": t.expires.UTC().Format(time.RFC3339),
		"resume": "transport reconnect only; node restart requires a new transfer"}
	if t.replace {
		receipt["replace"] = true
		receipt["expected_sha256"] = t.expected
	}
	return receipt
}
func (s *Server) mcpFileTransfer(ctx context.Context, args map[string]any) (map[string]any, error) {
	var req transferArgs
	b, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(b, &req); err != nil {
		return nil, err
	}
	switch req.Action {
	case "upload_begin", "upload_replace", "upload_chunk", "upload_status", "upload_commit", "upload_abort",
		"download_begin", "download_chunk", "download_abort", "stat", "list":
	default:
		return nil, errors.New("unknown file_transfer action")
	}
	read := transferReadAction(req.Action)
	policy, owner := s.transferScope(ctx)
	switch req.Action {
	case "stat":
		return s.transferStat(policy, req)
	case "list":
		return s.transferList(policy, req)
	}
	root, rel, err := transferOpen(policy, req.Path, !read)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if req.Offset < 0 {
		return nil, errors.New("offset must not be negative")
	}
	s.transfers.Lock()
	defer s.transfers.Unlock()
	if s.transfers.closed {
		return nil, errors.New("file transfer service is closed")
	}
	if s.transfers.items == nil {
		s.transfers.items = make(map[string]*binaryTransfer)
	}
	limits := transferlimits.Resolve(transferlimits.Settings{ChunkBytes: s.transfers.chunkBytes, Concurrency: s.transfers.concurrency, ExpirySeconds: s.transfers.expirySeconds}, nil)
	if req.Action == "upload_begin" || req.Action == "upload_replace" || req.Action == "download_begin" {
		if len(s.transfers.items) >= limits.Concurrency {
			return nil, errors.New("file transfer capacity reached; abort unused transfers or wait for expiry")
		}
		if req.Size < 0 {
			return nil, errors.New("file size must not be negative")
		}
		t := &binaryTransfer{path: req.Path, owner: owner, direction: "upload", size: req.Size, digest: req.SHA256, chunkBytes: limits.ChunkBytes}
		if read {
			t.direction = "download"
			before, e := root.Lstat(rel)
			if e != nil {
				return nil, e
			}
			if !before.Mode().IsRegular() {
				return nil, errors.New("download requires a regular file")
			}
			f, e := transferOpenRead(root, rel)
			if e != nil {
				return nil, e
			}
			info, e := f.Stat()
			if e != nil || !info.Mode().IsRegular() || !os.SameFile(before, info) {
				f.Close()
				return nil, errors.New("source changed while opening")
			}
			snapshot, e := os.CreateTemp("", ".gptadmin-transfer-")
			snapshotPath := ""
			if snapshot != nil {
				snapshotPath = snapshot.Name()
			}
			if e == nil {
				_, e = io.Copy(snapshot, f)
			}
			after, se := f.Stat()
			f.Close()
			if e != nil {
				if snapshot != nil {
					_ = snapshot.Close()
					_ = os.Remove(snapshotPath)
				}
				return nil, e
			}
			if se != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
				_ = snapshot.Close()
				_ = os.Remove(snapshotPath)
				return nil, errors.New("source changed during snapshot")
			}
			if e = snapshot.Sync(); e != nil {
				_ = snapshot.Close()
				_ = os.Remove(snapshotPath)
				return nil, e
			}
			if _, e = snapshot.Seek(0, io.SeekStart); e != nil {
				_ = snapshot.Close()
				_ = os.Remove(snapshotPath)
				return nil, e
			}
			t.dataFile, t.dataPath = snapshot, snapshotPath
			t.size = info.Size()
			t.received = t.size
			t.digest, e = hashTransferFile(snapshot, t.size)
			if e != nil {
				t.closeData()
				return nil, e
			}
			_, _ = snapshot.Seek(0, io.SeekStart)
		} else {
			digest, e := hex.DecodeString(req.SHA256)
			if e != nil || len(digest) != sha256.Size || req.SHA256 != strings.ToLower(req.SHA256) {
				return nil, errors.New("upload requires lowercase SHA-256")
			}
			if req.Action == "upload_replace" {
				// Replace mode: the destination must exist now and match the
				// caller's expected_sha256 digest; commit re-verifies it.
				if ed, ee := hex.DecodeString(req.Expected); ee != nil || len(ed) != sha256.Size || req.Expected != strings.ToLower(req.Expected) {
					return nil, errors.New("upload_replace requires lowercase expected_sha256")
				}
				current, ee := transferDestinationDigest(root, rel)
				if ee != nil {
					return nil, ee
				}
				if current != req.Expected {
					return nil, errors.New("expected_sha256 does not match the current destination")
				}
				t.replace = true
				t.expected = req.Expected
			} else if _, e := root.Lstat(rel); !errors.Is(e, os.ErrNotExist) {
				return nil, errors.New("destination already exists or cannot be checked")
			}
			parent, e := root.OpenRoot(filepath.Dir(rel))
			if e != nil {
				return nil, e
			}
			pi, e := parent.Stat(".")
			if e != nil {
				parent.Close()
				return nil, e
			}
			t.parent = parent
			t.parentInfo = pi
			t.name = filepath.Base(rel)
			t.dataFile, e = os.CreateTemp("", ".gptadmin-transfer-")
			if e != nil {
				_ = t.parent.Close()
				t.parent = nil
				return nil, e
			}
			t.dataPath = t.dataFile.Name()
		}
		var random [24]byte
		if _, e := rand.Read(random[:]); e != nil {
			t.close()
			return nil, e
		}
		id := hex.EncodeToString(random[:])
		ttl := time.Duration(limits.ExpirySeconds) * time.Second
		t.expires = time.Now().Add(ttl)
		s.transfers.items[id] = t
		t.timer = time.AfterFunc(ttl, func() {
			s.transfers.Lock()
			defer s.transfers.Unlock()
			if current := s.transfers.items[id]; current == t {
				t.close()
				delete(s.transfers.items, id)
			}
		})
		return mcpText("Private file transfer opened.", map[string]any{"transfer": s.transferReceipt(id, t)}), nil
	}
	t := s.transfers.items[req.ID]
	direction := "upload"
	if read {
		direction = "download"
	}
	if t == nil || t.path != req.Path || t.owner != owner || t.direction != direction {
		return nil, errors.New("unknown, expired or unauthorized transfer")
	}
	receipt := s.transferReceipt(req.ID, t)
	committed := false
	switch req.Action {
	case "upload_status":
	case "upload_abort", "download_abort":
		t.close()
		delete(s.transfers.items, req.ID)
		receipt["aborted"] = true
	case "upload_chunk":
		if t.completed {
			return nil, errors.New("upload is already committed")
		}
		if len(req.Data) > base64.StdEncoding.EncodedLen(t.chunkBytes) {
			return nil, fmt.Errorf("chunk exceeds %d bytes", t.chunkBytes)
		}
		data, e := base64.StdEncoding.Strict().DecodeString(req.Data)
		if e != nil || len(data) == 0 || len(data) > t.chunkBytes || base64.StdEncoding.EncodeToString(data) != req.Data {
			return nil, errors.New("chunk requires canonical nonempty base64")
		}
		if req.SHA256 != "" && transferDigest(data) != req.SHA256 {
			return nil, errors.New("chunk SHA-256 mismatch")
		}
		end := req.Offset + int64(len(data))
		if end > t.size {
			return nil, errors.New("chunk exceeds declared file size")
		}
		if req.Offset < t.received {
			if end > t.received {
				return nil, errors.New("retry does not match accepted bytes")
			}
			previous := make([]byte, len(data))
			n, readErr := t.dataFile.ReadAt(previous, req.Offset)
			if (readErr != nil && readErr != io.EOF) || n != len(data) || !bytes.Equal(previous, data) {
				return nil, errors.New("retry does not match accepted bytes")
			}
		} else if req.Offset == t.received {
			n, writeErr := t.dataFile.WriteAt(data, req.Offset)
			if writeErr != nil || n != len(data) {
				return nil, errors.New("could not stage upload chunk")
			}
			t.received = end
		} else {
			return nil, errors.New("out-of-order chunk; resume from received offset")
		}
		receipt = s.transferReceipt(req.ID, t)
	case "upload_commit":
		if t.completed {
			break
		}
		if t.received != t.size {
			return nil, errors.New("upload size or SHA-256 mismatch")
		}
		digest, e := hashTransferFile(t.dataFile, t.size)
		if e != nil || digest != t.digest {
			return nil, errors.New("upload size or SHA-256 mismatch")
		}
		if req.RecordEffectReceipt && t.replace {
			e = s.commitRecordedReplacement(ctx, args, req.ID, t, root, rel)
		} else {
			e = transferCommit(t, root, rel)
		}
		if e != nil {
			return nil, e
		}
		committed = true
		t.completed = true
		t.closeData()
		t.parent.Close()
		t.parent = nil
		receipt = s.transferReceipt(req.ID, t)
	case "download_chunk":
		if req.Offset > t.size {
			return nil, errors.New("offset exceeds snapshot size")
		}
		count := req.MaxBytes
		if count == 0 {
			count = t.chunkBytes
		}
		if count < 1 || count > t.chunkBytes {
			return nil, fmt.Errorf("max_bytes must be 1..%d", t.chunkBytes)
		}
		end := req.Offset + int64(count)
		if end > t.size {
			end = t.size
		}
		data := make([]byte, int(end-req.Offset))
		n, readErr := t.dataFile.ReadAt(data, req.Offset)
		if (readErr != nil && readErr != io.EOF) || int64(n) != end-req.Offset {
			return nil, errors.New("snapshot read failed")
		}
		data = data[:n]
		receipt["offset"] = req.Offset
		receipt["next_offset"] = end
		receipt["eof"] = end == t.size
		receipt["data_base64"] = base64.StdEncoding.EncodeToString(data)
		receipt["chunk_sha256"] = transferDigest(data)
	}
	return transferResult(receipt, committed && req.RecordEffectReceipt), nil
}

func transferResult(receipt map[string]any, recorded bool) map[string]any {
	structured := map[string]any{"transfer": receipt}
	if recorded {
		structured["effect_receipt"] = "native_file_commit/v1"
	}
	return mcpText("Private file transfer operation completed.", structured)
}

// Publish with an atomic no-replace hard link. A destination is never
// overwritten, including when it appears concurrently with the final commit.
func transferCommit(t *binaryTransfer, root *os.Root, rel string) error {
	if _, err := t.dataFile.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return publishTransfer(t, root, rel, t.dataFile, nil)
}

func publishTransfer(t *binaryTransfer, root *os.Root, rel string, data io.Reader, fence func(func() error) error) error {
	var nonce [24]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	temp := ".gptadmin-transfer-" + hex.EncodeToString(nonce[:]) + ".tmp"
	f, err := t.parent.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer t.parent.Remove(temp)
	before, err := f.Stat()
	if err == nil {
		_, err = io.Copy(f, data)
	}
	if err == nil {
		// Match file_editor: a privileged Node must leave the new private file
		// readable by the destination directory's ordinary OS owner.
		err = applyOpenFileOwnership(f, ownershipFromInfo(t.parentInfo))
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	current, err := t.parent.Lstat(temp)
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(before, current) {
		return errors.New("temporary upload file changed")
	}
	if t.replace {
		guard, err := lockTransferParent(t.parent)
		if err != nil {
			return err
		}
		defer guard.Close()
		now, err := transferDestinationDigest(t.parent, t.name)
		if err != nil {
			return err
		}
		if now != t.expected {
			return errTransferChanged
		}
	}
	parent, err := root.Stat(filepath.Dir(rel))
	if err != nil || !os.SameFile(t.parentInfo, parent) {
		return errors.New("destination parent changed")
	}
	if t.replace {
		replace := func() error { return t.parent.Rename(temp, t.name) }
		if fence != nil {
			err = fence(replace)
		} else {
			err = replace()
		}
		if err != nil {
			return fmt.Errorf("atomic replace failed: %w", err)
		}
	} else if err = t.parent.Link(temp, t.name); err != nil {
		return fmt.Errorf("atomic create failed (destination must not exist): %w", err)
	}
	// Linking publishes already-fsynced contents. Directory sync support differs
	// across platforms; do not turn an already-published result into a retry.
	if dir, e := t.parent.Open("."); e == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

var errTransferChanged = errors.New("destination changed since upload_replace began")

// transferDestinationDigest reads a regular file through the open root and
// returns its SHA-256, refusing destinations that change while being read.
func transferDestinationDigest(root *os.Root, rel string) (string, error) {
	before, e := root.Lstat(rel)
	if e != nil {
		return "", e
	}
	if !before.Mode().IsRegular() {
		return "", errors.New("upload_replace requires a regular destination")
	}
	f, e := transferOpenRead(root, rel)
	if e != nil {
		return "", e
	}
	info, e := f.Stat()
	if e != nil || !info.Mode().IsRegular() || !os.SameFile(before, info) {
		f.Close()
		return "", errors.New("destination changed while opening")
	}
	digest := sha256.New()
	_, e = io.Copy(digest, f)
	after, se := f.Stat()
	f.Close()
	if e != nil {
		return "", e
	}
	if se != nil || after.Size() != info.Size() || !after.ModTime().Equal(info.ModTime()) {
		return "", errors.New("destination changed while reading")
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func hashTransferFile(file *os.File, size int64) (string, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	digest := sha256.New()
	read, err := io.CopyN(digest, file, size)
	if err != nil || read != size {
		return "", errors.New("transfer snapshot size mismatch")
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// Stateless metadata reads share the transfer policy without consuming a
// transfer slot: stat describes one path, list enumerates one directory.
func (s *Server) transferStat(policy *fsacl.Policy, req transferArgs) (map[string]any, error) {
	if !filepath.IsAbs(req.Path) || filepath.Clean(req.Path) != req.Path {
		return nil, errors.New("file_transfer requires a clean absolute path without traversal")
	}
	var root *os.Root
	var rel string
	if policy == nil {
		var err error
		root, rel, err = transferReadOpen(req.Path)
		if err != nil {
			return nil, err
		}
		defer root.Close()
	} else {
		var err error
		root, rel, err = policy.Open(req.Path, false)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		if err = fsacl.RejectSymlinkComponents(root, rel); err != nil {
			return nil, err
		}
	}
	info, err := root.Lstat(rel)
	if err != nil {
		return nil, err
	}
	entry := map[string]any{"path": req.Path, "name": filepath.Base(rel), "is_dir": info.IsDir(),
		"is_regular": info.Mode().IsRegular(), "mode": info.Mode().String(),
		"size": info.Size(), "mtime": info.ModTime().UTC().Format(time.RFC3339Nano)}
	if req.Hash && info.Mode().IsRegular() {
		digest, err := transferDestinationDigest(root, rel)
		if err != nil {
			return nil, err
		}
		entry["sha256"] = digest
	}
	return mcpText("Private file transfer operation completed.", map[string]any{"transfer": entry}), nil
}

func (s *Server) transferList(policy *fsacl.Policy, req transferArgs) (map[string]any, error) {
	if req.Pattern != "" {
		if len(req.Pattern) > 256 {
			return nil, errors.New("pattern must be at most 256 bytes")
		}
		if _, err := filepath.Match(req.Pattern, "probe"); err != nil {
			return nil, errors.New("pattern is not a valid glob")
		}
	}
	if !filepath.IsAbs(req.Path) || filepath.Clean(req.Path) != req.Path {
		return nil, errors.New("file_transfer requires a clean absolute path without traversal")
	}
	var root *os.Root
	var rel string
	if policy == nil {
		var err error
		root, rel, err = transferReadOpen(req.Path)
		if err != nil {
			return nil, err
		}
		defer root.Close()
	} else {
		var err error
		root, rel, err = policy.Open(req.Path, false)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		if err = fsacl.RejectSymlinkComponents(root, rel); err != nil {
			return nil, err
		}
	}
	info, err := root.Lstat(rel)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("list requires a directory")
	}
	dir, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries := []map[string]any{}
	truncated := false
	entryName := func(m map[string]any) string {
		n, _ := m["name"].(string)
		return n
	}
	for {
		batch, err := dir.ReadDir(64)
		for _, e := range batch {
			if req.Pattern != "" {
				matched, me := filepath.Match(req.Pattern, e.Name())
				if me != nil || !matched {
					continue
				}
			}
			if len(entries) >= transferListLimit {
				truncated = true
				break
			}
			entry := map[string]any{"name": e.Name(), "is_dir": e.IsDir()}
			if fi, ie := e.Info(); ie == nil && fi.Mode().IsRegular() {
				entry["size"] = fi.Size()
			}
			entries = append(entries, entry)
		}
		if truncated || err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entryName(entries[i]) < entryName(entries[j]) })
	transfer := map[string]any{"path": req.Path, "entries": entries, "count": len(entries)}
	if truncated {
		transfer["truncated"] = true
	}
	if req.Pattern != "" {
		transfer["pattern"] = req.Pattern
	}
	return mcpText("Private file transfer operation completed.", map[string]any{"transfer": transfer}), nil
}

func fileTransferToolDefinition() map[string]any {
	return map[string]any{"name": "file_transfer", "_meta": effectschema.NativeFileTransfer(), "description": "Private binary file exchange through existing authenticated MCP, without public URLs. Paths must stay in configured roots. File size is bounded by available disk space; concurrency and expiry are configurable, and the begin receipt gives the effective chunk size. Upload begin declares size and SHA256; chunk retries are idempotent; commit atomically creates a NEW file (never overwrites). upload_replace instead atomically replaces an existing file at commit, and only while its digest still equals expected_sha256. Download begin snapshots and hashes the file. stat and list are stateless metadata reads within the same roots; stat can hash with hash=true. Resume after transport loss using transfer_id and offsets, not after node restart. Abort to release disk space. Binary data is base64; do not print it into chat.",
		"inputSchema": map[string]any{"type": "object", "properties": map[string]any{
			"action":                map[string]any{"type": "string", "enum": []string{"upload_begin", "upload_replace", "upload_chunk", "upload_status", "upload_commit", "upload_abort", "download_begin", "download_chunk", "download_abort", "stat", "list"}},
			"path":                  map[string]any{"type": "string"},
			"transfer_id":           map[string]any{"type": "string"},
			"record_effect_receipt": map[string]any{"type": "boolean", "description": "Opt in to a checkable operation receipt for upload_commit."},
			"size":                  map[string]any{"type": "integer", "minimum": 0},
			"sha256":                map[string]any{"type": "string", "pattern": "^[0-9a-f]{64}$"},
			"expected_sha256":       map[string]any{"type": "string", "pattern": "^[0-9a-f]{64}$", "description": "upload_replace: current destination digest; commit aborts when it no longer matches"},
			"pattern":               map[string]any{"type": "string", "maxLength": 256, "description": "list: glob matched against entry names"},
			"hash":                  map[string]any{"type": "boolean", "description": "stat: include sha256 of a regular file"},
			"offset":                map[string]any{"type": "integer", "minimum": 0},
			"data_base64":           map[string]any{"type": "string", "maxLength": base64.StdEncoding.EncodedLen(transferChunkLimit)},
			"max_bytes":             map[string]any{"type": "integer", "minimum": 1, "maximum": transferChunkLimit},
		}, "required": []string{"action", "path"}, "additionalProperties": false}}
}
