//go:build windows

package hub

import "sync"

var stateFileProcessLock sync.Mutex

const envDirectoryLock = false

func withEnvWriter(path string, fn func() error) error {
	return withStateFileLock(path, fn)
}

func withStateFileLock(_ string, fn func() error) error {
	stateFileProcessLock.Lock()
	defer stateFileProcessLock.Unlock()
	return fn()
}
