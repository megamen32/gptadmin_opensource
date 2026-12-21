//go:build !linux

package main

import mesh "github.com/megamen32/gptadmin/go-shellmcp/sdk/mesh/v1"

func loadDirectKeys(directKeyFiles) (mesh.DirectKeys, error) {
	return mesh.DirectKeys{}, mesh.ErrDirectDenied
}
