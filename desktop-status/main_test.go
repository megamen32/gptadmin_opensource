package main

import "testing"

func TestStatus(t *testing.T) {
	for _, c := range []struct {
		role               string
		running, reachable bool
		want               string
	}{
		{"node", true, true, "Node running"}, {"node", true, false, "Node disconnected"},
		{"executor", false, true, "Executor stopped"}, {"executor", true, false, "Executor running · hub disconnected"},
		{"executor", true, true, "Executor running · hub reachable"},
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
