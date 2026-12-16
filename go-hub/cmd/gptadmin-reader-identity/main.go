// gptadmin-reader-identity prepares private Reader state under its executing principal.
package main

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"os"

	"github.com/megamen32/gptadmin/bezhook/readeridentity"
)

func main() {
	args := os.Args[1:]
	anchorPath := ""
	switch {
	case len(args) == 2 && (args[0] == "prepare" || args[0] == "inspect" || args[0] == "verify"):
	case len(args) == 4 && args[0] == "verify" && args[2] == "--ca-file":
		anchorPath = args[3]
	default:
		fmt.Fprintln(os.Stderr, "Reader identity requires prepare, inspect or verify and a private directory")
		os.Exit(2)
	}
	id, err := readeridentity.Prepare(args[1], args[0] == "prepare")
	if err != nil {
		fmt.Fprintln(os.Stderr, "Reader identity unavailable; existing state was not replaced")
		os.Exit(1)
	}
	if args[0] != "verify" {
		fmt.Println(id.Label)
		return
	}
	var anchor *x509.CertPool
	if anchorPath != "" {
		if anchor, err = readAnchor(anchorPath); err != nil {
			fmt.Fprintln(os.Stderr, "Reader CA anchor unreadable: "+err.Error())
			os.Exit(1)
		}
	}
	if err := readeridentity.VerifyIssuerWithAnchor(context.Background(), id.Label, anchor); err != nil {
		fmt.Fprintln(os.Stderr, "Reader issuer could not be verified")
		os.Exit(1)
	}
	fmt.Println("Reader issuer verified")
}

func readAnchor(path string) (*x509.CertPool, error) {
	pemBytes, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pemBytes) {
		return nil, errors.New("no PEM certificate in " + path)
	}
	return pool, nil
}
