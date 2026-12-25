package partialwire

import (
	"strings"
	"testing"
)

func TestBatchStaysWithinItsLimit(t *testing.T) {
	var batch Batch
	for i := range 1000 {
		batch.Add(Part{Message: strings.Repeat("x", i%300), Progress: float64(i)}, 4096)
		if batch.Size() > 4096 || len(batch.Parts)+batch.Dropped != i+1 {
			t.Fatalf("part %d: %d bytes, %d kept, %d dropped", i, batch.Size(), len(batch.Parts), batch.Dropped)
		}
	}
	if last := batch.Parts[len(batch.Parts)-1]; last.Progress != 999 {
		t.Fatalf("the newest part is lost: %v", last)
	}
	if !strings.HasPrefix(batch.Text(1<<20), "…\n") {
		t.Fatal("the text hides that its start is missing")
	}
}

func TestLargePartKeepsWhatFits(t *testing.T) {
	var batch Batch
	batch.Add(Part{Message: "found", Meta: map[string]any{"rows": strings.Repeat("y", 5000)}}, 1000)
	if batch.Parts[0].Message != "found" || batch.Parts[0].Meta != nil {
		t.Fatalf("%+v", batch.Parts[0])
	}
	batch.Add(Part{Message: strings.Repeat("я", 5000) + "end"}, 1000)
	if text := batch.Text(100); batch.Size() > 1000 || !strings.HasSuffix(text, "end") || strings.ContainsRune(text, '\uFFFD') {
		t.Fatalf("%d bytes, %q", batch.Size(), text)
	}
}
