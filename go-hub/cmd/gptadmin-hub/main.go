package main

import (
	"log"
	"os"

	"github.com/megamen32/gptadmin/go-hub/internal/hub"
)

func main() {
	cfg := hub.FromEnv()
	if len(os.Args) > 1 && os.Args[1] == "provision-sequence" {
		if len(os.Args) != 3 {
			log.Fatal("usage: gptadmin-hub provision-sequence SIGNED_MANIFEST")
		}
		if err := hub.ProvisionStoppedSequenceDomain(cfg, os.Args[2]); err != nil {
			log.Fatal(err)
		}
		return
	}
	if err := hub.New(cfg).ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}
