package hub

import (
	"testing"
)

// Here-document delimiters are words: quotes and backslashes are removed
// before the closing line is compared, as bash does.
func TestHeredocStartDelimiterWords(t *testing.T) {
	cases := []struct {
		name  string
		src   string
		delim string
		strip bool
	}{
		{"plain", "<<EOF\n", "EOF", false},
		{"backslash", "<<\\EOF\n", "EOF", false},
		{"backslash inside", "<<E\\OF\n", "EOF", false},
		{"single quoted", "<<'EOF'\n", "EOF", false},
		{"double quoted", "<<\"EOF\"\n", "EOF", false},
		{"partly quoted", "<<E\"O\"F\n", "EOF", false},
		{"quoted with space", "<<\"EO F\"\n", "EO F", false},
		{"strip tabs", "<<-\\EOF\n", "EOF", true},
		{"strip tabs quoted", "<<-'EOF'\n", "EOF", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, h, ok := heredocStart(tc.src, 0)
			if !ok {
				t.Fatalf("heredocStart(%q) did not parse", tc.src)
			}
			if h.delim != tc.delim || h.strip != tc.strip {
				t.Fatalf("heredocStart(%q) = delim %q strip %v, want %q %v", tc.src, h.delim, h.strip, tc.delim, tc.strip)
			}
		})
	}
}

// A mark after the closing line of a here-document is an ordinary mark again,
// and real bash prints its value after the here-document body.
func TestShellMarkRewriteAfterHeredocWithEscapedDelimiter(t *testing.T) {
	const value = "fixture-after-heredoc"
	cases := []struct {
		name   string
		script string
	}{
		{"backslash", "cat <<\\EOF\nbody\nEOF\nprintf '%s' <secret:router>"},
		{"quoted parts", "cat <<E\"O\"F\nbody\nEOF\nprintf '%s' <secret:router>"},
		{"strip tabs", "cat <<-\\EOF\n\tbody\n\tEOF\nprintf '%s' <secret:router>"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := runMarkScriptThroughBash(t, tc.script, "router", value)
			if want := "body\n" + value; got != want {
				t.Fatalf("stdout = %q, want %q", got, want)
			}
		})
	}
}
