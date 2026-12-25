package server

import (
	"strings"
	"testing"
)

func TestVersionRequested(t *testing.T) {
	for args, want := range map[string]bool{
		"--version": true, "-version": true, "version": true, "": false, "stdio": false,
		"issue-v06-rights --version 2": false,
	} {
		if got := VersionRequested(strings.Fields(args)); got != want {
			t.Errorf("%q: got %v", args, got)
		}
	}
}
