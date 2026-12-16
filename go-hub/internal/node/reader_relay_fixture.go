//go:build readerintegration

package node

import (
	"errors"
	"os"
	"strconv"
)

func readerRelay() (string, int, string, error) {
	port, err := strconv.Atoi(os.Getenv("BEZHANDS_READER_FIXTURE_TLS_PORT"))
	if err != nil || port < 1 || port > 65535 {
		return "", 0, "", errors.New("invalid fixture relay port")
	}
	return "127.0.0.1", port, "127.0.0.1", nil
}
