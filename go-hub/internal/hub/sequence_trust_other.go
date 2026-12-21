//go:build !linux

package hub

import "os"

func sameSequenceMetadata(os.FileInfo, os.FileInfo) bool { return false }

func trustedSequencePath(string) bool { return false }

func sequenceQueueIdentity(string, uint64, uint64) bool { return false }
