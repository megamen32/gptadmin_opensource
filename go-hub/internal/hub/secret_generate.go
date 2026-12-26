package hub

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"math"
	"math/big"
	"sort"
	"strings"
)

// Generated passwords: secret_request({generate:true}) makes a random value
// that the agent never sees. A replacement is saved beside the current secret
// as NAME.new; promote turns it into NAME and keeps the old one as NAME.old.
// Everything here is pure: the caller supplies the random source, the visible
// requests and the owner.

const (
	generatedSecretMinLength     = 12
	generatedSecretMaxLength     = 128
	generatedSecretDefaultLength = 24
	generatedLowerChars          = "abcdefghijklmnopqrstuvwxyz"
	generatedUpperChars          = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	generatedDigitChars          = "0123456789"
	generatedSymbolChars         = "!@#%^*-_=+?"
	replacementSecretSuffix      = ".new"
	previousSecretSuffix         = ".old"
)

const (
	generatePlanCreate   = "create"
	generatePlanReplace  = "replace"
	generatePlanExisting = "existing"
	generatePlanRefuse   = "refuse"
)

var errGenerateArgs = errors.New("generate accepts true or an object with length and symbols")

// generateOptions describes one password to generate.
type generateOptions struct {
	Length  int
	Symbols bool
}

// parseGenerateArg reads the generate argument. Absent or false means no
// generation, true means the defaults, and an object sets length and symbols.
func parseGenerateArg(raw any) (generateOptions, bool, error) {
	opts := generateOptions{Length: generatedSecretDefaultLength, Symbols: true}
	switch typed := raw.(type) {
	case nil:
		return opts, false, nil
	case bool:
		return opts, typed, nil
	case map[string]any:
		for key := range typed {
			if key != "length" && key != "symbols" {
				return opts, false, errGenerateArgs
			}
		}
		if value, supplied := typed["length"]; supplied {
			length, ok := wholeNumber(value)
			if !ok || length < generatedSecretMinLength || length > generatedSecretMaxLength {
				return opts, false, errors.New("generate.length must be an integer from 12 to 128")
			}
			opts.Length = length
		}
		if value, supplied := typed["symbols"]; supplied {
			symbols, ok := value.(bool)
			if !ok {
				return opts, false, errors.New("generate.symbols must be a boolean")
			}
			opts.Symbols = symbols
		}
		return opts, true, nil
	default:
		return opts, false, errGenerateArgs
	}
}

func wholeNumber(value any) (int, bool) {
	switch typed := value.(type) {
	case json.Number: // arguments of a code_mode script
		whole, err := typed.Int64()
		return int(whole), err == nil && whole == int64(int(whole))
	case int:
		return typed, true
	case int64:
		return int(typed), typed == int64(int(typed))
	case float64:
		if typed != math.Trunc(typed) || math.Abs(typed) > math.MaxInt32 {
			return 0, false
		}
		return int(typed), true
	default:
		return 0, false
	}
}

// generateArgsError rejects generate requests that cannot be honoured. A
// generated secret always needs a name or a scope; remember is ignored, since
// it is always remembered.
func generateArgsError(args map[string]any, name string, scope []string) error {
	if singleUse, _ := args["single_use"].(bool); singleUse {
		return errors.New("generate cannot be combined with single_use")
	}
	if name == "" && len(scope) == 0 {
		return errors.New("generate needs name or scope")
	}
	return nil
}

// generateSecretValue draws a password from random. Every enabled class
// (lower, upper, digit and, with symbols, one of the safe symbols) appears at
// least once; the positions are shuffled. Choices use rejection sampling, so
// no character is favoured by modulo bias.
func generateSecretValue(random io.Reader, opts generateOptions) (string, error) {
	classes := []string{generatedLowerChars, generatedUpperChars, generatedDigitChars}
	if opts.Symbols {
		classes = append(classes, generatedSymbolChars)
	}
	if opts.Length < len(classes) || opts.Length > generatedSecretMaxLength {
		return "", errGenerateArgs
	}
	alphabet := strings.Join(classes, "")
	out := make([]byte, 0, opts.Length)
	for _, class := range classes {
		char, err := pickChar(random, class)
		if err != nil {
			return "", err
		}
		out = append(out, char)
	}
	for len(out) < opts.Length {
		char, err := pickChar(random, alphabet)
		if err != nil {
			return "", err
		}
		out = append(out, char)
	}
	for i := len(out) - 1; i > 0; i-- {
		j, err := uniformBelow(random, i+1)
		if err != nil {
			return "", err
		}
		out[i], out[j] = out[j], out[i]
	}
	return string(out), nil
}

