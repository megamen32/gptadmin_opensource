// Package inspect provides bounded, read-only host inspection without
// exposing an arbitrary command interpreter.
package inspect

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/fsacl"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/redact"
)

const (
	defaultMaxBytes = 64 * 1024
	maximumMaxBytes = 64 * 1024 * 1024
	maximumEntries  = 500
)

// Request describes one typed read-only inspection operation.
type Request struct {
	Action        string        `json:"action"`
	Path          string        `json:"path,omitempty"`
	MaxBytes      int64         `json:"max_bytes,omitempty"`
	Offset        int64         `json:"offset,omitempty"`
	AllowedRoots  []string      `json:"-"`
	FilesystemACL *fsacl.Policy `json:"-"`
}

// Entry is bounded file metadata returned by list_directory.
type Entry struct {
	Name    string    `json:"name"`
	Type    string    `json:"type"`
	Size    int64     `json:"size"`
	Mode    string    `json:"mode"`
	ModTime time.Time `json:"modified_at"`
}

// Result contains only typed inspection data and redacted text.
type Result struct {
	Action     string  `json:"action"`
	Path       string  `json:"path"`
	Content    string  `json:"content,omitempty"`
	Entries    []Entry `json:"entries,omitempty"`
	Truncated  bool    `json:"truncated,omitempty"`
	Offset     int64   `json:"offset,omitempty"`
	BytesRead  int64   `json:"bytes_read,omitempty"`
	Size       int64   `json:"size,omitempty"`
	NextAction string  `json:"next_action,omitempty"`
}

// Run executes a supported inspection operation. Unsupported operations fail
// closed instead of falling back to a shell.
func Run(req Request) (Result, error) {
	switch req.Action {
	case "read_file":
		return readFile(req)
	case "list_directory":
		return listDirectory(req)
	default:
		return Result{}, fmt.Errorf("unsupported read-only inspection action %q", req.Action)
	}
}

func readFile(req Request) (Result, error) {
	if req.Path == "" {
		return Result{}, errors.New("read_file requires path")
	}
	limit := req.MaxBytes
	if limit <= 0 {
		limit = defaultMaxBytes
	}
	if limit > maximumMaxBytes {
		limit = maximumMaxBytes
	}
	if req.Offset < 0 {
		return Result{}, errors.New("read_file offset must be >= 0")
	}
	root, relative, err := openReadPath(req)
	if err != nil {
		return Result{}, err
	}
	defer root.Close()
	if err := fsacl.RejectSymlinkComponents(root, relative); err != nil {
		return Result{}, err
	}
	f, err := root.Open(relative)
	if err != nil {
		return Result{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Result{}, err
	}
	if !info.Mode().IsRegular() {
		return Result{}, fmt.Errorf("read_file requires a regular file, got %s", info.Mode().Type())
	}
	if req.Offset > 0 {
		if _, err := f.Seek(req.Offset, io.SeekStart); err != nil {
			return Result{}, err
		}
	}
	content, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return Result{}, err
	}
	truncated := int64(len(content)) > limit
	if truncated {
		content = content[:limit]
	}
	result := Result{Action: req.Action, Path: redact.Secrets(filepath.Clean(req.Path)), Content: redact.Secrets(string(content)), Truncated: truncated, Offset: req.Offset, BytesRead: int64(len(content)), Size: info.Size()}
	if truncated {
		result.NextAction = "Increase max_bytes up to 67108864 or use the file download link for the complete file."
	}
	return result, nil
}

