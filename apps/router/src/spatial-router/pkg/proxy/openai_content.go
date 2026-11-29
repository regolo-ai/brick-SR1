package proxy

import (
	"bytes"
	"encoding/json"
	"strings"
)

// normalizeOpenAIAssistantContent rewrites assistant messages whose content is
// an array of text parts into the plain string form.
//
// The OpenAI chat schema types assistant content as a string (or null) and
// reserves the content-array form for user input. Some OpenAI-compatible
// gateways enforce that strictly and answer request_validation_error for every
// assistant message that carries a parts array, while Regolo silently accepts
// both. Flattening text-only arrays to a string keeps the transcript intact and
// is valid for every upstream. Messages with non-text parts are left untouched.
func normalizeOpenAIAssistantContent(body []byte) []byte {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(body, &envelope); err != nil {
		return body
	}
	messagesRaw, ok := envelope["messages"]
	if !ok {
		return body
	}
	var messages []map[string]json.RawMessage
	if err := json.Unmarshal(messagesRaw, &messages); err != nil {
		return body
	}

	changed := false
	for _, message := range messages {
		roleRaw, ok := message["role"]
		if !ok {
			continue
		}
		var role string
		if err := json.Unmarshal(roleRaw, &role); err != nil || role != "assistant" {
			continue
		}
		contentRaw, ok := message["content"]
		if !ok {
			continue
		}
		trimmed := bytes.TrimSpace(contentRaw)
		if len(trimmed) == 0 || trimmed[0] != '[' {
			continue
		}
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(contentRaw, &parts); err != nil {
			continue
		}
		texts := make([]string, 0, len(parts))
		textOnly := true
		for _, part := range parts {
			if part.Type != "text" {
				textOnly = false
				break
			}
			texts = append(texts, part.Text)
		}
		if !textOnly {
			continue
		}
		joined, err := json.Marshal(strings.Join(texts, ""))
		if err != nil {
			continue
		}
		message["content"] = joined
		changed = true
	}

	if !changed {
		return body
	}

	updated, err := json.Marshal(messages)
	if err != nil {
		return body
	}
	envelope["messages"] = updated
	result, err := json.Marshal(envelope)
	if err != nil {
		return body
	}
	return result
}
