package hub

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"testing"

	webpush "github.com/SherClockHolmes/webpush-go"
)

type localPushSink struct {
	hosts []string
	body  []byte
}

func (f *localPushSink) Do(r *http.Request) (*http.Response, error) {
	f.hosts = append(f.hosts, r.URL.Hostname())
	body, err := io.ReadAll(r.Body)
	f.body = body
	if r.Header.Get("Content-Encoding") != "aes128gcm" || !strings.HasPrefix(r.Header.Get("Authorization"), "vapid ") {
		return nil, io.ErrUnexpectedEOF
	}
	return &http.Response{StatusCode: 201, Body: http.NoBody}, err
}

func TestInboxPushDelivery(t *testing.T) {
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encode := base64.RawURLEncoding.EncodeToString
	keys := webpush.Keys{P256dh: encode(key.PublicKey().Bytes()), Auth: encode(make([]byte, 16))}
	phone := webpush.Subscription{Endpoint: "https://fcm.googleapis.com/fake", Keys: keys}
	mac := webpush.Subscription{Endpoint: "https://web.push.apple.com/fake", Keys: keys}
	private, public, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		t.Fatal(err)
	}
	state := pushState{Private: private, Public: public, Devices: map[string]pushDevice{"phone": {"phone", phone}, "mac": {"mac", mac}}}
	for mode, want := range map[string]int{"phone": 1, "mac": 1, "all": 2, "mute": 0, "bad": 0} {
		state.Mode = mode
		sink := &localPushSink{}
		if err := sendInboxPush(state, "https://hub.example", sink); err != nil {
			t.Fatal(err)
		}
		if len(sink.hosts) != want || mode == "phone" && sink.hosts[0] != "fcm.googleapis.com" || mode == "mac" && sink.hosts[0] != "web.push.apple.com" {
			t.Fatalf("%s: %v", mode, sink.hosts)
		}
		if want > 0 && len(sink.body) < 100 {
			t.Fatal("empty encrypted message")
		}
	}
	for _, endpoint := range []string{"http://fcm.googleapis.com/", "https://127.0.0.1/", "https://fcm.googleapis.com.evil.example/", "https://web.push.apple.com@localhost/"} {
		phone.Endpoint = endpoint
		if validPushSubscription(phone) {
			t.Fatal(endpoint)
		}
	}
}
