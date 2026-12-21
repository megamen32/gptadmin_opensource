package authority

import (
	"io"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"
)

// InstallV06Rights authenticates before creating any durable owner binding.
// Apply remains the sole decision point for version changes and conflicts.
func InstallV06Rights(dir string, anchor originalenvelope.Anchor, input io.Reader) error {
	raw, err := io.ReadAll(io.LimitReader(input, v06LocalServiceLimit+1))
	if err != nil {
		return err
	}
	signed, err := decodeSignedRights(raw, anchor)
	if err != nil {
		return err
	}
	store, err := OpenV06Rights(dir, anchor, true)
	if err != nil {
		return err
	}
	return store.Apply(anchor.Executor, signed)
}

func decodeSignedRights(raw []byte, anchor originalenvelope.Anchor) (originalenvelope.SignedRights, error) {
	if len(raw) > v06LocalServiceLimit {
		return originalenvelope.SignedRights{}, ErrDenied
	}
	signed, err := originalenvelope.DecodeSignedRights(raw)
	if err != nil {
		return originalenvelope.SignedRights{}, ErrDenied
	}
	if _, err := originalenvelope.AuthenticateRights(anchor, signed); err != nil {
		return originalenvelope.SignedRights{}, ErrDenied
	}
	return signed, nil
}
