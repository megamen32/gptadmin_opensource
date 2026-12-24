package links

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/megamen32/gptadmin/bezhook/publisher"
)

func TestCatalogShowsOnlyLiveOwners(t *testing.T) {
	d, now := Dir(filepath.Join(t.TempDir(), "links")), time.Now()
	g := publisher.Grant{ID: "abcdefghij23", Port: 3000}
	if len(d.List(now)) != 0 || d.Remove(g.ID) || d.Touch(g.ID, now) {
		t.Fatal("a missing catalog is empty")
	}
	if err := d.Put(g); err != nil {
		t.Fatal(err)
	}
	if got := d.List(now)[g.ID]; got.Port != 3000 {
		t.Fatalf("list: %+v", got)
	}
	if len(d.List(now.Add(stale+time.Second))) != 0 {
		t.Error("a dead owner's link is still listed")
	}
	if !d.Touch(g.ID, now.Add(stale)) || len(d.List(now.Add(stale+time.Second))) != 1 {
		t.Error("a beat must keep the link listed")
	}
	if !d.Remove(g.ID) || d.Touch(g.ID, now) {
		t.Error("a withdrawn link must look unwanted to its owner")
	}
}

func TestCatalogRejectsForeignNames(t *testing.T) {
	root := t.TempDir()
	d, victim := Dir(filepath.Join(root, "links")), filepath.Join(root, "victim.json")
	if err := os.WriteFile(victim, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"../victim", "", "ABCDEFGHIJ23", "abcdefghij23/../../victim"} {
		if d.Remove(id) || d.Put(publisher.Grant{ID: id}) == nil {
			t.Errorf("%q was accepted", id)
		}
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatal(err)
	}
	if Dir("").Put(publisher.Grant{ID: "abcdefghij23"}) == nil || len(Dir("").List(time.Now())) != 0 {
		t.Error("a catalog without a directory must stay empty")
	}
}
