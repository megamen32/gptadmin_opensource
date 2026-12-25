package hub

import "errors"

// secretRequestMode is what one secret_request call does.
type secretRequestMode string

const (
	requestModeLookup   secretRequestMode = "lookup"
	requestModePromote  secretRequestMode = "promote"
	requestModeGenerate secretRequestMode = "generate"
)

// secretRequestModeOf decides the mode of a call. false and null mean that the
// argument is absent, because callers often send every optional field. Promote
// wins over the other arguments; promote together with generate is refused.
func secretRequestModeOf(args map[string]any) (secretRequestMode, generateOptions, error) {
	promoteOn, err := optionalBoolArg(args, "promote")
	if err != nil {
		return "", generateOptions{}, errors.New("promote must be a boolean")
	}
	opts, generateOn, err := parseGenerateArg(args["generate"])
	if err != nil {
		return "", opts, err
	}
	switch {
	case promoteOn && generateOn:
		return "", opts, errors.New("promote cannot be combined with generate")
	case promoteOn:
		return requestModePromote, opts, nil
	case generateOn:
		return requestModeGenerate, opts, nil
	}
	return requestModeLookup, opts, nil
}

// optionalBoolArg reads a boolean argument; absent and null are false.
func optionalBoolArg(args map[string]any, key string) (bool, error) {
	raw := args[key]
	if raw == nil {
		return false, nil
	}
	value, ok := raw.(bool)
	if !ok {
		return false, errors.New(key + " must be a boolean")
	}
	return value, nil
}
