//go:build gptadmin_v06_rehearsal && !linux

package hub

import (
	"context"
	"fmt"
	rt "github.com/megamen32/gptadmin/go-shellmcp/runtime"
	"testing"
)

func consumeThroughPrivateMeshFixture(*testing.T, context.Context, privateOriginalOffer, func(context.Context, string, []byte) (rt.V06RehearsalResult, error)) (rt.V06RehearsalResult, error) {
	return rt.V06RehearsalResult{}, fmt.Errorf("owned Unix socket peer credential fixture requires Linux")
}
