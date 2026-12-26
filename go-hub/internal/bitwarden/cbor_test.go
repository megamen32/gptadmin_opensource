package bitwarden

import (
	"bytes"
	"math/rand"
	"reflect"
	"strings"
	"testing"
)

func TestDecodeCBORTable(t *testing.T) {
	deep := bytes.Repeat([]byte{0x81}, cborMaxDepth+2) // nested arrays one past the limit
	deep = append(deep, 0x00)
	tooMany := append([]byte{0x99, 0x04, 0x01}, make([]byte, 1025)...) // 1025 array items
	tests := []struct {
		name    string
		in      []byte
		wantErr bool
	}{
		{"empty", nil, true},
		{"uint 0", []byte{0x00}, false},
		{"uint 1 byte", []byte{0x18, 0xff}, false},
		{"negative -70000", []byte{0x3a, 0x00, 0x01, 0x11, 0x6f}, false},
		{"bytes of length 2", []byte{0x42, 1, 2}, false},
		{"short length", []byte{0x58}, true},
		{"length beyond input", []byte{0x44, 1, 2}, true},
		{"huge 8-byte length", []byte{0x5b, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 1}, true},
		{"array count beyond input", []byte{0x9b, 0, 0, 0, 0, 0, 0, 0, 0xff}, true},
		{"map count beyond input", []byte{0xb8, 0xff}, true},
		{"indefinite array", []byte{0x9f, 0x01, 0xff}, true},
		{"float", []byte{0xf9, 0x3c, 0x00}, true},
		{"simple value", []byte{0xf5}, true},
		{"reserved additional info", []byte{0x1c}, true},
		{"invalid utf-8 text", []byte{0x61, 0xff}, true},
		{"map with a missing value", []byte{0xa1, 0x01}, true},
		{"trailing bytes", []byte{0x00, 0x00}, true},
		{"nesting past the limit", deep, true},
		{"more items than the limit", tooMany, true},
		{"tag 16 around an array", []byte{0xd0, 0x80}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := decodeCBOR(tt.in)
			if (err != nil) != tt.wantErr {
				t.Errorf("err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	tests := []struct {
		name string
		item cborItem
	}{
		{"small int", cborInt(23)},
		{"one-byte int", cborInt(200)},
		{"two-byte int", cborInt(70000)},
		{"negative", cborInt(-70000)},
		{"empty bytes", cborBytesItem(nil)},
		{"bytes", cborBytesItem(bytes.Repeat([]byte{7}, 300))},
		{"text", cborTextItem("application/x.bitwarden.utf8-padded")},
		{"array", cborArrayItem(cborInt(1), cborTextItem("Encrypt0"), cborBytesItem(nil))},
		{"map", cborMapItem(pair(1, cborInt(-70000)), pair(-1, cborBytesItem([]byte{1, 2})))},
		{"tag", cborItem{major: cborTag, tag: 16, items: []cborItem{cborArrayItem()}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			enc := encodeCBOR(tt.item)
			back, err := decodeCBOR(enc)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(normalize(back), normalize(tt.item)) {
				t.Errorf("round trip = %+v, want %+v", back, tt.item)
			}
			if !bytes.Equal(encodeCBOR(back), enc) {
				t.Error("re-encoding changed the bytes")
			}
		})
	}
}

// normalize makes empty slices nil so decoded and built items compare equal.
func normalize(it cborItem) cborItem {
	if len(it.bytes) == 0 {
		it.bytes = nil
	}
	if len(it.items) == 0 {
		it.items = nil
	}
	if len(it.pairs) == 0 {
		it.pairs = nil
	}
	for i := range it.items {
		it.items[i] = normalize(it.items[i])
	}
	for i := range it.pairs {
		it.pairs[i].key = normalize(it.pairs[i].key)
		it.pairs[i].value = normalize(it.pairs[i].value)
	}
	return it
}

func TestCBORDoesNotPanicOnTruncatedOrRandomInput(t *testing.T) {
	valid := encodeCBOR(cborMapItem(
		pair(1, cborInt(-70000)),
		pair(3, cborTextItem("application/x.bitwarden.utf8-padded")),
		pair(4, cborBytesItem(bytes.Repeat([]byte{9}, 16))),
	))
	for i := 0; i <= len(valid); i++ {
		if _, err := decodeCBOR(valid[:i]); i < len(valid) && err == nil {
			t.Errorf("prefix of %d bytes decoded without error", i)
		}
	}
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 20000; i++ {
		buf := make([]byte, rng.Intn(64))
		rng.Read(buf)
		_, _ = decodeCBOR(buf)
	}
	_, _ = decodeCBOR(bytes.Repeat([]byte{0xff}, 100))
	_, _ = decodeCBOR([]byte(strings.Repeat("\x9f", 50)))
}

func TestIntFieldsTable(t *testing.T) {
	tests := []struct {
		name    string
		item    cborItem
		wantErr bool
	}{
		{"int labels", cborMapItem(pair(1, cborInt(4)), pair(-1, cborBytesItem(nil))), false},
		{"text key", cborMapItem(cborPair{key: cborTextItem("a"), value: cborInt(1)}), true},
		{"repeated label", cborMapItem(pair(1, cborInt(4)), pair(1, cborInt(5))), true},
		{"not a map", cborArrayItem(), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := intFields(tt.item)
			if (err != nil) != tt.wantErr {
				t.Errorf("err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}
