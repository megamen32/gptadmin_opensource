package hub

import (
	"context"
	"log"
	"time"

	meshcore "github.com/megamen32/mesh-core/bindings/go"
)

const (
	// orderedYieldAfter is longer than any pause of a disk that is merely
	// loaded: until then a change of coordinator costs more than the wait.
	orderedYieldAfter = 10 * time.Second
	// orderedYieldHold keeps the role away after the last sign of a stopped
	// disk. Such pauses come in series, and each return would be another change.
	orderedYieldHold  = 5 * time.Minute
	orderedYieldRenew = 10 * time.Second
	orderedYieldPoll  = 500 * time.Millisecond
)

// roleYield remembers when this node last asked the mesh to do without it.
type roleYield struct{ asked time.Time }

// step gives up the role while the state locks have been held for too long.
// The mesh view stays the only fencing decision; this only informs it.
func (y *roleYield) step(ctx context.Context, mesh *meshcore.Client, waited time.Duration, now time.Time) {
	if waited <= orderedYieldAfter || now.Sub(y.asked) < orderedYieldRenew {
		return
	}
	first := now.Sub(y.asked) > orderedYieldHold
	y.asked = now
	// Ask before writing to the log, which may share the stopped disk.
	err := mesh.Withdraw(ctx, orderedYieldHold)
	switch {
	case err != nil:
		log.Printf("local state blocked for %s, but the mesh daemon did not take the coordinator role away: %v", waited.Round(time.Second), err)
	case first:
		log.Printf("local state blocked for %s; this node takes no coordinator role for %s after the disk returns", waited.Round(time.Second), orderedYieldHold)
	}
}

// yieldStalledRole must not touch any state: it runs while the state is stuck.
func (s *Server) yieldStalledRole(ctx context.Context) {
	ticker := time.NewTicker(orderedYieldPoll)
	defer ticker.Stop()
	var yield roleYield
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.taskRuntimeStop:
			return
		case now := <-ticker.C:
			yield.step(ctx, s.ordered.mesh, s.stateLocks.waited(now), now)
		}
	}
}
