package bitwarden

import (
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// hubLabel is the mark label rule of the hub (go-hub/internal/hub, markLabelPattern).
var hubLabel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

const sampleID = "3fa85f64-5717-4562-b3fc-2c963f66afa6"

func TestCleanNameTable(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"Mail", "Mail"},
		{"  Mail  ", "Mail"},
		{"Mail Login", "Mail-Login"},
		{"Mail -- Login", "Mail-Login"},
		{"a..b__c", "a..b__c"},
		{"x.y-z_w", "x.y-z_w"},
		{"--leading and trailing--", "leading-and-trailing"},
		{"Почта", "Pochta"},
		{"Щётка, ёж и объём", "Schetka-ezh-i-obem"},
		{"Ящик ЮЛА", "Yaschik-YuLA"},
		{"日本", ""},
		{"Пароль (main) 2", "Parol-main-2"},
		{"💥boom", "boom"},
		{"!!!", ""},
		{"", ""},
		{strings.Repeat("a", 64), strings.Repeat("a", 64)},
		{strings.Repeat("a", 70), strings.Repeat("a", 64)},
		{strings.Repeat("a", 63) + " b", strings.Repeat("a", 63)},
		{"a.", "a"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got := cleanName(tt.in)
			if got != tt.want {
				t.Errorf("cleanName(%q) = %q, want %q", tt.in, got, tt.want)
			}
			if got != "" && !hubLabel.MatchString(got) && got != "hidden" {
				t.Errorf("cleanName(%q) = %q is not a hub label", tt.in, got)
			}
		})
	}
}

