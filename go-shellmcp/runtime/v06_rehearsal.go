//go:build gptadmin_v06_rehearsal

package runtime

import (
	"github.com/megamen32/gptadmin/go-shellmcp/internal/authority/originalenvelope"
	"github.com/megamen32/gptadmin/go-shellmcp/internal/server"
)

type V06RehearsalAnchor = originalenvelope.Anchor
type V06RehearsalPublicKey = originalenvelope.PublicKey
type V06RehearsalPermission = originalenvelope.Permission
type V06RehearsalRights = originalenvelope.Rights
type V06RehearsalSignedRights = originalenvelope.SignedRights
type V06RehearsalOperation = originalenvelope.Operation
type V06RehearsalSignedOperation = originalenvelope.SignedOperation
type V06RehearsalEnvelope = originalenvelope.Envelope
type V06RehearsalTool = server.V06RehearsalTool
type V06RehearsalResult = server.V06RehearsalResult

func V06RehearsalRightsSigningBytes(r V06RehearsalRights) ([]byte, error) {
	return originalenvelope.RightsSigningBytes(r)
}
func V06RehearsalOperationSigningBytes(op V06RehearsalOperation) ([]byte, error) {
	return originalenvelope.OperationSigningBytes(op)
}
func V06RehearsalCommandHash(op V06RehearsalOperation) ([32]byte, error) {
	return originalenvelope.CommandHash(op)
}
