package hub

import (
	"path/filepath"
	"testing"
	"time"
)

func TestFileShareStorePersistsAndRevokes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shares.json")
	now := time.Unix(1000, 0)
	store := fileShareStore{path: path}
	grant := fileShareGrant{Owner: "one", Target: "file:b", Path: "/files/a", Expires: now.Add(time.Minute).Unix()}
	saved, token, err := store.issue(grant, now)
	if err != nil {
		t.Fatal(err)
	}
	reloaded := fileShareStore{path: path}
	got, err := reloaded.lookup(token, now)
	if err != nil || got != saved {
		t.Fatalf("lookup after restart: %v", err)
	}
	if _, err := reloaded.lookup(token+"x", now); err == nil {
		t.Fatal("tampered token accepted")
	}
	if _, err := reloaded.lookup(token, now.Add(time.Minute)); err == nil {
		t.Fatal("expired token accepted")
	}
	if err := reloaded.revoke("two", saved.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := reloaded.lookup(token, now); err != nil {
		t.Fatal("foreign caller revoked share")
	}
	for range 2 {
		if err := reloaded.revoke("one", saved.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := reloaded.lookup(token, now); err == nil {
		t.Fatal("revoked token accepted")
	}
}

func TestFileShareNextStepQuotesFilename(t *testing.T) {
	grant := fileShareGrant{Name: "a 'file*.txt"}
	const link = "https://hub.example/share/token"
	if got := fileShareNextStep(grant, link); got != `curl -fL -C - -o './a '"'"'file*.txt' --url 'https://hub.example/share/token'` {
		t.Fatalf("download command: %q", got)
	}
	grant.Upload = true
	if got := fileShareNextStep(grant, link); got != `curl --globoff --fail --upload-file './a '"'"'file*.txt' --url 'https://hub.example/share/token'` {
		t.Fatalf("upload command: %q", got)
	}
}