func pickChar(random io.Reader, chars string) (byte, error) {
	index, err := uniformBelow(random, len(chars))
	if err != nil {
		return 0, err
	}
	return chars[index], nil
}

func uniformBelow(random io.Reader, n int) (int, error) {
	value, err := rand.Int(random, big.NewInt(int64(n)))
	if err != nil {
		return 0, err
	}
	return int(value.Int64()), nil
}

// generatedPlan says where a generated secret is saved and what stays current.
// It never selects anything for removal.
type generatedPlan struct {
	Action   string
	Name     string
	Current  string
	Existing string
	Refusal  string
}

// planGenerate decides, from the requests the caller may see, where a new
// generated secret goes. An existing NAME.new of the owner is returned again.
// If NAME exists, the new value is saved as NAME.new and NAME stays current.
// Without a name, a scope and account that already match a saved secret are
// refused, because no NAME.new could be chosen safely for them.
func planGenerate(requests map[string]persistedSecretRequest, visible func(persistedSecretRequest) bool, owner, name string, scope []string, account string) generatedPlan {
	if name != "" {
		replacement := name + replacementSecretSuffix
		if ref, ok := findVisibleNamed(requests, ownedBy(owner), owner, replacement); ok {
			plan := generatedPlan{Action: generatePlanExisting, Name: replacement, Existing: ref}
			if current, found := findVisibleNamed(requests, visible, owner, name); found {
				plan.Current = current
			}
			return plan
		}
		if current, ok := findVisibleNamed(requests, visible, owner, name); ok {
			return generatedPlan{Action: generatePlanReplace, Name: replacement, Current: current}
		}
		return generatedPlan{Action: generatePlanCreate, Name: name}
	}
	if len(scope) == 0 {
		return generatedPlan{Action: generatePlanRefuse, Refusal: "generate needs name or scope"}
	}
	for _, ref := range sortedRefs(requests) {
		request := requests[ref]
		if !readyRemembered(request) || !visible(request) {
			continue
		}
		for _, host := range scope {
			if secretMatches(request, SecretQuery{Scope: host, Account: account}) {
				return generatedPlan{Action: generatePlanRefuse, Current: ref,
					Refusal: "a saved secret already matches this scope and account; pass name so the current one stays current and the new one is saved as NAME.new"}
			}
		}
	}
	return generatedPlan{Action: generatePlanCreate}
}

// promotePlan describes the one-save change from NAME/NAME.new to
// NAME.old/NAME. Requests is a new map; the input is not modified.
type promotePlan struct {
	Refusal  string
	Current  string
	Next     string
	Previous string
	// Synced is true when the current secret came from Bitwarden. Its new
	// value then goes to Bitwarden on the next sync.
	Synced   bool
	Requests map[string]persistedSecretRequest
}

// planPromote makes NAME.new current. The previous NAME becomes NAME.old, and an
// earlier NAME.old is the only secret that is removed. All three belong to the
// owner: shared and set secrets are refused as NAME and otherwise ignored.
func planPromote(requests map[string]persistedSecretRequest, visible func(persistedSecretRequest) bool, owner, name string) promotePlan {
	replacement := name + replacementSecretSuffix
	previousName := name + previousSecretSuffix
	current, hasCurrent := findVisibleNamed(requests, visible, owner, name)
	if !hasCurrent {
		return promotePlan{Refusal: "no saved secret named " + name}
	}
	synced := isSyncedCurrent(requests[current])
	if requests[current].OwnerFingerprint != owner && !synced {
		return promotePlan{Refusal: "only the owner of this secret can promote it; shared and set secrets cannot be promoted"}
	}
	next, hasNext := findVisibleNamed(requests, ownedBy(owner), owner, replacement)
	if !hasNext {
		return promotePlan{Refusal: "no " + replacement + " to promote; create it first with secret_request generate"}
	}
	previous, hasPrevious := findVisibleNamed(requests, ownedBy(owner), owner, previousName)
	out := make(map[string]persistedSecretRequest, len(requests))
	for ref, request := range requests {
		out[ref] = request
	}
	plan := promotePlan{Current: current, Next: next, Requests: out}
	if synced {
		return planPromoteSynced(requests, plan, previousName)
	}
	if hasPrevious {
		delete(out, previous)
		plan.Previous = previous
	}
	demoted := out[current]
	demoted.Name = previousName
	out[current] = demoted
	promoted := out[next]
	promoted.Name = name
	out[next] = promoted
	return plan
}

