package proxy

import (
	"encoding/json"
	"testing"
)

func TestNormalizeOpenAIAssistantContentFlattensTextParts(t *testing.T) {
	body := []byte(`{"model":"m","messages":[
		{"role":"user","content":[{"type":"text","text":"solve this"}]},
		{"role":"assistant","content":[{"type":"text","text":"one "},{"type":"text","text":"two"}]},
		{"role":"assistant","content":"already a string"},
		{"role":"assistant","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]},
		{"role":"tool","tool_call_id":"c1","content":[{"type":"text","text":"tool out"}]}
	]}`)

	got := normalizeOpenAIAssistantContent(body)

	var parsed struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(got, &parsed); err != nil {
		t.Fatalf("result is not valid JSON: %v", err)
	}

	if string(parsed.Messages[1].Content) != `"one two"` {
		t.Fatalf("assistant text parts not flattened: %s", parsed.Messages[1].Content)
	}
	if string(parsed.Messages[2].Content) != `"already a string"` {
		t.Fatalf("string content changed: %s", parsed.Messages[2].Content)
	}
	if string(parsed.Messages[3].Content) != `[{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]` {
		t.Fatalf("non-text assistant content changed: %s", parsed.Messages[3].Content)
	}
	// Only assistant messages are rewritten; user/tool content arrays stay as-is.
	if string(parsed.Messages[0].Content) != `[{"type":"text","text":"solve this"}]` {
		t.Fatalf("user content changed: %s", parsed.Messages[0].Content)
	}
	if string(parsed.Messages[4].Content) != `[{"type":"text","text":"tool out"}]` {
		t.Fatalf("tool content changed: %s", parsed.Messages[4].Content)
	}
}

func TestNormalizeOpenAIAssistantContentPreservesOtherFields(t *testing.T) {
	body := []byte(`{"model":"m","stream":true,"messages":[
		{"role":"assistant","content":[{"type":"text","text":"call"}],
		 "tool_calls":[{"id":"c1","type":"function","function":{"name":"bash","arguments":"{\"cmd\":\"ls\"}"}}]}
	]}`)

	got := normalizeOpenAIAssistantContent(body)
	var parsed struct {
		Stream   bool `json:"stream"`
		Messages []struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				ID string `json:"id"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(got, &parsed); err != nil {
		t.Fatalf("result is not valid JSON: %v", err)
	}
	if !parsed.Stream {
		t.Fatal("top-level stream flag lost")
	}
	if parsed.Messages[0].Content != "call" {
		t.Fatalf("content = %q", parsed.Messages[0].Content)
	}
	if len(parsed.Messages[0].ToolCalls) != 1 || parsed.Messages[0].ToolCalls[0].ID != "c1" {
		t.Fatalf("tool_calls lost: %+v", parsed.Messages[0].ToolCalls)
	}
}

func TestNormalizeOpenAIAssistantContentNoOpWhenUnchanged(t *testing.T) {
	body := []byte(`{"messages":[{"role":"assistant","content":"plain"}]}`)
	got := normalizeOpenAIAssistantContent(body)
	if string(got) != string(body) {
		t.Fatalf("unchanged body was rewritten: %s", got)
	}

	// Idempotent: a second pass must not alter the result.
	once := normalizeOpenAIAssistantContent([]byte(`{"messages":[{"role":"assistant","content":[{"type":"text","text":"x"}]}]}`))
	twice := normalizeOpenAIAssistantContent(once)
	if string(once) != string(twice) {
		t.Fatalf("not idempotent: %s vs %s", once, twice)
	}

	// Requests without a messages array (for example the Responses API) pass through.
	if got := normalizeOpenAIAssistantContent([]byte(`{"input":"hi"}`)); string(got) != `{"input":"hi"}` {
		t.Fatalf("non-chat body changed: %s", got)
	}
}
