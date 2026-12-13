// Optional session UI. It has no service control or access to service credentials.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/gofrs/flock"
)

type installation struct {
	ID   string `json:"install_id"`
	Role string `json:"role"`
	Hub  string `json:"hub_url"`
}

func label(role string, running, reachable bool) string {
	if role == "node" {
		if reachable {
			return "Server + Client running"
		}
		return "Server + Client disconnected"
	}
	if !running {
		return "Client stopped"
	}
	if !reachable {
		return "Client running · Server disconnected"
	}
	return "Client running · Server reachable"
}
func visible(prior, action string) bool { return action == "show" || (action == "run" && prior == "1") }

func refreshDue(elapsed, interval time.Duration, linux bool) bool {
	return interval > 0 && (elapsed%interval == 0 || (linux && elapsed == time.Second))
}

func notifyChange(prior, current string, available bool) bool {
	return available && prior != current
}

func (i installation) status() string {
	running := i.Role == "node" || executorRunning()
	if !running {
		return label(i.Role, false, false)
	}
	client := http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get(strings.TrimRight(i.Hub, "/") + "/healthz")
	var health struct {
		OK bool `json:"ok"`
	}
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode == 200 {
			err = json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&health)
		}
	}
	return label(i.Role, running, err == nil && health.OK)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run() error {
	action := "run"
	if len(os.Args) > 1 {
		action = os.Args[1]
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	receipt := filepath.Join(filepath.Dir(exe), "install-result.json")
	b, err := os.ReadFile(receipt)
	if err != nil {
		return err
	}
	var i installation
	if json.Unmarshal(b, &i) != nil || !regexp.MustCompile(`^[a-z0-9-]{1,48}$`).MatchString(i.ID) || (i.Role != "node" && i.Role != "executor") {
		return errors.New("invalid BezHands installation")
	}
	u, err := url.Parse(i.Hub)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("invalid hub address")
	}
	if action == "status" {
		fmt.Println(i.status())
		return nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	dir = filepath.Join(dir, "GPTAdmin", "status", i.ID)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	pref := filepath.Join(dir, "visible")
	read := func() string { data, _ := os.ReadFile(pref); return string(data) }
	set := func(on bool) error {
		value := "0"
		if on {
			value = "1"
		}
		if read() != value {
			if err := os.WriteFile(pref, []byte(value), 0600); err != nil {
				return err
			}
		}
		return autostart(i.ID, exe, on)
	}
	prior := read()
	switch action {
	case "show", "hide":
		if err := set(visible(prior, action)); err != nil {
			return err
		}
	case "run":
	default:
		return errors.New("usage: gptadmin-status show|hide|run|status")
	}
	if !visible(prior, action) {
		return nil
	}
	lock := flock.New(filepath.Join(dir, "session.lock"))
	ok, err := lock.TryLock()
	if err != nil || !ok {
		return err
	}
	defer lock.Unlock()
	active := func() bool {
		_, err := os.Stat(receipt)
		_, paused := os.Stat(filepath.Join(filepath.Dir(exe), "status.pause"))
		return err == nil && os.IsNotExist(paused) && read() == "1"
	}
	if !active() {
		return nil
	}
	return display(i.status, active, func() error { return set(false) })
}
