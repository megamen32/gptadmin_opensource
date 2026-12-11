package receiptredaction

import (
	"encoding/base64"
	"reflect"
	"testing"
)

func TestValuesTypedStringMap(t *testing.T) {
	for _, tt := range []struct {
		name        string
		input, want map[string]string
	}{
		{"literal", map[string]string{"unusual": "a literal$VALUE z"}, map[string]string{"unusual": "a *** z"}},
		{"binary", map[string]string{"stdout_base64": base64.StdEncoding.EncodeToString([]byte("literal$VALUE"))}, map[string]string{"stdout_base64": base64.StdEncoding.EncodeToString([]byte("***"))}},
		{"invalid binary", map[string]string{"stdout_base64": "!"}, map[string]string{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			before := map[string]string{}
			for k, v := range tt.input {
				before[k] = v
			}
			got := Values(tt.input, []string{"literal$VALUE"})
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %#v want %#v", got, tt.want)
			}
			if !reflect.DeepEqual(before, tt.input) {
				t.Fatal("input mutated")
			}
		})
	}
}
