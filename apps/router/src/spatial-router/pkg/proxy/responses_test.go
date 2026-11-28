package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/regolo-ai/brick-SR1/apps/router/src/spatial-router/pkg/config"
)

// responsesTestServer wires a Server whose skill router forwards to backend, so
// the Responses adapter runs end to end (handler -> handleBrickRequest ->
// forwardToBackend). x-selected-model bypasses the classifier, which would need
// model weights loaded.
func responsesTestServer(t *testing.T, backend http.HandlerFunc) *Server {
	t.Helper()
	upstream := httptest.NewServer(backend)
	t.Cleanup(upstream.Close)
	cfg := &config.RouterConfig{
		BrickExtension: config.BrickExtension{
			Brick: config.BrickConfig{Enabled: true},
		},
		BackendModels: config.BackendModels{
			ModelConfig: map[string]config.ModelParams{
				"gpt-5.6-terra": {},
			},
		},
		SkillRouter: config.SkillRouterConfig{
			Enabled: true,
			Models: []config.SkillRouterModelConfig{
				{
					Model:   "gpt-5.6-terra",
					BaseURL: upstream.URL + "/v1",
					APIKey:  "sk-test-fake",
				},
			},
		},
	}
	return &Server{cfg: cfg}
}

func responsesRequest(body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer client-key")
	req.Header.Set("x-selected-model", "gpt-5.6-terra")
	return req
}

func chatBackend(t *testing.T, response string, captured *string) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if captured != nil {
			*captured = string(raw)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(response))
	}
}

// TestResponsesEndToEnd_NotFourOhFour is the regression guard for the fatal bug
// this handler fixes: before /v1/responses was registered, wiring Codex with
// wire_api="responses" made every request 404. This drives a Responses request
// through the full stack and asserts a 200 SSE stream with the assistant text.
func TestResponsesEndToEnd_NotFourOhFour(t *testing.T) {
	var gotPath string
	srv := responsesTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"hi from codex"}}],"usage":{"prompt_tokens":7,"completion_tokens":4}}`))
	})

	body := `{"model":"gpt-5.6-terra","instructions":"be terse","input":"say hi","stream":true}`
	rec := httptest.NewRecorder()
	srv.handleResponses(rec, responsesRequest(body))

	resp := rec.Result()
	if resp.StatusCode == http.StatusNotFound {
		t.Fatal("/v1/responses returned 404 — the bug this handler fixes")
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, b)
	}
	if gotPath != "/v1/chat/completions" {
		t.Errorf("backend path = %q, want /v1/chat/completions (handler must translate to Chat)", gotPath)
	}
	out := rec.Body.String()
	if !strings.Contains(out, "event: response.completed\n") {
		t.Errorf("missing terminal response.completed event:\n%s", out)
	}
	if !strings.Contains(out, `"delta":"hi from codex"`) {
		t.Errorf("assistant text not delivered in SSE stream:\n%s", out)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("want SSE content-type, got %q", ct)
	}
}

// TestResponsesEndToEnd_NonStreamingJSON checks the non-streaming client shape.
func TestResponsesEndToEnd_NonStreamingJSON(t *testing.T) {
	srv := responsesTestServer(t, chatBackend(t,
		`{"choices":[{"message":{"role":"assistant","content":"answer"}}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`,
		nil))

	rec := httptest.NewRecorder()
	srv.handleResponses(rec, responsesRequest(`{"model":"gpt-5.6-terra","input":"hello","stream":false}`))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var obj struct {
		Object string `json:"object"`
		Status string `json:"status"`
		Output []struct {
			Type    string `json:"type"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &obj); err != nil {
		t.Fatalf("response is not valid JSON: %v\n%s", err, rec.Body.String())
	}
	if obj.Object != "response" || obj.Status != "completed" {
		t.Errorf("envelope wrong: %+v", obj)
	}
	if len(obj.Output) != 1 || obj.Output[0].Type != "message" || obj.Output[0].Content[0].Text != "answer" {
		t.Errorf("output text wrong: %+v", obj.Output)
	}
}

// TestResponsesEndToEnd_ForwardsTools is the core regression: the previous
// adapter dropped tools entirely, so agents could never call one. Assert both
// that the tool reaches the upstream and that a returned tool call is mapped
// back to a Responses function_call item.
func TestResponsesEndToEnd_ForwardsTools(t *testing.T) {
	var upstreamBody string
	srv := responsesTestServer(t, chatBackend(t,
		`{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{\"path\":\"README.md\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":9,"completion_tokens":5}}`,
		&upstreamBody))

	body := `{
		"model":"gpt-5.6-terra",
		"input":"read README.md",
		"stream":true,
		"tools":[{"type":"function","name":"read","description":"read a file","parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}}],
		"tool_choice":"auto"
	}`
	rec := httptest.NewRecorder()
	srv.handleResponses(rec, responsesRequest(body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(upstreamBody, `"name":"read"`) {
		t.Errorf("tool was not forwarded upstream; body=%s", upstreamBody)
	}
	if !strings.Contains(upstreamBody, `"tool_choice":"auto"`) {
		t.Errorf("tool_choice was not forwarded upstream; body=%s", upstreamBody)
	}
	out := rec.Body.String()
	if !strings.Contains(out, `"type":"function_call"`) || !strings.Contains(out, `"name":"read"`) {
		t.Errorf("tool call not mapped to a Responses function_call item:\n%s", out)
	}
	if !strings.Contains(out, "response.function_call_arguments.delta") {
		t.Errorf("missing function_call_arguments.delta event:\n%s", out)
	}
	if !strings.Contains(out, "event: response.completed\n") {
		t.Errorf("missing terminal response.completed event:\n%s", out)
	}
}

// TestResponsesEndToEnd_Reasoning maps upstream reasoning_content onto a
// Responses reasoning item so the client can render the thinking stream.
func TestResponsesEndToEnd_Reasoning(t *testing.T) {
	srv := responsesTestServer(t, chatBackend(t,
		`{"choices":[{"message":{"role":"assistant","content":"done","reasoning_content":"let me think"}}],"usage":{"prompt_tokens":3,"completion_tokens":4}}`,
		nil))

	rec := httptest.NewRecorder()
	srv.handleResponses(rec, responsesRequest(`{"model":"gpt-5.6-terra","input":"think","stream":true}`))

	out := rec.Body.String()
	if !strings.Contains(out, `"type":"reasoning"`) {
		t.Errorf("reasoning_content not mapped to a reasoning item:\n%s", out)
	}
	if !strings.Contains(out, "response.reasoning_summary_text.delta") {
		t.Errorf("missing reasoning summary delta event:\n%s", out)
	}
	if !strings.Contains(out, `"delta":"let me think"`) {
		t.Errorf("reasoning text not delivered:\n%s", out)
	}
	if !strings.Contains(out, `"delta":"done"`) {
		t.Errorf("assistant text not delivered:\n%s", out)
	}
}

func TestForceNonStreaming(t *testing.T) {
	out, err := forceNonStreaming([]byte(`{"stream":true,"stream_options":{"include_usage":true},"model":"brick"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), `"stream":true`) {
		t.Errorf("stream flag not disabled: %s", out)
	}
	if strings.Contains(string(out), "stream_options") {
		t.Errorf("stream_options not removed: %s", out)
	}
}
