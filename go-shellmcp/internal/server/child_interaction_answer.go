package server

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// childContinueArgument travels inside the arguments of the same tool, so a
// continuation takes every route, right and check of an ordinary call.
const childContinueArgument = "bezhands_continue"

// childContinueMeta is where a waiting result says how it is continued.
const childContinueMeta = "io.gptadmin/continue"

const elicitationCreate = "elicitation/create"

type childContinue struct {
	ID        string         `json:"id"`
	Answers   any            `json:"answers"`
	Decline   bool           `json:"decline"`
	Cancel    bool           `json:"cancel"`
	Responses map[string]any `json:"responses"` // native answers of a client that showed the form itself
	Peek      bool           `json:"peek"`      // report the state now, without waiting for the work
}

func (n *childContinue) answers() bool { return n.Answers != nil || n.Responses != nil || n.Decline }

func takeChildContinue(arguments map[string]any) (*childContinue, error) {
	raw, present := arguments[childContinueArgument]
	if !present {
		return nil, nil
	}
	encoded, err := json.Marshal(raw)
	if text, ok := raw.(string); ok && err == nil {
		encoded = []byte(text)
	}
	var next childContinue
	if err != nil || json.Unmarshal(encoded, &next) != nil || !validChildInteractionID(next.ID) {
		return nil, fmt.Errorf(`%s must be {"id":"q_...","answers":{...}}, with the id from the waiting answer`, childContinueArgument)
	}
	return &next, nil
}

// unsupportedInput names a request the executor never offered to serve.
func unsupportedInput(requests map[string]any) string {
	for _, key := range sortedKeys(requests) {
		request, _ := requests[key].(map[string]any)
		if method, _ := request["method"].(string); method != elicitationCreate {
			return method
		}
	}
	return ""
}

func inputParams(requests map[string]any, key string) map[string]any {
	request, _ := requests[key].(map[string]any)
	params, _ := request["params"].(map[string]any)
	return params
}

func sortedKeys(values map[string]any) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func isURLInput(params map[string]any) bool { return params["mode"] == "url" }

// childQuestions is what a model needs to ask the person and to answer.
func childQuestions(requests map[string]any) []any {
	out := []any{}
	for _, key := range sortedKeys(requests) {
		params := inputParams(requests, key)
		question := map[string]any{"key": key, "message": params["message"]}
		if isURLInput(params) {
			question["open_url"] = params["url"]
		} else {
			question["answer_schema"] = params["requestedSchema"]
		}
		out = append(out, question)
	}
	return out
}

// answerExample is a call body with the right shape. Its values are only
// descriptions, so nobody takes them for the person's choice.
func answerExample(requests map[string]any) map[string]any {
	keyed := map[string]any{}
	for _, key := range sortedKeys(requests) {
		params := inputParams(requests, key)
		if isURLInput(params) {
			continue
		}
		schema, _ := params["requestedSchema"].(map[string]any)
		properties, _ := schema["properties"].(map[string]any)
		fields := map[string]any{}
		for _, name := range sortedKeys(properties) {
			property, _ := properties[name].(map[string]any)
			if choices := schemaChoices(property); len(choices) > 0 {
				fields[name] = "<" + strings.Join(choices, "|") + ">"
			} else if kind, _ := property["type"].(string); kind != "" {
				fields[name] = "<" + kind + ">"
			} else {
				fields[name] = "<value>"
			}
		}
		keyed[key] = fields
	}
	if len(requests) == 1 && len(keyed) == 1 {
		for _, only := range keyed {
			return only.(map[string]any)
		}
	}
	return keyed
}

func schemaChoices(property map[string]any) []string {
	var out []string
	if values, ok := property["enum"].([]any); ok {
		for _, value := range values {
			out = append(out, fmt.Sprint(value))
		}
	}
	for _, field := range []string{"oneOf", "anyOf"} {
		values, _ := property[field].([]any)
		for _, value := range values {
			if option, ok := value.(map[string]any); ok && option["const"] != nil {
				out = append(out, fmt.Sprint(option["const"]))
			}
		}
	}
	return out
}

// childResponses turns a continuation into the server's inputResponses. An
// error leaves the question open, so the caller can correct the answer.
func childResponses(next *childContinue, requests map[string]any) (map[string]any, error) {
	out := map[string]any{}
	if next.Responses != nil {
		for key, value := range next.Responses {
			if _, open := requests[key]; open {
				out[key] = value
			}
		}
		return out, nil
	}
	if next.Decline {
		for key := range requests {
			out[key] = map[string]any{"action": "decline"}
		}
		return out, nil
	}
	answers, isObject := next.Answers.(map[string]any)
	if text, ok := next.Answers.(string); ok {
		isObject = json.Unmarshal([]byte(text), &answers) == nil
	}
	forms := []string{}
	for _, key := range sortedKeys(requests) {
		if isURLInput(inputParams(requests, key)) {
			out[key] = map[string]any{"action": "accept"}
		} else {
			forms = append(forms, key)
		}
	}
	if len(forms) > 0 && !isObject {
		return nil, fmt.Errorf("answers must be an object like %s", compactJSON(answerExample(requests)))
	}
	for _, key := range forms {
		schema, _ := inputParams(requests, key)["requestedSchema"].(map[string]any)
		properties, _ := schema["properties"].(map[string]any)
		fields, keyed := answers[key].(map[string]any)
		if _, isField := properties[key]; len(forms) == 1 && (!keyed || isField) {
			fields, keyed = answers, true
		}
		if !keyed {
			return nil, fmt.Errorf("no answer for question %q; answers must be an object like %s", key, compactJSON(answerExample(requests)))
		}
		content, err := formContent(fields, schema)
		if err != nil {
			return nil, err
		}
		out[key] = map[string]any{"action": "accept", "content": content}
	}
	return out, nil
}

