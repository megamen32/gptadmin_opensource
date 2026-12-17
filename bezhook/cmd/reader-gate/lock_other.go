//go:build !linux

package main

import (
	"errors"
	"os"
)

func lockState(string) (*os.File, error) { return nil, errors.New("durable gate requires Linux") }
