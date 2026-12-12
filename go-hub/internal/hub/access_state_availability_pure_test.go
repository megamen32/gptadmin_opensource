package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"testing"
)

func TestAccessStateAvailabilityClassification(t *testing.T) {
	cases := []struct {
		name  string
		err   error
		want  accessStateFault
		found bool
	}{
		{"none", nil, accessStateFault{}, false},
		{"real denial", errors.New("access profile denies this facade"), accessStateFault{}, false},
		{"revoked", errors.New("token revoked"), accessStateFault{}, false},
		{"missing", accessStateError("tokens", &fs.PathError{Op: "open", Path: "private", Err: fs.ErrNotExist}), accessStateFault{"tokens", "missing"}, true},
		{"permission", accessStateError("clients", &fs.PathError{Op: "open", Path: "private", Err: fs.ErrPermission}), accessStateFault{"clients", "permission"}, true},
		{"syntax", accessStateError("profiles", &json.SyntaxError{Offset: 4}), accessStateFault{"profiles", "invalid_json"}, true},
		{"shape", accessStateError("snapshot", &json.UnmarshalTypeError{Value: "private", Type: reflect.TypeOf("")}), accessStateFault{"snapshot", "invalid_json"}, true},
		{"io", accessStateError("profiles", &fs.PathError{Op: "read", Path: "private", Err: errors.New("private")}), accessStateFault{"profiles", "io_error"}, true},
		{"invalid", accessStateError("profiles", errors.New("private profile content")), accessStateFault{"profiles", "invalid_state"}, true},
		{"unknown store", accessStateError("private", errors.New("private")), accessStateFault{"authorization", "invalid_state"}, true},
		{"wrapped", fmt.Errorf("outer: %w", accessStateError("tokens", fs.ErrNotExist)), accessStateFault{"tokens", "missing"}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, found := classifyAccessStateFailure(c.err)
			if got != c.want || found != c.found {
				t.Fatalf("got=%v/%v want=%v/%v", got, found, c.want, c.found)
			}
		})
	}
	if accessStateError("profiles", nil) != nil {
		t.Fatal("nil error became a failure")
	}
	original := accessStateError("profiles", fs.ErrPermission)
	if accessStateError("snapshot", original) != original {
		t.Fatal("wrapping lost the original store")
	}
	if !errors.Is(original, fs.ErrPermission) {
		t.Fatal("cause was lost")
	}
	if original.Error() != "authorization state is temporarily unavailable" {
		t.Fatal("unsafe public error text")
	}
}
