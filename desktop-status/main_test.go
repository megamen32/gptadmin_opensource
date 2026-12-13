package main

import (
	"testing"
	"time"
)

func TestRefreshSchedule(t *testing.T) {
	for _, c := range []struct {
		elapsed, interval time.Duration
		linux             bool
		want              bool
	}{
		{0, 15 * time.Second, false, true}, {time.Second, 15 * time.Second, true, true},
		{time.Second, 15 * time.Second, false, false}, {15 * time.Second, 30 * time.Second, false, false},
		{30 * time.Second, 30 * time.Second, false, true}, {30 * time.Second, 0, false, false},
	} {
		if refreshDue(c.elapsed, c.interval, c.linux) != c.want {
			t.Errorf("%+v", c)
		}
	}
}
func TestNotificationChanges(t *testing.T) {
	for _, c := range []struct {
		prior, current  string
		available, want bool
	}{
		{"", "running", true, true}, {"running", "running", true, false},
		{"running", "disconnected", true, true}, {"running", "disconnected", false, false},
	} {
		if notifyChange(c.prior, c.current, c.available) != c.want {
			t.Errorf("%+v", c)
		}
	}
}

func TestStatus(t *testing.T) {
	for _, c := range []struct {
		role               string
		running, reachable bool
		want               string
	}{
		{"node", true, true, "Server + Client running"}, {"node", true, false, "Server + Client disconnected"},
		{"executor", false, true, "Client stopped"}, {"executor", true, false, "Client running · Server disconnected"},
		{"executor", true, true, "Client running · Server reachable"},
	} {
		if got := label(c.role, c.running, c.reachable); got != c.want {
			t.Errorf("%+v: %s", c, got)
		}
	}
}
func TestVisibility(t *testing.T) {
	for _, c := range []struct {
		prior, action string
		want          bool
	}{{"", "run", false}, {"0", "run", false}, {"1", "run", true}, {"1", "hide", false}, {"0", "show", true}, {"broken", "run", false}} {
		if visible(c.prior, c.action) != c.want {
			t.Errorf("%+v", c)
		}
	}
}
