//go:build !stagedcommit

package quorum

func orderedCommitter(path string, _ []byte) func([]byte) error {
	return func(data []byte) error { return writeOrderedImage(path, data) }
}
