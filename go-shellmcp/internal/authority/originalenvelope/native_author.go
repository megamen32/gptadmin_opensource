package originalenvelope

import (
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
	"github.com/zeebo/blake3"
)

// NativeCommandHash identifies literal argv independent of delivery and grant.
func NativeCommandHash(domain, executor string, subject PublicKey, argv []string) ([32]byte, error) {
	if !validAtom(domain) || !validAtom(executor) || len(argv) == 0 || len(argv) > 256 || strings.TrimSpace(argv[0]) == "" {
		return [32]byte{}, ErrDenied
	}
	remaining := operationwire.OriginalCommandMaxBytes
	for _, arg := range argv {
		if len(arg) > remaining || !utf8.ValidString(arg) || strings.ContainsRune(arg, 0) {
			return [32]byte{}, ErrDenied
		}
		remaining -= len(arg)
	}
	return blake3.Sum256(nativeJSON(nativeCommandRecord(domain, executor, subject, argv))), nil
}

func nativeCommandRecord(domain, executor string, subject PublicKey, argv []string) nativeRecord {
	return nativeRecord{Type: "bza/native-command-v1", Profile: "native-shell-argv/jcs-1",
		Domain: domain, Executor: executor, Subject: hex.EncodeToString(subject[:]),
		Tool: "shell_exec", Action: "literal_argv", Args: nativeArguments{Argv: argv}}
}

// SignNative uses the same closed canonical frames as DecodeNative. A signature
// proves authorship only; the receiver still needs independently installed rights.
func SignNative(signer crypto.Signer, domain, executor string, subject PublicKey, argv []string, id [16]byte, sequence uint64) ([]byte, error) {
	return SignNativeWithRights(signer, domain, executor, subject, argv, id, sequence, nil)
}

func SignNativeWithRights(signer crypto.Signer, domain, executor string, subject PublicKey, argv []string, id [16]byte, sequence uint64, carry *NativeRightsCarry) ([]byte, error) {
	hash, err := NativeCommandHash(domain, executor, subject, argv)
	if err != nil || signer == nil || id == ([16]byte{}) || sequence == 0 {
		return nil, ErrDenied
	}
	r := nativeCommandRecord(domain, executor, subject, argv)
	r.Rights = carry
	r.Type, r.ID, r.Sequence, r.Hash = "bza/native-op-v1", hex.EncodeToString(id[:]), strconv.FormatUint(sequence, 10), hex.EncodeToString(hash[:])
	raw := nativeJSON(r)
	sig, err := signer.Sign(rand.Reader, raw, crypto.Hash(0))
	if err != nil {
		return nil, err
	}
	if len(sig) != ed25519.SignatureSize {
		return nil, ErrDenied
	}
	b64 := base64.StdEncoding
	original := nativeJSON(struct {
		Operation string `json:"operation_b64"`
		Signature string `json:"signature_b64"`
	}{b64.EncodeToString(raw), b64.EncodeToString(sig)})
	if _, err := DecodeNative(original); err != nil {
		return nil, err
	}
	return original, nil
}
