package readeridentity_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The consumer is a real program using only the exported production API.
func TestConsumerLifecycle(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "consumer.go")
	binary := filepath.Join(root, "consumer")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	program := `package main
import("fmt";"os";"github.com/megamen32/gptadmin/bezhook/readeridentity")
func main(){v,e:=readeridentity.Prepare(os.Args[1],os.Args[2]=="new");if e!=nil{fmt.Fprintln(os.Stderr,"identity unavailable");os.Exit(1)};fmt.Println(v.Label)}
`
	if err := os.WriteFile(source, []byte(program), 0600); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-o", binary, source)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("consumer build: %v: %s", err, out)
	}
	run := func(dir, mode string) (string, error) {
		c := exec.Command(binary, dir, mode)
		out, err := c.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	first := filepath.Join(root, "first")
	other := filepath.Join(root, "other")
	a, e := run(first, "new")
	if e != nil {
		t.Fatal("new identity", a, e)
	}
	key := filepath.Join(first, "reader.key")
	material, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := hex.DecodeString(strings.TrimSpace(string(material)))
	if err != nil || len(raw) != 32 {
		t.Fatal("invalid stored format")
	}
	sum := sha256.Sum256(raw)
	if a != "u-"+hex.EncodeToString(sum[:16]) {
		t.Fatal("wrong Reader label")
	}
	b, e := run(first, "existing")
	if e != nil || a != b {
		t.Fatal("restart changed identity", a, b, e)
	}
	c, e := run(other, "new")
	if e != nil || a == c {
		t.Fatal("installations share identity", a, c, e)
	}
	if err := os.WriteFile(key, []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, e = run(first, "existing"); e == nil {
		t.Fatal("malformed identity accepted")
	}
	data, _ := os.ReadFile(key)
	if string(data) != "invalid" {
		t.Fatal("malformed identity overwritten")
	}
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	if _, e = run(first, "existing"); e == nil {
		t.Fatal("missing configured identity accepted")
	}
	if _, e = run(first, "new"); e == nil {
		t.Fatal("configured identity silently recreated")
	}
	if _, e = os.Stat(key); !os.IsNotExist(e) {
		t.Fatal("missing identity recreated", e)
	}
}
