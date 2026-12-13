package hub

import (
	"crypto/ecdh"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"
)

type pushDevice struct {
	Kind         string               `json:"kind"`
	Subscription webpush.Subscription `json:"subscription"`
}
type pushState struct {
	Private, Public, Mode string
	Devices               map[string]pushDevice
}

type inboxPush struct {
	mu      sync.Mutex
	sending sync.Mutex
}

func validPushSubscription(sub webpush.Subscription) bool {
	u, err := url.Parse(sub.Endpoint)
	if err != nil || len(sub.Endpoint) > 4096 || u.Scheme != "https" || u.User != nil || u.Fragment != "" || u.Path == "" {
		return false
	}
	switch u.Host {
	case "fcm.googleapis.com", "web.push.apple.com", "updates.push.services.mozilla.com":
	default:
		return false
	}
	decode := base64.RawURLEncoding.DecodeString
	auth, err := decode(sub.Keys.Auth)
	if err != nil || len(auth) != 16 {
		return false
	}
	public, err := decode(sub.Keys.P256dh)
	if err != nil {
		return false
	}
	_, err = ecdh.P256().NewPublicKey(public)
	return err == nil
}

func pushRecipients(state pushState) []webpush.Subscription {
	var recipients []webpush.Subscription
	for _, device := range state.Devices {
		if (device.Kind == "phone" || device.Kind == "mac") && (state.Mode == "all" || state.Mode == device.Kind) && validPushSubscription(device.Subscription) {
			recipients = append(recipients, device.Subscription)
		}
	}
	return recipients
}

func sendInboxPush(state pushState, origin string, client webpush.HTTPClient) error {
	var failed bool
	for _, sub := range pushRecipients(state) {
		resp, err := webpush.SendNotification([]byte("refresh"), &sub, &webpush.Options{Subscriber: origin, HTTPClient: client, VAPIDPublicKey: state.Public, VAPIDPrivateKey: state.Private, TTL: 120, Topic: "approvals"})
		if err != nil {
			failed = true
			continue
		}
		resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			failed = true
		}
	}
	if failed {
		return errors.New("one or more approval notifications failed")
	}
	return nil
}

func (s *Server) pushPath() string {
	return filepath.Join(s.cfg.ConfigDir, "approval-push", "subscriptions.json")
}

func (s *Server) loadPush() (pushState, error) {
	var state pushState
	if s.cfg.ConfigDir == "" {
		return state, errors.New("no configuration directory")
	}
	data, err := os.ReadFile(s.pushPath())
	if err != nil {
		return state, err
	}
	if err = json.Unmarshal(data, &state); err != nil || len(state.Devices) > 32 || state.Devices == nil || state.Private == "" || state.Public == "" {
		return pushState{}, errors.New("invalid delivery state")
	}
	return state, nil
}

func (s *Server) notifyInbox() {
	// One generic wake-up covers the entire inbox. Never queue work on the caller.
	if !s.push.sending.TryLock() {
		return
	}
	go func() {
		defer s.push.sending.Unlock()
		s.push.mu.Lock()
		state, err := s.loadPush()
		s.push.mu.Unlock()
		if err != nil {
			return
		}
		client := &http.Client{Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		if err := sendInboxPush(state, s.cfg.PublicOrigin, client); err != nil {
			log.Print(err)
		}
	}()
}

type pushChange struct {
	Op   string `json:"op"`
	Mode string `json:"mode"`
	pushDevice
}

func changePush(state pushState, change pushChange) (pushState, bool) {
	switch change.Op {
	case "settings":
		return state, true
	case "mode":
		switch change.Mode {
		case "phone", "mac", "all", "mute":
			state.Mode = change.Mode
			return state, true
		}
	case "subscribe", "remove":
		if !validPushSubscription(change.Subscription) {
			return state, false
		}
		key := sha256Hex([]byte(change.Subscription.Endpoint))
		devices := make(map[string]pushDevice, len(state.Devices))
		for id, d := range state.Devices {
			if id != key {
				devices[id] = d
			}
		}
		if change.Op == "subscribe" {
			if len(devices) >= 32 || change.Kind != "phone" && change.Kind != "mac" {
				return state, false
			}
			devices[key] = change.pushDevice
		}
		state.Devices = devices
		return state, true
	}
	return state, false
}

func (s *Server) pushSettings(w http.ResponseWriter, r *http.Request) {
	var change pushChange
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if readJSON(r, &change) != nil {
		http.Error(w, "invalid settings", 400)
		return
	}
	s.push.mu.Lock()
	defer s.push.mu.Unlock()
	state, err := s.loadPush()
	fresh := errors.Is(err, os.ErrNotExist)
	if fresh {
		state.Mode = "mute"
		state.Devices = map[string]pushDevice{}
		state.Private, state.Public, err = webpush.GenerateVAPIDKeys()
	}
	if err != nil {
		http.Error(w, "push unavailable", 503)
		return
	}
	next, ok := changePush(state, change)
	if !ok {
		http.Error(w, "unsupported subscription or mode", 400)
		return
	}
	if fresh || change.Op != "settings" {
		data, err := json.Marshal(next)
		if err != nil || writeSecretFileAtomic(s.pushPath(), data) != nil {
			http.Error(w, "cannot save push settings", 503)
			return
		}
	}
	writeJSON(w, 200, map[string]any{"public": next.Public, "mode": next.Mode, "count": len(next.Devices)})
}
