package bitwarden

import (
	"bytes"
	"errors"
	"testing"
)

func TestParseKeyTable(t *testing.T) {
	cose := encodeCBOR(cborMapItem(
		pair(1, cborInt(4)),
		pair(2, cborBytesItem(seq(0, 16))),
		pair(3, cborInt(-70000)),
		pair(-1, cborBytesItem(seq(0, 32))),
	))
	padded := append(append([]byte{}, cose...), bytes.Repeat([]byte{byte(65 - len(cose))}, 65-len(cose))...)
	wrongKty := encodeCBOR(cborMapItem(pair(1, cborInt(3)), pair(2, cborBytesItem(seq(0, 16))), pair(3, cborInt(-70000)), pair(-1, cborBytesItem(seq(0, 32)))))
	wrongAlg := encodeCBOR(cborMapItem(pair(1, cborInt(4)), pair(2, cborBytesItem(seq(0, 16))), pair(3, cborInt(-70011)), pair(-1, cborBytesItem(seq(0, 32)))))
	shortKid := encodeCBOR(cborMapItem(pair(1, cborInt(4)), pair(2, cborBytesItem(seq(0, 15))), pair(3, cborInt(-70000)), pair(-1, cborBytesItem(seq(0, 32)))))
	shortValue := encodeCBOR(cborMapItem(pair(1, cborInt(4)), pair(2, cborBytesItem(seq(0, 16))), pair(3, cborInt(-70000)), pair(-1, cborBytesItem(seq(0, 31)))))
	badPadding := append(append([]byte{}, padded...), 0x00)
	tests := []struct {
		name    string
		raw     []byte
		wantAES bool
		wantErr error
	}{
		{"legacy 64 bytes", seq(0, 64), true, nil},
		{"padded COSE key", padded, false, nil},
		{"32 bytes is not supported", seq(0, 32), false, errKeyLength},
		{"63 bytes", seq(0, 63), false, errKeyLength},
		{"empty", nil, false, errKeyLength},
		{"65 bytes with zero padding", append(seq(0, 64), 0x00), false, errKeyFormat},
		{"padding count larger than the key", append(seq(0, 64), 0xff), false, errKeyFormat},
		{"bad padding after the key", badPadding, false, errKeyFormat},
		{"wrong key type", padPadded(wrongKty), false, errCOSEKey},
		{"wrong algorithm", padPadded(wrongAlg), false, errCOSEKey},
		{"short key id", padPadded(shortKid), false, errCOSEKey},
		{"short key value", padPadded(shortValue), false, errCOSEKey},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k, err := ParseKey(tt.raw)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Errorf("err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if (k.kind == keyAES) != tt.wantAES {
				t.Errorf("kind = %v, want AES %v", k.kind, tt.wantAES)
			}
		})
	}
}

// padPadded pads a COSE key to the 65-byte minimum with the last-byte rule.
func padPadded(b []byte) []byte {
	n := 65 - len(b)
	if n < 1 {
		n = 1
	}
	return append(append([]byte{}, b...), bytes.Repeat([]byte{byte(n)}, n)...)
}

func TestUnpadTables(t *testing.T) {
	pkcs := []struct {
		name  string
		block int
		in    []byte
		want  []byte
		err   bool
	}{
		{"one pad byte", 4, []byte{1, 2, 3, 1}, []byte{1, 2, 3}, false},
		{"full block", 16, append(seq(0, 16), bytes.Repeat([]byte{16}, 16)...), seq(0, 16), false},
		{"mixed pad bytes", 4, []byte{1, 2, 3, 4, 4, 3, 4, 4}, nil, true},
		{"zero count", 4, []byte{1, 2, 3, 0}, nil, true},
		{"count above block", 4, []byte{1, 2, 3, 5}, nil, true},
		{"not block aligned", 4, []byte{1, 2, 3}, nil, true},
		{"empty", 4, nil, nil, true},
	}
	for _, tt := range pkcs {
		t.Run("pkcs7 "+tt.name, func(t *testing.T) {
			got, err := unpadPKCS7(tt.in, tt.block)
			if (err != nil) != tt.err || (!tt.err && !bytes.Equal(got, tt.want)) {
				t.Errorf("got %v, %v; want %v, err %v", got, err, tt.want, tt.err)
			}
		})
	}
	last := []struct {
		name string
		in   []byte
		want []byte
		err  bool
	}{
		{"pad of 2", []byte{7, 8, 9, 2, 2}, []byte{7, 8, 9}, false},
		{"pad equals length", []byte{3, 3, 3}, []byte{}, false},
		{"pad longer than input", []byte{9}, nil, true},
		{"zero", []byte{1, 0}, nil, true},
		{"empty", nil, nil, true},
	}
	for _, tt := range last {
		t.Run("last "+tt.name, func(t *testing.T) {
			got, err := unpadLast(tt.in)
			if (err != nil) != tt.err || (!tt.err && !bytes.Equal(got, tt.want)) {
				t.Errorf("got %v, %v; want %v, err %v", got, err, tt.want, tt.err)
			}
		})
	}
}
