package bezhook

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"
)

// Request is what a person or a program asks for, before settings are applied.
// Empty fields fall back to the environment, ~/.bezhook.toml and the defaults.
type Request struct {
	Port      int
	Host      string
	Sub       string
	SubSet    bool
	TTL       string
	Backend   string
	Also      string
	Token     string
	Domain    string
	Endpoints string
	// ReaderPort is the public gateway port, replaced only by isolated tests.
	ReaderPort string
}

// Plan is one fully resolved publication: which transports to run and how.
type Plan struct {
	Options
	Providers []string
	// Reader is true on the account-free public gateway.
	Reader bool
	// URL is known in advance only on our own gateways.
	URL string
	// Notes are advice for the person; they never stop the publication.
	Notes []string
}

// ErrNoProvider means that none of the chosen transports can run here.
var ErrNoProvider = errors.New("no tunnel provider is available")

// OwnGateway reports whether the plan uses the built-in transport.
func (p Plan) OwnGateway() bool { return contains(p.Providers, "frp") }

func contains(list []string, item string) bool {
	for _, v := range list {
		if v == item {
			return true
		}
	}
	return false
}

func first(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// Backend returns the configured primary transport.
func Backend(flag string, fc fileConfig, env Env) string {
	return first(flag, env.get("BEZHOOK_BACKEND"), fc.Backend, "frp")
}

func chooseProviders(req Request, fc fileConfig, env Env) ([]string, error) {
	primary, err := ParseProviders(Backend(req.Backend, fc, env))
	if err != nil {
		return nil, err
	}
	list := primary[0]
	if strings.TrimSpace(req.Also) != "" {
		list += "," + req.Also
	}
	return ParseProviders(list)
}

// Resolve applies the settings to one request. findBin tells whether an
// external provider is installed; identity supplies a reader key and its name.
func Resolve(req Request, fc fileConfig, env Env, findBin func(string) (string, string), identity func() (string, string, error)) (Plan, error) {
	var plan Plan
	chosen, err := chooseProviders(req, fc, env)
	if err != nil {
		return plan, err
	}
	frp := contains(chosen, "frp")
	if req.Sub != "" && !frp {
		plan.Notes = append(plan.Notes, "note: --sub работает только на frp-флоте; cloudflared/ngrok выдают случайный URL")
	}
	for _, name := range chosen {
		if name != "frp" {
			if bin, hint := findBin(name); bin == "" {
				plan.Notes = append(plan.Notes, fmt.Sprintf("provider %s недоступен: %s", name, hint))
				continue
			}
		}
		plan.Providers = append(plan.Providers, name)
	}
	if len(plan.Providers) == 0 {
		return plan, ErrNoProvider
	}

	plan.Reader = frp && !HasFleetSettings(fc, env) && req.Token == "" && req.Domain == "" && req.Endpoints == ""
	token, domain, tlsName, endpoints, err := FleetSettings(fc, env)
	if err != nil {
		return plan, err
	}
	token, domain = first(req.Token, token), first(req.Domain, domain)
	if req.Endpoints != "" {
		if endpoints, err = ParseEndpoints(req.Endpoints); err != nil {
			return plan, err
		}
	}
	ttl := FileDefaultTTL(fc)
	if req.TTL != "" {
		if ttl, err = ParseTTL(req.TTL); err != nil {
			return plan, err
		}
	}
	plan.Options = Options{LocalHost: req.Host, LocalPort: req.Port, Subdomain: req.Sub, Domain: domain, Token: token, TLSServerName: tlsName, Endpoints: endpoints, TTL: ttl}
	if plan.Reader {
		err = plan.useReader(req, identity)
	} else if plan.Subdomain == "" {
		plan.Subdomain, err = RandomSubdomain()
	}
	if err != nil {
		return plan, err
	}
	if err := ValidateSubdomain(plan.Subdomain); err != nil {
		return plan, err
	}
	if frp {
		plan.URL = PublicURL(plan.Subdomain, plan.Domain)
	}
	return plan, nil
}

// useReader selects the account-free gateway with an individual key.
func (p *Plan) useReader(req Request, identity func() (string, string, error)) error {
	if req.SubSet {
		p.Subdomain = strings.ToLower(p.Subdomain)
		if err := ValidateSubdomain(p.Subdomain); err != nil {
			return err
		}
		if p.TTL <= 0 || p.TTL > DefaultTTL {
			return errors.New("named reader TTL must be positive and at most 72h")
		}
	}
	if ip := net.ParseIP(req.Host); ip == nil || !ip.IsLoopback() {
		return errors.New("reader local host must be a loopback IP")
	}
	key, assigned, err := identity()
	if err != nil {
		return err
	}
	if !req.SubSet {
		p.Subdomain = assigned
	}
	port, err := strconv.Atoi(req.ReaderPort)
	if err != nil || port < 1 || port > 65535 {
		return errors.New("invalid reader gateway port")
	}
	p.ReaderKey, p.NamedReader = key, req.SubSet
	p.Token, p.Domain, p.TLSServerName = "", DefaultDomain, "became.bezrabotnyi.com"
	p.Endpoints = []Gateway{{Addr: p.TLSServerName, Port: port}}
	return nil
}

// Settings loads the optional config file and pairs it with the environment.
func Settings(path string, environ []string) (fileConfig, Env, error) {
	env := Env{}
	for _, kv := range environ {
		if name, value, ok := strings.Cut(kv, "="); ok {
			env[name] = value
		}
	}
	fc, err := LoadFileConfig(first(path, DefaultConfigPath()))
	return fc, env, err
}

// Remaining is the whole number of seconds that covers a duration.
func Remaining(d time.Duration) int64 {
	return int64((d + time.Second - 1) / time.Second)
}