func listDirectory(req Request) (Result, error) {
	if req.Path == "" {
		return Result{}, errors.New("list_directory requires path")
	}
	root, relative, err := openReadPath(req)
	if err != nil {
		return Result{}, err
	}
	defer root.Close()
	if err := fsacl.RejectSymlinkComponents(root, relative); err != nil {
		return Result{}, err
	}
	directory, err := root.Open(relative)
	if err != nil {
		return Result{}, err
	}
	defer directory.Close()
	items, err := directory.ReadDir(-1)
	if err != nil {
		return Result{}, err
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name() < items[j].Name() })
	truncated := len(items) > maximumEntries
	if truncated {
		items = items[:maximumEntries]
	}
	entries := make([]Entry, 0, len(items))
	for _, item := range items {
		info, infoErr := root.Lstat(filepath.Join(relative, item.Name()))
		if infoErr != nil {
			return Result{}, infoErr
		}
		kind := "file"
		if item.IsDir() {
			kind = "directory"
		} else if item.Type()&os.ModeSymlink != 0 {
			kind = "symlink"
		}
		entries = append(entries, Entry{Name: redact.Secrets(item.Name()), Type: kind, Size: info.Size(), Mode: info.Mode().String(), ModTime: info.ModTime()})
	}
	result := Result{Action: req.Action, Path: redact.Secrets(filepath.Clean(req.Path)), Entries: entries, Truncated: truncated}
	if truncated {
		result.NextAction = "Use a narrower directory path or the file download link for a specific file."
	}
	return result, nil
}

func openReadPath(req Request) (*os.Root, string, error) {
	var root *os.Root
	var relative string
	var err error
	if req.FilesystemACL != nil && req.FilesystemACL.Active() {
		root, relative, err = req.FilesystemACL.Open(req.Path, false)
	} else {
		roots := append([]string(nil), req.AllowedRoots...)
		root, relative, err = (fsacl.Policy{ReadRoots: &roots}).Open(req.Path, false)
	}
	if err != nil {
		return nil, "", err
	}
	for _, part := range strings.FieldsFunc(strings.ToLower(filepath.Clean(req.Path)), func(r rune) bool { return r == '/' || r == '\\' }) {
		if deniedCredentialDirectories[part] {
			_ = root.Close()
			return nil, "", fmt.Errorf("read-only inspection denies credential directory %q", part)
		}
	}
	return root, relative, nil
}

var deniedCredentialDirectories = map[string]bool{
	".aws": true, ".azure": true, ".docker": true, ".gnupg": true, ".kube": true,
	".password-store": true, ".ssh": true, "credentials": true,
}

func resolveAllowedPath(path string, roots []string) (string, error) {
	if len(roots) == 0 {
		return "", errors.New("read-only inspection has no allowed roots configured")
	}
	absoluteInput, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return "", err
	}
	for _, part := range strings.FieldsFunc(strings.ToLower(filepath.Clean(resolved)), func(r rune) bool { return r == '/' || r == '\\' }) {
		if deniedCredentialDirectories[part] {
			return "", fmt.Errorf("read-only inspection denies credential directory %q", part)
		}
	}
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		absoluteRoot, rootErr := filepath.Abs(root)
		if rootErr != nil {
			continue
		}
		if err := rejectSymlinksBelowRoot(absoluteRoot, absoluteInput); err != nil {
			return "", err
		}
		resolvedRoot, rootErr := filepath.EvalSymlinks(root)
		if rootErr != nil {
			continue
		}
		resolvedRoot, rootErr = filepath.Abs(resolvedRoot)
		if rootErr != nil {
			continue
		}
		rel, relErr := filepath.Rel(resolvedRoot, resolved)
		if relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel) {
			return resolved, nil
		}
	}
	return "", fmt.Errorf("path %q is outside configured read-only inspection roots", path)
}

// rejectSymlinksBelowRoot rejects symlinks supplied below a configured root
// while allowing a platform-owned symlink prefix used by the root itself.
func rejectSymlinksBelowRoot(root, path string) error {
	relative, err := filepath.Rel(root, path)
	if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) || filepath.IsAbs(relative) {
		return nil
	}
	current := root
	for _, part := range strings.Split(relative, string(os.PathSeparator)) {
		if part == "" || part == "." {
			continue
		}
		current = filepath.Join(current, part)
		info, infoErr := os.Lstat(current)
		if infoErr != nil {
			return infoErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("read-only inspection rejects symbolic links: %q", path)
		}
	}
	return nil
}
