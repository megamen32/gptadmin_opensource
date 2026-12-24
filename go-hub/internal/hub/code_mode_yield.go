package hub

import (
	"time"

	"github.com/fastschema/qjs"
)

// A script that awaits nested calls polls them from inside the sandbox. Every
// poll costs a full trip through the interpreter, so a constant 1 ms pause kept
// about half a core busy for as long as any script merely waited. A few such
// scripts exhausted the Hub's CPU quota and unrelated requests timed out.
const (
	codeModeEagerYields = 64
	codeModeEagerPause  = time.Millisecond
	codeModeIdlePause   = 50 * time.Millisecond
	// Independent promise chains advance only between yields. While the pause
	// is long, let them take this many steps per yield.
	codeModeIdleTurns = 32
)

// codeModeYieldPlan is the pause before the next poll and the promise steps
// that follow it, given how many yields passed since a nested call last started
// or finished.
func codeModeYieldPlan(idle int) (time.Duration, int) {
	if idle < codeModeEagerYields {
		return codeModeEagerPause, 1
	}
	doublings := min(idle-codeModeEagerYields+1, 6)
	return min(codeModeEagerPause<<doublings, codeModeIdlePause), codeModeIdleTurns
}

// wakeYield ends the current pause. It never blocks the finishing worker.
func (b *codeModeBridge) wakeYield() {
	select {
	case b.yieldWake <- struct{}{}:
	default:
	}
}

// yieldCall lets dispatch workers run while QuickJS polls its promises. Only
// the sandbox goroutine calls it, so the idle count needs no lock.
func (b *codeModeBridge) yieldCall(this *qjs.This) (*qjs.Value, error) {
	pause, turns := codeModeYieldPlan(b.yieldIdle)
	b.yieldIdle++
	timer := time.NewTimer(pause)
	defer timer.Stop()
	select {
	case <-b.yieldWake:
		b.yieldIdle = 0
	case <-timer.C:
	case <-b.ctx.Done():
		time.Sleep(codeModeEagerPause)
	}
	return this.Context().NewInt32(int32(turns)), nil
}