func TestNameForTable(t *testing.T) {
	tests := []struct {
		title, id, want string
	}{
		{"Router admin", sampleID, "Router-admin"},
		{"", sampleID, "login-3fa85f"},
		{"Пароль", sampleID, "Parol"},
		{"日本", sampleID, "login-3fa85f"},
		{"hidden", sampleID, "login-3fa85f"},
		{"Hidden", sampleID, "login-3fa85f"},
		{"", "", "login-item"},
		{"", "--", "login-item"},
	}
	for _, tt := range tests {
		t.Run(tt.title+"/"+tt.id, func(t *testing.T) {
			if got := nameFor(tt.title, tt.id); got != tt.want {
				t.Errorf("nameFor = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestIDTagTable(t *testing.T) {
	tests := []struct{ id, want string }{
		{sampleID, "3fa85f"},
		{"ab", "ab"},
		{"-_-", "item"},
		{"", "item"},
		{"1234567890", "123456"},
	}
	for _, tt := range tests {
		if got := idTag(tt.id, 0); got != tt.want {
			t.Errorf("idTag(%q) = %q, want %q", tt.id, got, tt.want)
		}
	}
}

func intp(n int) *int { return &n }

func TestHostOfTable(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"https://Mail.Example.test/login", "mail.example.test"},
		{"https://www.example.test:8443/x", "example.test"},
		{"example.test/login", "example.test"},
		{"example.test:8080", "example.test"},
		{"  HTTP://Example.Test  ", "example.test"},
		{"androidapp://com.example.app", ""},
		{"iosapp://id123", ""},
		{"ANDROIDAPP://com.example.app", ""},
		{"", ""},
		{"https://", ""},
		{"https://user:secret@host.example.test/", "host.example.test"},
	}
	for _, tt := range tests {
		if got := hostOf(tt.in); got != tt.want {
			t.Errorf("hostOf(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestScopeForTable(t *testing.T) {
	many := make([]URI, 0, 20)
	for i := 0; i < 20; i++ {
		many = append(many, URI{URI: "https://h" + string(rune('a'+i)) + ".example.test"})
	}
	tests := []struct {
		name string
		uris []URI
		want []string
	}{
		{"none", nil, []string{}},
		{"plain and dedup", []URI{{URI: "https://a.test"}, {URI: "a.test/x", Match: intp(0)}}, []string{"a.test"}},
		{"regex skipped", []URI{{URI: "https://r.test", Match: intp(4)}}, []string{}},
		{"never skipped", []URI{{URI: "https://n.test", Match: intp(5)}}, []string{}},
		{"starts-with kept", []URI{{URI: "https://s.test", Match: intp(2)}}, []string{"s.test"}},
		{"app schemes skipped", []URI{{URI: "androidapp://x"}, {URI: "iosapp://y"}}, []string{}},
		{"no scheme is a host", []URI{{URI: "bare.test"}}, []string{"bare.test"}},
		{"www removed", []URI{{URI: "https://www.w.test"}}, []string{"w.test"}},
		{"port dropped", []URI{{URI: "https://p.test:9443"}}, []string{"p.test"}},
		{"capped at 16", many, []string{"ha.example.test", "hb.example.test", "hc.example.test", "hd.example.test",
			"he.example.test", "hf.example.test", "hg.example.test", "hh.example.test", "hi.example.test",
			"hj.example.test", "hk.example.test", "hl.example.test", "hm.example.test", "hn.example.test",
			"ho.example.test", "hp.example.test"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := scopeFor(tt.uris); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("scopeFor = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestToSecret(t *testing.T) {
	got := ToSecret(Login{
		ID: sampleID, Name: "Mail Login", Username: "agent", Password: "pw",
		URIs: []URI{{URI: "https://mail.example.test"}},
	})
	want := Secret{
		External: "bitwarden:" + sampleID,
		Name:     "Mail-Login",
		Scope:    []string{"mail.example.test"},
		Account:  "agent",
		Value:    "pw",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ToSecret = %+v, want %+v", got, want)
	}
}

func TestUniqueNamesTable(t *testing.T) {
	id2 := "bbbbbbbb-0000-4000-8000-000000000002"
	mk := func(id, name string) Secret { return Secret{External: "bitwarden:" + id, Name: name} }
	tests := []struct {
		name  string
		in    []Secret
		taken []string
		want  map[string]string // external -> name
	}{
		{"no clash", []Secret{mk(sampleID, "Mail")}, nil, map[string]string{"bitwarden:" + sampleID: "Mail"}},
		{"clash inside the set", []Secret{mk(sampleID, "Mail"), mk(id2, "mail")},
			nil, map[string]string{"bitwarden:" + sampleID: "Mail-3fa85f", "bitwarden:" + id2: "mail-bbbbbb"}},
		{"clash with a taken name", []Secret{mk(sampleID, "Router")},
			[]string{"router"}, map[string]string{"bitwarden:" + sampleID: "Router-3fa85f"}},
		{"the suffixed name is taken too", []Secret{mk(sampleID, "Mail")},
			[]string{"Mail", "mail-3fa85f"}, map[string]string{"bitwarden:" + sampleID: "Mail-3fa85f6"}},
		{"another item has the suffixed name as its title", []Secret{mk(sampleID, "Mail"), mk(id2, "Mail-3FA85F")},
			[]string{"mail"}, map[string]string{"bitwarden:" + sampleID: "Mail-3fa85f6", "bitwarden:" + id2: "Mail-3FA85F"}},
		{"ids that begin alike", []Secret{mk("abcdef1", "Mail"), mk("abcdef2", "Mail")},
			nil, map[string]string{"bitwarden:abcdef1": "Mail-abcdef", "bitwarden:abcdef2": "Mail-abcdef2"}},
		{"the whole id is used up", []Secret{mk("abcdef", "Mail")},
			[]string{"Mail", "Mail-abcdef"}, map[string]string{"bitwarden:abcdef": "Mail-abcdef-2"}},
		{"long name is shortened to fit", []Secret{mk(sampleID, strings.Repeat("n", 64))},
			[]string{strings.Repeat("N", 64)}, map[string]string{"bitwarden:" + sampleID: strings.Repeat("n", 57) + "-3fa85f"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := UniqueNames(tt.in, tt.taken)
			names := map[string]string{}
			for _, s := range got {
				names[s.External] = s.Name
				if !hubLabel.MatchString(s.Name) {
					t.Errorf("name %q is not a hub label", s.Name)
				}
			}
			if !reflect.DeepEqual(names, tt.want) {
				t.Errorf("names = %v, want %v", names, tt.want)
			}
		})
	}
}

func TestUniqueNamesIsOrderIndependent(t *testing.T) {
	a := Secret{External: "bitwarden:" + sampleID, Name: "Mail"}
	b := Secret{External: "bitwarden:bbbbbbbb-1", Name: "MAIL"}
	c := Secret{External: "bitwarden:cccccc-1", Name: "other"}
	forward := UniqueNames([]Secret{a, b, c}, nil)
	backward := UniqueNames([]Secret{c, b, a}, nil)
	byExt := func(list []Secret) map[string]string {
		m := map[string]string{}
		for _, s := range list {
			m[s.External] = s.Name
		}
		return m
	}
	if !reflect.DeepEqual(byExt(forward), byExt(backward)) {
		t.Errorf("order changed the names: %v vs %v", byExt(forward), byExt(backward))
	}
}

func TestUniqueNamesDoesNotChangeInput(t *testing.T) {
	in := []Secret{{External: "bitwarden:" + sampleID, Name: "Mail", Scope: []string{"x.test"}}}
	out := UniqueNames(in, []string{"mail"})
	out[0].Scope[0] = "changed.test"
	if in[0].Scope[0] != "x.test" || in[0].Name != "Mail" {
		t.Error("UniqueNames changed its input")
	}
}
