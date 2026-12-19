package hub

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// This test uses the incident's observed object-in-string-map shape,
// substituting a harmless synthetic field and value. The fixture is not
// executable and never sends requests to a real system.
func TestPollQueueIdentifiesOnlyRecordWithNonStringEnv(t *testing.T) {
	const badID = "qa-invalid-env"
	const healthyID = "qa-next"
	responses := []string{
		`{"id":"qa-invalid-env","tool_name":"fixture/noop","env":{"QA_SETTING":{"value":"fixture-marker"}}}`,
		`{"id":"qa-next","tool_name":"fixture/noop","env":{"QA_SETTING":"test"}}`,
	}
	polls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, "/queue/") || polls >= len(responses) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, responses[polls])
		polls++
	}))
	defer s.Close()
	c := New(s.URL, nil, "", "", "")
	bad, found, err := c.PollQueue(context.Background(), Beat{Name: "fixture"}, 1)
	if found || err == nil {
		t.Fatal("an entry with non-string env must never be presented for execution")
	}
	if bad.ID != badID {
		t.Errorf("observed external queue poll: want identity of only rejected row %q, got %q; error category %T", badID, bad.ID, err)
	}
	if strings.Contains(err.Error(), "fixture-marker") || strings.Contains(err.Error(), "QA_SETTING") {
		t.Error("rejection leaked synthetic environment contents in the diagnostic")
	}
	next, found, err := c.PollQueue(context.Background(), Beat{Name: "fixture"}, 1)
	if err != nil || !found || next.ID != healthyID || polls != 2 {
		t.Fatalf("the next healthy entry must read independently: got id=%q found=%v polls=%d", next.ID, found, polls)
	}
}
