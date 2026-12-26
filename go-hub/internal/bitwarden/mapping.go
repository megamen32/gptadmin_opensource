package bitwarden

import (
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// Mapping from a Bitwarden login to a GPT Admin secret. The name has to be a
// valid mark label of the hub: it starts with a letter or digit, holds only
// ASCII letters, digits, '.', '_' and '-', and is at most 64 bytes long.

const (
	externalPrefix   = "bitwarden:"
	maxNameBytes     = 64
	maxScopeEntries  = 16
	fallbackName     = "login"
	hiddenLabel      = "hidden"
	idTagLen         = 6
	maxTagIDBytes    = 32 // a whole item id without its dashes
	matchRegex       = 4
	matchNever       = 5
	schemeAndroidApp = "androidapp"
	schemeIOSApp     = "iosapp"
)

// Secret is a Bitwarden login as a GPT Admin secret of the shared set.
type Secret struct {
	External string
	Name     string
	Scope    []string
	Account  string
	Value    string
}

// ToSecret maps one login. Names are not yet unique; see UniqueNames.
func ToSecret(l Login) Secret {
	return Secret{
		External: externalPrefix + l.ID,
		Name:     nameFor(l.Name, l.ID),
		Scope:    scopeFor(l.URIs),
		Account:  l.Username,
		Value:    l.Password,
	}
}

// nameFor is the cleaned title, or "login-" and a short id when nothing is left.
func nameFor(title, id string) string {
	name := cleanName(title)
	if name == "" || strings.EqualFold(name, hiddenLabel) {
		return fallbackName + "-" + idTag(id, 0)
	}
	return name
}

// cyrillic spells Russian letters in Latin, so a Russian title stays a name an
// agent can recognise and type.
var cyrillic = strings.NewReplacer(
	"а", "a", "б", "b", "в", "v", "г", "g", "д", "d", "е", "e", "ё", "e", "ж", "zh", "з", "z", "и", "i", "й", "y",
	"к", "k", "л", "l", "м", "m", "н", "n", "о", "o", "п", "p", "р", "r", "с", "s", "т", "t", "у", "u", "ф", "f",
	"х", "h", "ц", "ts", "ч", "ch", "ш", "sh", "щ", "sch", "ъ", "", "ы", "y", "ь", "", "э", "e", "ю", "yu", "я", "ya",
	"А", "A", "Б", "B", "В", "V", "Г", "G", "Д", "D", "Е", "E", "Ё", "E", "Ж", "Zh", "З", "Z", "И", "I", "Й", "Y",
	"К", "K", "Л", "L", "М", "M", "Н", "N", "О", "O", "П", "P", "Р", "R", "С", "S", "Т", "T", "У", "U", "Ф", "F",
	"Х", "H", "Ц", "Ts", "Ч", "Ch", "Ш", "Sh", "Щ", "Sch", "Ъ", "", "Ы", "Y", "Ь", "", "Э", "E", "Ю", "Yu", "Я", "Ya",
)

// cleanName spells Russian letters in Latin and keeps ASCII letters, digits, '.', '_' and '-'. Any other run of
// characters becomes one '-'. The result is trimmed of separators and cut to
// maxNameBytes. Only ASCII is kept, so a cut never splits a character.
func cleanName(title string) string {
	title = cyrillic.Replace(title)
	out := make([]byte, 0, len(title))
	pending := false
	for i := 0; i < len(title); i++ {
		c := title[i]
		switch {
		case isLabelByte(c) && c != '-':
			if pending && len(out) > 0 && out[len(out)-1] != '-' {
				out = append(out, '-')
			}
			pending = false
			out = append(out, c)
		default:
			pending = true
		}
	}
	return trimSeparators(truncate(trimSeparators(string(out)), maxNameBytes))
}

func isLabelByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
		c == '.' || c == '_' || c == '-'
}

func trimSeparators(s string) string { return strings.Trim(s, "-_.") }

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// idTag is the n-th choice of a short tag for an item: ever more characters of
// its id, letters and digits only, and then the whole id with a number.
func idTag(id string, n int) string {
	var b strings.Builder
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			b.WriteByte(c)
		}
	}
	all := truncate(b.String(), maxTagIDBytes)
	if all == "" {
		all = "item"
	}
	longest := max(len(all)-idTagLen, 0)
	if n <= longest {
		return truncate(all, idTagLen+n)
	}
	return all + "-" + strconv.Itoa(n-longest+1)
}

// scopeFor returns the hosts of the usable addresses, lower case, without
// "www." and without ports (the hub keeps the host only). Regex and never
// addresses and app schemes are left out.
func scopeFor(uris []URI) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, u := range uris {
		if u.Match != nil && (*u.Match == matchRegex || *u.Match == matchNever) {
			continue
		}
		host := hostOf(u.URI)
		if host == "" || seen[host] {
			continue
		}
		seen[host] = true
		out = append(out, host)
		if len(out) == maxScopeEntries {
			break
		}
	}
	return out
}

// hostOf returns the host of an address, or "" when there is none or the
// scheme is an app scheme. An address without a scheme is taken as https.
func hostOf(address string) string {
	raw := strings.ToLower(strings.TrimSpace(address))
	if scheme, _, found := strings.Cut(raw, "://"); found {
		if scheme == schemeAndroidApp || scheme == schemeIOSApp {
			return ""
		}
	} else {
		raw = "https://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(parsed.Hostname(), "www.")
}

// UniqueNames gives every secret whose name is shared with another secret of
// the set, or with a name in taken, the suffix "-" and a short piece of its id,
// long enough that no other secret has the result. taken holds the names of the
// other GPT Admin secrets, not this set's own copies. The result does not depend
// on the order of the input. Input order is kept.
func UniqueNames(secrets []Secret, taken []string) []Secret {
	count := map[string]int{}
	for _, s := range secrets {
		count[strings.ToLower(s.Name)]++
	}
	for _, t := range taken {
		count[strings.ToLower(t)]++
	}
	used := make(map[string]bool, len(count))
	for name := range count {
		used[name] = true
	}
	out := make([]Secret, len(secrets))
	clashing := []int{}
	for i, s := range secrets {
		s.Scope = append([]string{}, s.Scope...)
		out[i] = s
		if count[strings.ToLower(s.Name)] > 1 {
			clashing = append(clashing, i)
		}
	}
	sort.Slice(clashing, func(i, j int) bool { return out[clashing[i]].External < out[clashing[j]].External })
	for _, i := range clashing {
		out[i].Name = freeName(out[i].Name, strings.TrimPrefix(out[i].External, externalPrefix), used)
		used[strings.ToLower(out[i].Name)] = true
	}
	return out
}

// freeName is the first tagged form of name that is not used yet. used holds
// lower-case names.
func freeName(name, id string, used map[string]bool) string {
	for n := 0; ; n++ {
		if tagged := withTag(name, idTag(id, n)); !used[strings.ToLower(tagged)] {
			return tagged
		}
	}
}

// withTag appends "-" and the tag, shortening the name to keep the label within its limit.
func withTag(name, tag string) string {
	suffix := "-" + tag
	return trimSeparators(truncate(name, maxNameBytes-len(suffix))) + suffix
}
