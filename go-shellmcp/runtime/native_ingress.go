package runtime

import "github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"

// DecodeNativeIngress shares the executor's exact wire and author checks with
// the Hub. No installed Rights, admission decision or claim crosses this API.
func DecodeNativeIngress(original []byte) (originalenvelope.Operation, error) {
	command, err := originalenvelope.DecodeNative(original)
	if err != nil {
		return originalenvelope.Operation{}, err
	}
	return command.Operation(), nil
}
