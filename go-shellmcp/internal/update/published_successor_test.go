package update

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestPublishedSuccessorSharedPolicyVectors(t *testing.T) {
	for _, tc := range []struct {
		name      string
		published []int
		installed int
		ceiling   int
		want      int
		refuses   bool
	}{
		{"unordered history", []int{1251, 1249, 1250}, 1249, 0, 1250, false},
		{"already current", []int{1251, 1249, 1250}, 1251, 0, 0, false},
		{"published not numerical successor", []int{1253, 1249, 1251}, 1249, 0, 1251, false},
		{"hub desired is an upper bound", []int{1253, 1249, 1251}, 1249, 1253, 1251, false},
		{"pin has no published next step", []int{1253, 1249, 1251}, 1249, 1250, 0, false},
		{"missing installed release refuses", []int{1248, 1250, 1251}, 1249, 0, 0, true},
		{"unknown installed build refuses", []int{1248, 1250, 1251}, 0, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := publishedSuccessor(tc.published, tc.installed, tc.ceiling)
			if got != tc.want || (err != nil) != tc.refuses {
				t.Fatalf("got %d %v; want %d refuses=%v", got, err, tc.want, tc.refuses)
			}
		})
	}
}

type successorIndexTransport func(*http.Request) (*http.Response, error)

func (f successorIndexTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPublishedSuccessorIndexNeverFallsBackToLatest(t *testing.T) {
	for _, tc := range []struct {
		name      string
		code      int
		full      bool
		wantCalls int
	}{
		{"rate limit", 403, false, 1},
		{"page budget exhausted", 200, true, releasePageBudget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: successorIndexTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Hostname() != "api.github.com" || r.URL.Path != "/repos/owner/repo/releases" {
					t.Fatalf("latest fallback or other unexpected request: %s", r.URL)
				}
				var rows []string
				if tc.full {
					for i := range releasePageSize {
						rows = append(rows, fmt.Sprintf(`{"tag_name":"v%d"}`, 1300+calls*releasePageSize+i))
					}
				}
				return &http.Response{StatusCode: tc.code, Request: r,
					Body: io.NopCloser(strings.NewReader("[" + strings.Join(rows, ",") + "]"))}, nil
			})}
			if got, err := NextGitHubBuild(context.Background(), "owner/repo", client, 1249, 1251); err == nil || got != 0 || calls != tc.wantCalls {
				t.Fatalf("unexpected election: %d %v, %d calls want %d", got, err, calls, tc.wantCalls)
			}
		})
	}
}
