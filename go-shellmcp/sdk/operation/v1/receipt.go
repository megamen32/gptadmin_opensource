package operation

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/megamen32/gptadmin/go-shellmcp/operationwire"
)

const ReceiptPrefix = "gptadmin://native-operation/v1/"

// ReceiptURI names a read, never an executable original or an access token.
// The Hub reconstructs this commitment from the authenticated signed command.
func (r Ref) ReceiptURI() string {
	seq := strconv.FormatUint(r.Sequence, 10)
	data, _ := json.Marshal([]string{ReceiptPrefix, r.Domain, hex.EncodeToString(r.Author[:]), r.Executor, r.ID, r.CommandHash, seq})
	digest := sha256.Sum256(data)
	return ReceiptPrefix + r.ID + "/" + seq + "/" + hex.EncodeToString(digest[:])
}

// ReceiptLookup extracts routing hints only. A match requires the entire URI.
func ReceiptLookup(uri string) (id, sequence string, ok bool) {
	path, prefix := strings.CutPrefix(uri, ReceiptPrefix)
	id, rest, first := strings.Cut(path, "/")
	sequence, digest, second := strings.Cut(rest, "/")
	if !prefix || !first || !second || len(id) != 32 || !operationwire.Digest(digest) {
		return "", "", false
	}
	_, valid := operationwire.Sequence(sequence)
	raw, err := hex.DecodeString(id)
	return id, sequence, valid && err == nil && hex.EncodeToString(raw) == id && id != "00000000000000000000000000000000"
}
