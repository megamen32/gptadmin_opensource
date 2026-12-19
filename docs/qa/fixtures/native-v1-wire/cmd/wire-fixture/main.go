// Standalone QA only. No queue, runtime registration or trust acquisition.
package main

import (
	"bufio"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"unicode/utf8"

	qa "github.com/megamen32/gptadmin/qatests/nativev1wire"
)

type request struct {
	Mode      string
	Body      []byte
	Signature []byte
	Pinned    []byte
	Seed      []byte
	Principal string
}

func verify(req request) (map[string]any, bool) {
	if req.Principal != "qa-principal" || len(req.Pinned) != 32 {
		return nil, false
	}
	var subject [32]byte
	copy(subject[:], req.Pinned)
	var id [16]byte
	value, _ := hex.DecodeString("01112233445566778899aabbccddeeff")
	copy(id[:], value)
	args := []byte(`{"argv":["printf","%s","v06 <& café\n🌍"]}`)
	expected := qa.TrustedExpected{Subject: subject, Domain: "domain-fixture", Executor: "executor-fixture", ID: id, Sequence: 9007199254740993, CanonicalArgs: args}
	var result qa.VerifiedNativeV1
	var err error
	if req.Mode == "verify_outer" {
		result, err = qa.VerifyOuterEnvelope(req.Body, expected)
	} else {
		result, err = qa.VerifySignedRecord(req.Body, req.Signature, expected)
	}
	if err != nil {
		return nil, false
	}
	return map[string]any{"argv": result.Argv(), "canonical_args": base64.StdEncoding.EncodeToString(result.CanonicalArgs())}, true
}

func main() {
	s := bufio.NewScanner(os.Stdin)
	s.Buffer(make([]byte, 1024), 65536)
	e := json.NewEncoder(os.Stdout)
	for s.Scan() {
		var req request
		if json.Unmarshal(s.Bytes(), &req) != nil {
			panic("invalid test harness request")
		}
		switch req.Mode {
		case "hash":
			_ = e.Encode(qa.FixtureCommandDigest(req.Body))
		case "canonical":
			_ = e.Encode(qa.FixtureCanonicalRecord(req.Body))
		case "sign":
			if len(req.Seed) != 32 || !utf8.Valid(req.Body) {
				panic("fixture input rejected")
			}
			_ = e.Encode(ed25519.Sign(ed25519.NewKeyFromSeed(req.Seed), req.Body))
		case "verify", "verify_outer":
			result, ok := verify(req)
			_ = e.Encode(map[string]any{"valid": ok, "result": result})
		default:
			panic("unknown fixture mode")
		}
	}
	if s.Err() != nil {
		panic(fmt.Sprint(s.Err()))
	}
}
