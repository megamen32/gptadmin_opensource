package hub

import (
	"strings"
	"testing"
)

func shortSecretMask(t *testing.T) *outputMask {
	t.Helper()
	m := &outputMask{patterns: map[byte][]outputPattern{}}
	for _, value := range []string{"1", "43", "correct-horse-battery"} {
		if err := m.addLiteral(value, "<R>"); err != nil {
			t.Fatal(err)
		}
	}
	return m
}

// A stored value of one or two characters used to be replaced inside every
// number, which corrupted task ids and timestamps the client needs to read.
func TestShortSecretNeverCorruptsIdentifiersOrNumbers(t *testing.T) {
	m := shortSecretMask(t)
	for _, input := range []string{
		"ot1.ZjQzMzkyOTk0.t1_1797522704_510d53f87a184740cf208ea53d39aa29",
		"2026-12-08T04:25:43.574841593Z",
		"mcp.tasks.wait({\"taskId\":\"ot1.abc.t1_1797143_9\"})",
		"build 1260, uptime 14:35:43",
	} {
		if got := m.text(input); got != input {
			t.Fatalf("identifier or number corrupted: %q -> %q", input, got)
		}
	}
}

func TestShortSecretStillMaskedWhenStandalone(t *testing.T) {
	m := shortSecretMask(t)
	for input, want := range map[string]string{
		"pin is 1":                      "pin is <R>",
		"pin=43,ok":                     "pin=<R>,ok",
		`{"pin":"43"}`:                  `{"pin":"<R>"}`,
		"a 1 b 43 c":                    "a <R> b <R> c",
		"line\n1\nline":                 "line\n<R>\nline",
		"use correct-horse-battery now": "use <R> now",
		"x_correct-horse-battery_y":     "x_<R>_y",
	} {
		if got := m.text(input); got != want {
			t.Fatalf("%q -> %q, want %q", input, got, want)
		}
	}
}

func TestShortSecretStreamHoldsBackUntilBoundaryIsKnown(t *testing.T) {
	m := shortSecretMask(t)
	for _, tc := range []struct{ input, want string }{{"pin is 1", "pin is <R>"}, {"id 1797 end", "id 1797 end"}, {"43", "<R>"}} {
		for i := 0; i <= len(tc.input); i++ {
			a, n := m.chunk(tc.input[:i], false)
			b, _ := m.chunk(tc.input[n:], true)
			if a+b != tc.want {
				t.Fatalf("split %d of %q: %q + %q", i, tc.input, a, b)
			}
		}
	}
}

func TestServiceIdentifierFieldsAreNotMasked(t *testing.T) {
	m := &outputMask{patterns: map[byte][]outputPattern{}}
	if err := m.addLiteral("1797522704", "<R>"); err != nil { // long numeric secret still matches elsewhere
		t.Fatal(err)
	}
	id := "ot1.ZjQz.t1_1797522704_510d"
	out := m.walk(map[string]any{"taskId": id, "job_id": id, "note": "secret 1797522704"})
	got := out.(map[string]any)
	if got["taskId"] != id || got["job_id"] != id {
		t.Fatalf("service ids were rewritten: %v", got)
	}
	if !strings.Contains(got["note"].(string), "<R>") {
		t.Fatalf("a real secret in free text must still be masked: %v", got)
	}
}

func TestJobAttachedShortSecretStaysStrict(t *testing.T) {
	m := &outputMask{patterns: map[byte][]outputPattern{}}
	if err := m.addStrictLiteral("4271", "<R>"); err != nil {
		t.Fatal(err)
	}
	if got := m.text("user4271pass id1_4271"); got != "user<R>pass id1_<R>" {
		t.Fatalf("attached secret must be masked everywhere: %q", got)
	}
}
