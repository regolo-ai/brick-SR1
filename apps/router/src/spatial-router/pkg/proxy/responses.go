package proxy

// OpenAI Responses API entry point for non-Codex clients (OpenCode, legacy
// Codex deployments).
//
// When the Codex router is enabled the native transport in codex_responses.go
// handles the request. Otherwise the Brick router core only understands Chat
// Completions, so this adapter converts at the edges:
//
//  1. codextransport.PrepareChat rewrites the Responses request (instructions,
//     input, tools, tool_choice, reasoning, max_output_tokens, ...) into a Chat
//     Completions body and keeps a tool-identity registry for the reverse map.
//  2. The core (handleBrickRequest) routes and forwards the request upstream.
//     The upstream call is always non-streaming: we read the full Chat JSON and
//     synthesize the Responses payload from it.
//  3. codextransport.ResponsesFromChatJSON maps message text, reasoning_content
//     and tool_calls back onto Responses items, emitting either a JSON object or
//     the full semantic SSE sequence. Because it shares the Codex transport's
//     mapping, tools and reasoning behave identically on both paths.
//
// This replaces an earlier adapter that dropped tools/tool_choice entirely and
// read only choices[0].message.content, which left agents unable to call tools
// and produced empty assistant turns whenever the model replied with reasoning
// or a tool call.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"

	"github.com/regolo-ai/brick-SR1/apps/router/src/spatial-router/pkg/codextransport"
	"github.com/regolo-ai/brick-SR1/apps/router/src/spatial-router/pkg/headers"
)

// handleResponses adapts POST /v1/responses to the Chat Completions router core.
func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	if s.cfg != nil && s.cfg.CodexRouter.Enabled {
		s.handleCodexResponses(w, r)
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.cfg == nil || !s.cfg.Brick.Enabled {
		writeError(w, http.StatusBadRequest, "Brick gateway is not enabled")
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBodySize))
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("reading request body: %v", err))
		return
	}
	defer r.Body.Close()
	if len(body) == 0 {
		writeError(w, http.StatusBadRequest, "empty request body")
		return
	}
	if len(body) >= maxRequestBodySize {
		writeError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("request body too large (max %d bytes)", maxRequestBodySize))
		return
	}

	// Convert the whole Responses request (input, tools, reasoning, ...) into a
	// Chat Completions body and retain the tool registry for the reverse map.
	adapted, err := codextransport.PrepareChat(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid Responses request: %v", err))
		return
	}

	var requested struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(body, &requested)

	// Force a non-streaming upstream call: the core then returns a single JSON
	// object we can translate in full.
	chatBytes, err := forceNonStreaming(adapted.Body)
	if err != nil {
		writeError(w, http.StatusInternalServerError, fmt.Sprintf("building chat request: %v", err))
		return
	}
	var chatDoc struct {
		Messages []json.RawMessage `json:"messages"`
	}
	_ = json.Unmarshal(chatBytes, &chatDoc)
	if len(chatDoc.Messages) == 0 {
		writeError(w, http.StatusBadRequest, "Responses request has no input content")
		return
	}

	// Delegate to the Chat Completions core in-process. The recorder captures
	// the core's JSON response without touching the real client writer.
	innerReq := r.Clone(r.Context())
	innerReq.Body = io.NopCloser(bytes.NewReader(chatBytes))
	innerReq.ContentLength = int64(len(chatBytes))
	innerReq.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.handleBrickRequest(rec, innerReq)

	if rec.Code != http.StatusOK {
		// Surface the core's error verbatim (already OpenAI-shaped JSON).
		for k, vs := range rec.Header() {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
		return
	}

	selectedModel := rec.Header().Get(headers.VSRSelectedModel)
	if err := codextransport.ResponsesFromChatJSON(w, adapted, rec.Body.Bytes(), selectedModel, requested.Stream); err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("unsupported upstream response: %v", err))
	}
}

// forceNonStreaming returns the adapted Chat body with streaming disabled and
// any stream_options removed, so the core returns one JSON object.
func forceNonStreaming(chat []byte) ([]byte, error) {
	var doc map[string]any
	if err := json.Unmarshal(chat, &doc); err != nil {
		return nil, err
	}
	doc["stream"] = false
	delete(doc, "stream_options")
	return json.Marshal(doc)
}
