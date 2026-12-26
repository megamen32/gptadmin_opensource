package bitwarden

import (
	"net/http"
	"net/url"
	"testing"
)

func TestSameOriginRedirectTable(t *testing.T) {
	mk := func(raw string) *http.Request {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Request{URL: u}
	}
	first := mk("https://api.example.test/sync")
	tests := []struct {
		name    string
		next    string
		hops    int
		wantErr bool
	}{
		{"same host and scheme", "https://api.example.test/other", 1, false},
		{"other host", "https://elsewhere.example.test/sync", 1, true},
		{"downgrade to http", "http://api.example.test/sync", 1, true},
		{"too many hops", "https://api.example.test/again", maxRedirects + 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			via := make([]*http.Request, tt.hops)
			for i := range via {
				via[i] = first
			}
			err := sameOriginRedirect(mk(tt.next), via)
			if (err != nil) != tt.wantErr {
				t.Errorf("err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestTokenAndKeyPrintRedacted(t *testing.T) {
	tok := Token{value: "secret-token"}
	if got := tok.String(); got != "bitwarden.Token(redacted)" {
		t.Errorf("Token.String = %q", got)
	}
	k := Key{kind: keyAES, enc: seq(0, 32)}
	if got := k.String(); got != "bitwarden.Key(redacted)" {
		t.Errorf("Key.String = %q", got)
	}
}
