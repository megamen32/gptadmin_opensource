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

// RootsLimit is one filesystem-derived allowance for every supplied
// ShellMCP-owned root. The smallest underlying-filesystem allowance wins so a
// split audit/spool layout cannot consume a full allowance on each path.
func RootsLimit(roots []string) (int64, error) {
	limit := maxBudgetBytes
	for _, root := range normalizeRoots(roots) {
		rootLimit, err := FilesystemLimit(root)
		if err != nil {
			return 0, err
		}
		limit = min(limit, rootLimit)
	}
	return limit, nil
}

// Measure counts the stored bytes and removes nothing: only the owner of a kind
// of data knows which files belong together. Every file is counted once, for the
// innermost root that holds it.
func Measure(ctx context.Context, roots []string) (map[string]int64, error) {
	bytes := map[string]int64{}
	var owners []string
	for _, root := range roots {
		if abs, err := filepath.Abs(root); err == nil && root != "" {
			owners = append(owners, abs)
			bytes[abs] = 0
		}
	}
	for _, root := range normalizeRoots(roots) {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err = errors.Join(err, ctx.Err()); err != nil || d.IsDir() {
				return err
			}
			if info, err := d.Info(); err == nil {
				bytes[innermost(path, owners)] += info.Size()
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return bytes, nil
}

func innermost(path string, owners []string) string {
	owner := ""
	for _, root := range owners {
		if len(root) > len(owner) && inside(path, root) {
			owner = root
		}
	}
	return owner
}

func inside(path, root string) bool {
	return path == root || strings.HasPrefix(path, root+string(os.PathSeparator))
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
			if inside(candidate, root) {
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
