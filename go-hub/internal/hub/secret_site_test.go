package hub

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// An agent that guesses a name of its own must still learn that this site
// already has a saved secret (seen in the first acceptance run).
func TestMCPSecretRequestNamesSavedSecretsOfTheSameSite(t *testing.T) {
	for _, extra := range []string{``, `,"generate":true`} {
		s := newSecretTestServer(t)
		_, token, err := s.secretStore.createNamedRequest(generateOwner(), "Router", "ROUTER", time.Minute, false,
			SecretRequestMeta{Name: "router-admin", Scope: []string{"router.lan"}, Account: "admin", Remember: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.secretStore.ConsumeRequest(token, "synthetic-router-value"); err != nil {
			t.Fatal(err)
		}
		_, body := generateCall(t, s, `{"name":"my-guess","scope":"http://router.lan:8088","account":"admin"`+extra+`}`)
		body = unescapeMarks(body)
		if !strings.Contains(body, `"saved_for_site":["<secret:router-admin>"]`) {
			t.Fatalf("extra %q: saved secret of the site is not named: %s", extra, body)
		}
		_, other := generateCall(t, s, `{"name":"unrelated","scope":"other.lan"`+extra+`}`)
		if strings.Contains(other, "saved_for_site") {
			t.Fatalf("extra %q: other site must not list it: %s", extra, other)
		}
	}
}

func TestParseGenerateArgAcceptsJSONNumber(t *testing.T) {
	opts, want, err := parseGenerateArg(map[string]any{"length": json.Number("32")})
	if err != nil || !want || opts.Length != 32 {
		t.Fatalf("got %+v %v %v", opts, want, err)
	}
	if _, _, err := parseGenerateArg(map[string]any{"length": json.Number("32.5")}); err == nil {
		t.Fatal("a fraction must be refused")
	}
}
