package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/server"
)

func installV06Rights(args []string) error {
	fs := flag.NewFlagSet("install-v06-rights", flag.ContinueOnError)
	dir := fs.String("identity-dir", "", "absolute path to the existing private executor identity directory")
	domain := fs.String("domain", "", "trusted authority domain")
	owner := fs.String("owner-public-key", "", "independently trusted Ed25519 public key (unpadded base64url)")
	input := fs.String("signed-rights", "", "owner-signed V06 SignedRights JSON file")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 || *dir == "" || *domain == "" || *owner == "" || *input == "" {
		fs.Usage()
		return errors.New("all four options are required; no positional arguments")
	}
	f, err := os.Open(*input)
	if err != nil {
		return err
	}
	defer f.Close()
	path, err := server.InstallV06Rights(*dir, *domain, *owner, f)
	if err != nil {
		return err
	}
	_, err = fmt.Println(path)
	return err
}
