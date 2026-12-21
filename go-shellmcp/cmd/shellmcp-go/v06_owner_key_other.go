//go:build !linux && !darwin && !freebsd && !openbsd && !netbsd && !dragonfly

package main

import (
	"crypto/ed25519"
	"errors"
)

func readV06OwnerKey(string) (ed25519.PrivateKey, error) {
	return nil, errors.New("cannot verify owner seed file protection on this platform")
}