// formContent checks the flat fields that an MCP form may have. The server
// checks its own rules again; this only spares it an answer it must refuse.
func formContent(fields, schema map[string]any) (map[string]any, error) {
	properties, _ := schema["properties"].(map[string]any)
	required, _ := schema["required"].([]any)
	for _, name := range required {
		if value, given := fields[fmt.Sprint(name)]; !given || value == nil {
			return nil, fmt.Errorf("answer field %q is required; fields: %s", name, strings.Join(sortedKeys(properties), ", "))
		}
	}
	out := make(map[string]any, len(fields))
	for _, name := range sortedKeys(fields) {
		property, known := properties[name].(map[string]any)
		if !known {
			return nil, fmt.Errorf("unknown answer field %q; fields: %s", name, strings.Join(sortedKeys(properties), ", "))
		}
		if fields[name] == nil {
			continue
		}
		value, err := formValue(name, fields[name], property)
		if err != nil {
			return nil, err
		}
		out[name] = value
	}
	return out, nil
}

func formValue(name string, value any, property map[string]any) (any, error) {
	kind, _ := property["type"].(string)
	if text, ok := value.(string); ok && kind != "string" && kind != "" {
		var parsed any
		if json.Unmarshal([]byte(text), &parsed) == nil {
			value = parsed
		}
	}
	valid := true
	switch kind {
	case "string":
		_, valid = value.(string)
	case "boolean":
		_, valid = value.(bool)
	case "number":
		_, valid = value.(float64)
	case "integer":
		number, ok := value.(float64)
		valid = ok && number == float64(int64(number))
	case "array":
		items, ok := value.([]any)
		itemSchema, _ := property["items"].(map[string]any)
		choices := schemaChoices(itemSchema)
		for _, item := range items {
			if len(choices) > 0 && !slices.Contains(choices, fmt.Sprint(item)) {
				return nil, fmt.Errorf("answer field %q takes values from: %s", name, strings.Join(choices, ", "))
			}
		}
		return value, map[bool]error{false: fmt.Errorf("answer field %q must be an array", name)}[ok]
	}
	if !valid {
		return nil, fmt.Errorf("answer field %q must be of type %s", name, kind)
	}
	if choices := schemaChoices(property); len(choices) > 0 && !slices.Contains(choices, fmt.Sprint(value)) {
		return nil, fmt.Errorf("answer field %q must be one of: %s", name, strings.Join(choices, ", "))
	}
	return value, nil
}

func compactJSON(value any) string {
	var out strings.Builder
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(value) != nil {
		return "{}"
	}
	return strings.TrimSpace(out.String())
}

// waitingChildResult is the answer of a tool that has not finished: a question
// to the person, or work that is still going on. An older Hub passes its text
// on as it is, which is already enough to go on.
func waitingChildResult(id string, requests map[string]any, note string) map[string]any {
	state := map[string]any{"id": id}
	var text strings.Builder
	if note != "" {
		state["message"] = note
		text.WriteString(note + "\n")
	}
	if len(requests) == 0 {
		state["status"] = "working"
		state["arguments"] = map[string]any{childContinueArgument: map[string]any{"id": id}}
		text.WriteString("The tool is still working. Call the same tool again with these arguments to get its result; the work is not started again:\n")
		text.WriteString(compactJSON(state["arguments"]))
		return map[string]any{
			"resultType": "complete", "content": []any{map[string]any{"type": "text", "text": text.String()}},
			"_meta": map[string]any{childContinueMeta: state},
		}
	}
	state["status"] = "input_required"
	state["questions"] = childQuestions(requests)
	next := map[string]any{"id": id}
	if example := answerExample(requests); len(example) > 0 {
		next["answers"] = example
	} else {
		next["answers"] = map[string]any{}
	}
	state["arguments"] = map[string]any{childContinueArgument: next}
	text.WriteString("The tool is waiting for the person. Ask them; do not answer for them.\n")
	for _, item := range childQuestions(requests) {
		question := item.(map[string]any)
		fmt.Fprintf(&text, "- %v", question["message"])
		if link, ok := question["open_url"].(string); ok {
			fmt.Fprintf(&text, " Page to open: %s", link)
		}
		text.WriteString("\n")
	}
	text.WriteString("Then call the same tool again with their answers and nothing else:\n")
	text.WriteString(compactJSON(state["arguments"]))
	text.WriteString("\nIf they refuse, send \"decline\":true instead of \"answers\".")
	return map[string]any{
		"resultType": "input_required", "inputRequests": requests, "requestState": id,
		"content": []any{map[string]any{"type": "text", "text": text.String()}},
		"_meta":   map[string]any{childContinueMeta: state},
	}
}
