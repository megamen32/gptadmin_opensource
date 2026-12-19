package mcpclient

import "encoding/json"

// childTasksRequirementError records only an explicit -32021 Tasks refusal
// from the matching upstream response. It is not consent to advertise Tasks
// or authorization to retry a request; neither is derived from error data.
type childTasksRequirementError struct{ cause error }

func (e *childTasksRequirementError) Error() string       { return e.cause.Error() }
func (e *childTasksRequirementError) Unwrap() error       { return e.cause }
func (e *childTasksRequirementError) RequiresTasks() bool { return true }

func requiresTasksExtension(data json.RawMessage) bool {
	var body struct {
		Required struct {
			Extensions map[string]json.RawMessage `json:"extensions"`
		} `json:"requiredCapabilities"`
	}
	if err := json.Unmarshal(data, &body); err != nil {
		return false
	}
	var declaration map[string]json.RawMessage
	return json.Unmarshal(body.Required.Extensions["io.modelcontextprotocol/tasks"], &declaration) == nil &&
		declaration != nil && len(declaration) == 0
}
