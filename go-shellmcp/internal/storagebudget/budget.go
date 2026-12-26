package storagebudget

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const maxBudgetBytes int64 = 500 << 20

type Result struct {
	LimitBytes      int64
	RemovedFiles    int
	RemovedBytes    int64
	RemainingBytes  int64
	ProtectedBytes  int64
	OverBudgetBytes int64
	RootBytes       map[string]int64 // what remains under each outermost root
}

type fileEntry struct {
	path string
	root string
	size int64
	mod  int64
}

func LimitForCapacity(capacity int64) int64 {
	if capacity <= 0 {
		return maxBudgetBytes
	}
	fivePercent := capacity / 20
	if fivePercent < maxBudgetBytes {
		return fivePercent
	}
	return maxBudgetBytes
}

// EnforceRoots applies one filesystem-derived allowance across every supplied
// ShellMCP-owned root. The smallest underlying-filesystem allowance wins so a
// split audit/spool layout cannot consume a full allowance on each path.
func EnforceRoots(ctx context.Context, roots []string, protected map[string]bool) (Result, error) {
	normalized := normalizeRoots(roots)
	limit := maxBudgetBytes
	for _, root := range normalized {
		rootLimit, err := FilesystemLimit(root)
		if err != nil {
			return Result{}, err
		}
		if rootLimit < limit {
			limit = rootLimit
		}
	}
	return EnforceRootsLimit(ctx, normalized, limit, protected)
}

// EnforceRootsLimit is the deterministic form used by tests and callers that
// already resolved a capacity limit. Nested roots are collapsed before the
// walk so an outbox inside a spool directory is counted exactly once.
func EnforceRootsLimit(ctx context.Context, roots []string, limit int64, protected map[string]bool) (Result, error) {
	limit = max(limit, 0)
	result := Result{LimitBytes: limit, RootBytes: map[string]int64{}}
	keep := map[string]bool{}
	for path, yes := range protected {
		if abs, err := filepath.Abs(path); yes && err == nil {
			keep[abs] = true
		}
	}
	var files []fileEntry
	var dirs []string
	for _, root := range normalizeRoots(roots) {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err = errors.Join(err, ctx.Err()); err != nil {
				return err
			}
			kept := pathProtected(path, keep)
			if d.IsDir() {
				if !kept && path != root {
					dirs = append(dirs, path)
				}
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			result.RemainingBytes += info.Size()
			result.RootBytes[root] += info.Size()
			if kept {
				result.ProtectedBytes += info.Size()
			} else {
				files = append(files, fileEntry{path: path, root: root, size: info.Size(), mod: info.ModTime().UnixNano()})
			}
			return nil
		})
		if err != nil {
			return result, err
		}
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].mod == files[j].mod {
			return files[i].path < files[j].path
		}
		return files[i].mod < files[j].mod
	})
	for _, entry := range files {
		if result.RemainingBytes <= limit {
			break
		}
		if err := os.Remove(entry.path); err != nil {
			continue
		}
		result.RemovedFiles++
		result.RemovedBytes += entry.size
		result.RemainingBytes -= entry.size
		result.RootBytes[entry.root] -= entry.size
	}
	// The walk names a directory before what is in it; only empty ones go.
	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Remove(dirs[i])
	}
	result.OverBudgetBytes = max(result.RemainingBytes-limit, 0)
	return result, nil
}

func normalizeRoots(roots []string) []string {
	unique := make(map[string]bool, len(roots))
	for _, root := range roots {
		if root == "" {
			continue
		}
		abs, err := filepath.Abs(root)
		if err == nil {
			unique[filepath.Clean(abs)] = true
		}
	}
	normalized := make([]string, 0, len(unique))
	for root := range unique {
		normalized = append(normalized, root)
	}
	sort.Slice(normalized, func(i, j int) bool {
		if len(normalized[i]) == len(normalized[j]) {
			return normalized[i] < normalized[j]
		}
		return len(normalized[i]) < len(normalized[j])
	})
	outer := normalized[:0]
	for _, candidate := range normalized {
		nested := false
		for _, root := range outer {
			if candidate == root || strings.HasPrefix(candidate, root+string(os.PathSeparator)) {
				nested = true
				break
			}
		}
		if !nested {
			outer = append(outer, candidate)
		}
	}
	return outer
}

// Protection applies to entire subtrees, including files created during a sweep.
func pathProtected(path string, protected map[string]bool) bool {
	for root, yes := range protected {
		if yes && (path == root || strings.HasPrefix(path, root+string(os.PathSeparator))) {
			return true
		}
	}
	return false
}
