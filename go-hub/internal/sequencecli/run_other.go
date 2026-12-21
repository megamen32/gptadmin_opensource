//go:build !linux

package sequencecli

import "errors"

func Run([]string) error {
	return errors.New("sequence-authority requires Linux")
}
