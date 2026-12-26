package server

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
)

type durableFile struct {
	name string
	data []byte
}

// writeOutboxFile keeps the previous content intact if the new one cannot be
// written (e.g. disk full). Only a successful acknowledgement removes it.
func writeOutboxFile(path string, data []byte) error {
	return writeDurableFiles(filepath.Dir(path), durableFile{filepath.Base(path), data})
}

// replaceWholeFile leaves either the old or the new content after a power cut,
// without waiting for the disk to record which. It costs one flush, not two.
func replaceWholeFile(path string, data []byte) error {
	staged, err := stageDurableFile(filepath.Dir(path), data)
	if err == nil {
		err = os.Rename(staged, path)
	}
	if err != nil && staged != "" {
		_ = os.Remove(staged)
	}
	return err
}

// writeDurableFiles replaces files of one directory in the given order, after
// the content of all of them is on the disk. The disk is waited for twice, not
// twice per file. After a power cut any of the names may still be the old one.
func writeDurableFiles(dir string, files ...durableFile) error {
	staged := make([]string, len(files))
	failures := make([]error, len(files))
	defer func() {
		for _, name := range staged {
			if name != "" {
				_ = os.Remove(name)
			}
		}
	}()
	var writes sync.WaitGroup
	for i := range files {
		writes.Go(func() { staged[i], failures[i] = stageDurableFile(dir, files[i].data) })
	}
	writes.Wait()
	if err := errors.Join(failures...); err != nil {
		return err
	}
	for i, file := range files {
		if err := os.Rename(staged[i], filepath.Join(dir, file.name)); err != nil {
			return err
		}
		staged[i] = ""
	}
	return syncReceiptDirectory(dir)
}

func stageDurableFile(dir string, data []byte) (string, error) {
	f, err := os.CreateTemp(dir, ".outbox-*")
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	return f.Name(), errors.Join(err, f.Close())
}
