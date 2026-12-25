package hub

import (
	"maps"

	"github.com/megamen32/gptadmin/go-hub/internal/hub/quorum"
)

// Every node hears its executors, but only the coordinator records who is
// enrolled. An observation on a follower therefore keeps the recorded rows and
// saves the rest locally. An administrative change still goes to the ordered
// write path and gets its refusal there.

func (o *orderedControl) follows() bool {
	writer := o.view().Roles["coordinator"].Owner
	return writer != "" && writer != o.id
}

func withRecordedEnrollments(state, recorded persistentRegistryState, changes []quorum.Mutation) persistentRegistryState {
	state.Agents = maps.Clone(state.Agents)
	state.RelayCredentials = maps.Clone(state.RelayCredentials)
	state.RelayEnrollments = maps.Clone(state.RelayEnrollments)
	state.LocalExecutorTokens = maps.Clone(state.LocalExecutorTokens)
	for _, change := range changes {
		keepRecorded(state.Agents, recorded.Agents, change.Key)
		keepRecorded(state.RelayCredentials, recorded.RelayCredentials, change.Key)
		keepRecorded(state.RelayEnrollments, recorded.RelayEnrollments, change.Key)
		keepRecorded(state.LocalExecutorTokens, recorded.LocalExecutorTokens, change.Key)
	}
	return state
}

func keepRecorded[T any](values, recorded map[string]T, key string) {
	if value, exists := recorded[key]; exists {
		values[key] = value
	} else {
		delete(values, key)
	}
}

// orderEnrollments returns the registry image to save on this node.
func (s *Server) orderEnrollments(path string, state persistentRegistryState, observed bool) (persistentRegistryState, error) {
	var recorded persistentRegistryState
	if err := readAccessStateJSON(path, 16<<20, &recorded); err != nil {
		return state, err
	}
	changes, err := orderedChanges("enrollment", enrollmentRows(recorded), enrollmentRows(state))
	if err != nil {
		return state, err
	}
	if observed && len(changes) > 0 && s.ordered.follows() {
		return withRecordedEnrollments(state, recorded, changes), nil
	}
	return state, commitOrderedChanges(s.ordered, changes)
}
