package hub

const (
	nativeSequenceAdmissionSelectorField = "com.gptadmin/sequenceAdmissionBinding"
	// Older sequence-aware Hubs reject this distinct wrapper: they cannot
	// extract a native command from it after ignoring an unknown selector.
	nativeBoundSequencedArgumentsField = "com.gptadmin/boundSequencedArguments"
)

type sequenceAdmissionRecord struct {
	Selector, Target, Machine   string
	Subject, Client, Connection string
}

// This snapshot is immutable once published. There is deliberately no runtime
// provider until the deployment authority can freeze selector-to-enrollment
// mappings across replicas and restarts. A nil snapshot denies all selectors.
type sequenceAdmissionSnapshot struct {
	byTarget map[string]sequenceAdmissionRecord
}

func validSequenceAdmissionSelector(id string) bool {
	if len(id) < 16 || len(id) > 96 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func (snapshot *sequenceAdmissionSnapshot) matches(selector, target, machine string, caller *taskCaller) bool {
	var expected sequenceAdmissionRecord
	var required bool
	if snapshot != nil {
		expected, required = snapshot.byTarget[target]
	}
	if !required {
		// Sequence-v1 without this handoff remains a distinct compatibility path.
		return selector == ""
	}
	return validSequenceAdmissionSelector(selector) && expected.Selector == selector &&
		expected.Target == target && machine != "" && expected.Machine == machine &&
		caller != nil && caller.Subject != "" && caller.ClientID != "" && caller.ConnectionID != "" &&
		expected.Subject == caller.Subject && expected.Client == caller.ClientID && expected.Connection == caller.ConnectionID
}
