package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type successorTransport func(*http.Request) (*http.Response, error)

func (f successorTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestInstalledShellRuntimeElectsOnlyNextPublishedBuild(t *testing.T) {
	previous, previousTransport := BuildVersion, http.DefaultTransport
	BuildVersion = "1249"
	t.Cleanup(func() { BuildVersion, http.DefaultTransport = previous, previousTransport })
	t.Setenv("SHELLMCP_LATEST_BUILD", "")
	http.DefaultTransport = successorTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.Path {
		case "/owner/repo/releases/latest":
			// The old final redirect commits a jump to 1251.
			r = r.Clone(r.Context())
			r.URL.Path = "/owner/repo/releases/tag/v1251"
		case "/repos/owner/repo/releases":
			builds := []int{1251, 1249, 1250}
			var rows []string
			for _, build := range builds {
				rows = append(rows, fmt.Sprintf(`{"tag_name":"v%d","name":"Bez Hands v%d","published_at":"2026-12-18T19:00:00Z","draft":false,"prerelease":false}`, build, build))
			}
			body = "[" + strings.Join(rows, ",") + "]"
		default:
			t.Fatalf("unexpected release query: %s", r.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	build, err := resolveDesiredBuild(context.Background(), "owner/repo")
	if err != nil || build != 1250 {
		t.Fatalf("installed build 1249 should elect 1250, got %d: %v", build, err)
	}
}

func TestHubDesiredBuildCannotSkipAnInterveningRelease(t *testing.T) {
	previous, previousTransport := BuildVersion, http.DefaultTransport
	BuildVersion = "1249"
	t.Cleanup(func() { BuildVersion, http.DefaultTransport = previous, previousTransport })
	t.Setenv("SHELLMCP_SELF_REPAIR_DISABLE", "")
	t.Setenv("SHELLMCP_LATEST_BUILD", "1251")
	requested := make(chan string, 1)
	http.DefaultTransport = successorTransport(func(r *http.Request) (*http.Response, error) {
		status, body := 200, ""
		switch r.URL.Path {
		case "/repos/owner/repo/releases":
			body = `[{"tag_name":"v1251","name":"Bez Hands v1251","published_at":"2026-12-18T19:00:00Z","draft":false,"prerelease":false},
			         {"tag_name":"v1249","name":"Bez Hands v1249","published_at":"2026-12-18T19:00:00Z","draft":false,"prerelease":false},
			         {"tag_name":"v1250","name":"Bez Hands v1250","published_at":"2026-12-18T19:00:00Z","draft":false,"prerelease":false}]`
		default:
			// Model the selected release missing its platform checksum. The
			// updater must stop, not use a different release or touch disk.
			requested <- r.URL.Path
			status = http.StatusNotFound
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	for _, autonomous := range []bool{false, true} {
		s := &Server{}
		if autonomous {
			s.triggerGitHubSelfRepair(0, "owner/repo", true)
		} else {
			s.applyHubRuntimeSettings(map[string]any{"self_repair_enabled": true, "desired_build_version": 1251, "release_repo": "owner/repo"})
		}
		select {
		case got := <-requested:
			if got != "/owner/repo/releases/download/v1250/gptadmin-checksums.txt" {
				t.Errorf("autonomous=%t jumped release: %s", autonomous, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("expected a release checksum request")
		}
		until := time.Now().Add(time.Second)
		for s.selfRepairBusy.Load() && time.Now().Before(until) {
			time.Sleep(time.Millisecond)
		}
		if s.selfRepairBusy.Load() || s.selfRepairState.Load() != "failed" {
			t.Fatal("missing selected artifact must fail safely")
		}
		select {
		case got := <-requested:
			t.Fatalf("unexpected fallback after missing selected checksum: %s", got)
		default:
		}
	}
}
