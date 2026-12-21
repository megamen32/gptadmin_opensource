// A host supplies the invitation privately and drives MCP over stdin/stdout.
package main

import (
	"context"
	"encoding/json"
	"log"
	"os"

	mesh "github.com/megamen32/gptadmin/go-shellmcp/sdk/mesh/v1"
)

func main() {
	ctx := context.Background()
	node := mesh.NewNode(os.Getenv("GPTADMIN_MESH_CORE_SOCKET"), mesh.Config{Name: "embedded"})
	defer node.Close()
	conn, words, err := node.Pair(ctx, os.Getenv("QA_INVITATION"))
	if err != nil {
		log.Fatal(err)
	}
	if err := json.NewEncoder(os.Stderr).Encode(words); err != nil {
		log.Fatal(err)
	}
	if err := conn.Stdio(ctx, os.Stdin, os.Stdout); err != nil {
		log.Fatal(err)
	}
}