// findVisibleNamed picks the record that a mark or secret_ref with this name
// would use, see secretPrecedes.
func findVisibleNamed(requests map[string]persistedSecretRequest, visible func(persistedSecretRequest) bool, owner, name string) (string, bool) {
	var best persistedSecretRequest
	found := false
	for _, request := range requests {
		if !readyRemembered(request) || !visible(request) || !strings.EqualFold(request.Name, name) {
			continue
		}
		if !found || secretPrecedes(request, best, owner) {
			best, found = request, true
		}
	}
	return best.Ref, found
}

func ownedBy(owner string) func(persistedSecretRequest) bool {
	return func(request persistedSecretRequest) bool { return request.OwnerFingerprint == owner }
}

func readyRemembered(request persistedSecretRequest) bool {
	return request.Remember && request.Status == "ready"
}

func sortedRefs(requests map[string]persistedSecretRequest) []string {
	refs := make([]string, 0, len(requests))
	for ref := range requests {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	return refs
}

// generateRequest is what the caller supplied for a generated secret. Empty
// fields were not given.
type generateRequest struct {
	Name    string
	Scope   []string
	Account string
	Label   string
	EnvName string
}

// generateFields are the stored fields of a generated secret.
type generateFields struct {
	Label   string
	EnvName string
	Account string
	Scope   []string
}

// generateFieldsFor chooses the stored fields. A value the caller gave wins;
// a value it did not give comes from the current secret of the same name, and
// otherwise from the defaults: the name as label, the host of the scope, and
// the default environment name.
func generateFieldsFor(requested generateRequest, current *persistedSecretRequest) generateFields {
	fields := generateFields{
		Label:   strings.TrimSpace(requested.Label),
		EnvName: strings.TrimSpace(requested.EnvName),
		Account: strings.TrimSpace(requested.Account),
		Scope:   normalizeSecretScopes(requested.Scope),
	}
	if current != nil {
		fields.Label = firstNonEmptyText(fields.Label, current.Label)
		fields.EnvName = firstNonEmptyText(fields.EnvName, current.EnvName)
		fields.Account = firstNonEmptyText(fields.Account, current.Account)
		if len(fields.Scope) == 0 && len(current.Scope) > 0 {
			fields.Scope = append([]string(nil), current.Scope...)
		}
	}
	if len(fields.Scope) == 0 {
		fields.Scope = nil
	}
	fields.Label = firstNonEmptyText(fields.Label, strings.TrimSpace(requested.Name))
	if fields.Label == "" && len(fields.Scope) > 0 {
		fields.Label = fields.Scope[0]
	}
	fields.EnvName = firstNonEmptyText(fields.EnvName, generatedSecretDefaultEnvName)
	return fields
}

func firstNonEmptyText(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// isSyncedCurrent is true for a shared secret that Bitwarden supplies. Any
// caller that sees it may promote it.
func isSyncedCurrent(r persistedSecretRequest) bool {
	return r.OwnerFingerprint == sharedVault && r.External != "" && !r.ExternalOld
}

// planPromoteSynced moves the caller's NAME.new into the synced NAME. The old
// synced NAME becomes NAME.old and stays shared. An earlier NAME.old of the same
// Bitwarden item is removed; other NAME.old records are left alone.
func planPromoteSynced(requests map[string]persistedSecretRequest, plan promotePlan, previousName string) promotePlan {
	out := plan.Requests
	old := requests[plan.Current]
	for _, ref := range sortedRefs(requests) {
		r := requests[ref]
		if ref != plan.Current && r.OwnerFingerprint == sharedVault && r.ExternalOld && r.External == old.External && strings.EqualFold(r.Name, previousName) {
			delete(out, ref)
			plan.Previous = ref
			break
		}
	}
	demoted := out[plan.Current]
	demoted.Name, demoted.ExternalOld = previousName, true
	out[plan.Current] = demoted

	promoted := out[plan.Next]
	promoted.GeneratedBy, promoted.OwnerFingerprint = promoted.OwnerFingerprint, sharedVault
	promoted.Name = old.Name
	promoted.External, promoted.ExternalHash = old.External, old.ExternalHash
	promoted.Label, promoted.Account = old.Label, old.Account
	promoted.Scope = append([]string(nil), old.Scope...)
	out[plan.Next] = promoted
	plan.Synced = true
	return plan
}
