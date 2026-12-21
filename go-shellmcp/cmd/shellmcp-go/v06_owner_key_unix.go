//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package main

import (
	"crypto/ed25519"
	"errors"
	"io"
	"os"
	"syscall"
)

func readV06OwnerKey(path string) (ed25519.PrivateKey, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 || (info.Mode() != 0400 && info.Mode() != 0600) || info.Size() != ed25519.SeedSize {
		return nil, errors.New("expected a singly linked regular 0400 or 0600 file owned by the caller with exactly 32 raw seed bytes")
	}
	var seed [ed25519.SeedSize + 1]byte
	defer clear(seed[:])
	if n, err := io.ReadFull(f, seed[:]); n != ed25519.SeedSize || err != io.ErrUnexpectedEOF {
		return nil, errors.New("cannot read exactly 32 raw seed bytes")
	}
	return ed25519.NewKeyFromSeed(seed[:ed25519.SeedSize]), nil
}
