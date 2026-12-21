package transport

import (
	"crypto/ecdh"
	"crypto/hpke"
	"encoding/hex"
)

// Recipient is pinned by the leasing Hub, never learned from the transport.
type Recipient struct{ key hpke.PublicKey }

// Opener belongs only to the executor. HPKE base mode requires the ingress
// to authenticate the sending Hub independently before opening the frame.
type Opener struct{ key hpke.PrivateKey }

func ParseRecipient(pin string) (Recipient, error) {
	var raw [32]byte
	if len(pin) != 64 {
		return Recipient{}, ErrRoute
	}
	if _, err := hex.Decode(raw[:], []byte(pin)); err != nil || raw == [32]byte{} || hex.EncodeToString(raw[:]) != pin {
		return Recipient{}, ErrRoute
	}
	key, err := hpke.DHKEM(ecdh.X25519()).NewPublicKey(raw[:])
	if err != nil {
		return Recipient{}, ErrRoute
	}
	return Recipient{key}, nil
}

func NewOpener(raw [32]byte) (Opener, error) {
	if raw == [32]byte{} {
		return Opener{}, ErrRoute
	}
	key, err := hpke.DHKEM(ecdh.X25519()).NewPrivateKey(raw[:])
	if err != nil {
		return Opener{}, ErrRoute
	}
	return Opener{key}, nil
}

func offerInfo(executor string) []byte {
	return []byte(Service + "\x00leased-offer-hpke-v1\x00" + executor)
}

func (r Recipient) seal(executor string, offer []byte) (Frame, error) {
	if r.key == nil {
		return Frame{}, ErrRoute
	}
	sealed, err := hpke.Seal(r.key, hpke.HKDFSHA256(), hpke.AES256GCM(), offerInfo(executor), offer)
	if err != nil {
		return Frame{}, ErrRoute
	}
	return Frame{Executor: executor, SealedOffer: sealed}, nil
}

func (o Opener) Open(executor string, frame Frame) ([]byte, error) {
	if o.key == nil || executor == "" || frame.Executor != executor || frame.Probe != "" || len(frame.SealedOffer) == 0 {
		return nil, ErrRoute
	}
	offer, err := hpke.Open(o.key, hpke.HKDFSHA256(), hpke.AES256GCM(), offerInfo(executor), frame.SealedOffer)
	if err != nil || !validOffer(offer) {
		return nil, ErrRoute
	}
	return offer, nil
}
