package bitwarden

import (
	"bytes"
	"errors"
	"testing"
)

// coseParts builds a COSE_Encrypt0 from its parts for the table below.
func coseParts(prot []byte, unprot cborItem, body []byte, tag bool) []byte {
	msg := cborArrayItem(cborBytesItem(prot), unprot, cborBytesItem(body))
	if tag {
		return encodeCBOR(cborItem{major: cborTag, tag: 16, items: []cborItem{msg}})
	}
	return encodeCBOR(msg)
}

func TestParseCOSEEncrypt0Table(t *testing.T) {
	nonce := seq(0, 24)
	kid := seq(0, 16)
	header := func(alg int64, ct *cborItem, kidLen int) []byte {
		pairs := []cborPair{pair(1, cborInt(alg)), pair(4, cborBytesItem(seq(0, byte(kidLen))))}
		if ct != nil {
			pairs = append(pairs, pair(3, *ct))
		}
		return encodeCBOR(cborMapItem(pairs...))
	}
	nonceHeader := cborMapItem(pair(5, cborBytesItem(nonce)))
	padded := cborTextItem(contentTypePaddedUTF8)
	octet := cborInt(contentTypeOctetStream)
	tests := []struct {
		name    string
		data    []byte
		wantErr error
		padded  bool
	}{
		{"plain message", coseParts(header(-70000, &octet, 16), nonceHeader, []byte("c"), false), nil, false},
		{"tagged 16", coseParts(header(-70000, &octet, 16), nonceHeader, []byte("c"), true), nil, false},
		{"padded text label", coseParts(header(-70000, &padded, 16), nonceHeader, []byte("c"), false), nil, true},
		{"another tag", encodeCBOR(cborItem{major: cborTag, tag: 17, items: []cborItem{cborArrayItem()}}), errCOSE, false},
		{"not an array", encodeCBOR(cborMapItem()), errCOSE, false},
		{"two elements", encodeCBOR(cborArrayItem(cborBytesItem(nil), cborMapItem())), errCOSE, false},
		{"algorithm AES-CBC-HMAC", coseParts(header(-70011, &octet, 16), nonceHeader, []byte("c"), false), errCOSEAlg, false},
		{"no algorithm", coseParts(encodeCBOR(cborMapItem(pair(4, cborBytesItem(kid)))), nonceHeader, []byte("c"), false), errCOSEAlg, false},
		{"short key id", coseParts(header(-70000, &octet, 15), nonceHeader, []byte("c"), false), errCOSE, false},
		{"short nonce", coseParts(header(-70000, &octet, 16), cborMapItem(pair(5, cborBytesItem(seq(0, 12)))), []byte("c"), false), errCOSE, false},
		{"no nonce", coseParts(header(-70000, &octet, 16), cborMapItem(), []byte("c"), false), errCOSE, false},
		{"protected header is not a map", coseParts(encodeCBOR(cborArrayItem()), nonceHeader, []byte("c"), false), errCOSE, false},
		{"protected header is garbage", coseParts([]byte{0xff}, nonceHeader, []byte("c"), false), errCOSE, false},
		{"body is text", encodeCBOR(cborArrayItem(cborBytesItem(header(-70000, &octet, 16)), nonceHeader, cborTextItem("c"))), errCOSE, false},
		{"empty input", nil, errEmptyInput, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg, err := parseCOSEEncrypt0(tt.data)
			if tt.wantErr == nil {
				if err != nil {
					t.Fatalf("err = %v", err)
				}
				if msg.padded != tt.padded {
					t.Errorf("padded = %v, want %v", msg.padded, tt.padded)
				}
				return
			}
			if !errors.Is(err, tt.wantErr) && err == nil {
				t.Errorf("err = nil, want %v", tt.wantErr)
			}
		})
	}
}

func TestOpenCOSESealRoundTrip(t *testing.T) {
	key := Key{kind: keyCOSE, alg: coseAlgXChaCha, enc: seq(0, 32), kid: seq(0, 16)}
	for _, text := range []bool{false, true} {
		enc, err := sealCOSE(key, []byte("hello"), text, bytes.NewReader(make([]byte, 24)))
		if err != nil {
			t.Fatal(err)
		}
		got, err := Decrypt(key, enc)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "hello" {
			t.Errorf("text=%v: got %q", text, got)
		}
	}
	if _, err := sealCOSE(Key{kind: keyAES}, []byte("x"), true, bytes.NewReader(make([]byte, 24))); !errors.Is(err, errKeyType) {
		t.Errorf("legacy key: err = %v", err)
	}
}

func TestParseCOSEKeyTable(t *testing.T) {
	good := encodeCBOR(cborMapItem(pair(1, cborInt(4)), pair(2, cborBytesItem(seq(0, 16))), pair(3, cborInt(-70000)), pair(-1, cborBytesItem(seq(0, 32)))))
	if _, err := parseCOSEKey(good); err != nil {
		t.Fatalf("good key: %v", err)
	}
	missing := encodeCBOR(cborMapItem(pair(1, cborInt(4)), pair(2, cborBytesItem(seq(0, 16))), pair(3, cborInt(-70000))))
	for _, tt := range []struct {
		name string
		in   []byte
	}{
		{"missing key value", missing},
		{"not a map", encodeCBOR(cborArrayItem())},
		{"garbage", []byte{0xff, 0xff}},
		{"empty", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := parseCOSEKey(tt.in); !errors.Is(err, errCOSEKey) {
				t.Errorf("err = %v, want errCOSEKey", err)
			}
		})
	}
}
