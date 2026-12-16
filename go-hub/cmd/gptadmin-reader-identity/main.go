// gptadmin-reader-identity prepares private Reader state under its executing principal.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/megamen32/gptadmin/bezhook/readeridentity"
)

func main() {
	if len(os.Args) != 3 || (os.Args[1] != "prepare" && os.Args[1] != "inspect" && os.Args[1] != "verify") {
		fmt.Fprintln(os.Stderr, "Reader identity requires prepare, inspect or verify and a private directory")
		os.Exit(2)
	}
	id, err := readeridentity.Prepare(os.Args[2], os.Args[1] == "prepare")
	if err != nil {
		fmt.Fprintln(os.Stderr, "Reader identity unavailable; existing state was not replaced")
		os.Exit(1)
	}
	if os.Args[1] == "verify" {
		if err := readeridentity.VerifyIssuer(context.Background(), id.Label); err != nil {
			fmt.Fprintln(os.Stderr, "Reader issuer could not be verified")
			os.Exit(1)
		}
		fmt.Println("Reader issuer verified")
		return
	}
	fmt.Println(id.Label)
}
