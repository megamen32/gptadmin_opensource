package main

import (
	"fmt"
	"os"

	"github.com/megamen32/gptadmin/go-hub/internal/sequencecli"
)

func main() {
	if err := sequencecli.Run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
