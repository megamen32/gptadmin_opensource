package hub

import (
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/hpke"
	"crypto/sha256"
	"encoding/json"
)

// Derive a distinct recipient per job from the issuer's persistent vault key.
// The executor can retry across a Hub restart without a new secret exchange.
func (s *Server) receiptOutputKey(id string) (*ecdh.PrivateKey, error) {
	if s.secretStoreErr != nil || s.secretStore == nil || len(s.secretStore.key) != secretKeySize || id == "" {
		return nil, errOutputUnavailable
	}
	mac := hmac.New(sha256.New, s.secretStore.key)
	mac.Write([]byte("gptadmin/receipt-output/v1\x00" + id))
	return ecdh.X25519().NewPrivateKey(mac.Sum(nil))
}

// Called only after checking owner, executor and terminal state. Match complete
// streams against the current vault and the original single-use job bindings.
func (s *Server) openReceiptOutput(id string, ciphertext []byte, attached []string, transient map[string][]byte) (any, error) {
	key, err := s.receiptOutputKey(id)
	if err != nil {
		return nil, err
	}
	pk, err := hpke.NewDHKEMPrivateKey(key)
	if err != nil {
		return nil, errOutputUnavailable
	}
	plain, err := hpke.Open(pk, hpke.HKDFSHA256(), hpke.AES256GCM(), []byte(id), ciphertext)
	if err != nil {
		return nil, errOutputUnavailable
	}
	defer clear(plain)
	var output map[string]any
	if json.Unmarshal(plain, &output) != nil || output == nil {
		return nil, errOutputUnavailable
	}
	mask, err := s.buildOutputMask(false, true, false, attached, nil)
	if err != nil {
		return nil, err
	}
	streams := mapValue(output["protected_streams"])
	delete(output, "protected_streams")
	result := mask.walk(output).(map[string]any)
	if len(streams) != 0 && len(attached) == 0 {
		if transient == nil {
			s.retainProtectedStreamsLocked(id, streams, result, mask)
		} else {
			// Only legacy receipts use the issuer store. A Client stream is
			// masked again on each read and lives for this response only.
			mask.internal = false
			for _, stream := range []string{"stdout", "stderr"} {
				if data := maskedStream(streams, result, stream, mask); data != nil {
					transient[stream] = data
					result["_spilled"], result[stream+"_path"] = true, protectedOutputPrefix+sha256Hex([]byte(id+":"+stream))
				}
			}
		}
	}
	return result, nil
}
