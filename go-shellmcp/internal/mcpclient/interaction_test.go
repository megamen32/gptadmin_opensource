package mcpclient

import (
	"errors"
	"fmt"
	"testing"
)

func TestOnlyAListMayBeKeptFromTheCaller(t *testing.T) {
	status := func(code int) error {
		return fmt.Errorf("wrapped: %w", &httpStatusError{status: code, err: errors.New("refused")})
	}
	missing := &rpcApplicationError{errors.New("no"), codeMethodMissing}
	for _, tc := range []struct {
		method string
		err    error
		want   bool
	}{
		{"prompts/list", status(403), true}, {"resources/list", status(403), true}, {"completion/complete", status(403), true},
		{"prompts/get", status(403), false}, {"resources/read", status(403), false}, {"prompts/list", status(401), false},
		{"prompts/list", status(500), false}, {"prompts/list", errors.New("offline"), false}, {"prompts/list", nil, false},
		{"prompts/get", missing, true},
	} {
		if NotOffered(tc.method, tc.err) != tc.want {
			t.Errorf("%s after %v", tc.method, tc.err)
		}
	}
}
