package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/regolo-ai/brick-SR1/apps/router/src/spatial-router/pkg/observability/logging"
)

const (
	upstreamMaxRetries = 3
	upstreamRetryWait  = 5 * time.Second
)

var errRetryableUpstream = errors.New("retryable upstream failure")

func isRetryableUpstreamErr(err error) bool { return errors.Is(err, errRetryableUpstream) }

func isModelFallbackStatus(code int) bool {
	// 401/403 are deliberately absent: they indict the credential, which the
	// next model would share, so the upstream response is forwarded unchanged.
	switch code {
	case http.StatusBadRequest, http.StatusNotFound,
		http.StatusRequestTimeout, http.StatusConflict, http.StatusTooManyRequests,
		500, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout, 529:
		return true
	default:
		return false
	}
}

// openAIUsage is the token usage envelope shared by OpenAI-compatible
// non-streaming responses and streaming SSE chunks. Only prompt/completion
// tokens are needed for economics tracking; other usage fields are ignored.
type openAIUsage struct {
	PromptTokens        int64 `json:"prompt_tokens"`
	CompletionTokens    int64 `json:"completion_tokens"`
	PromptTokensDetails struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

// splitOpenAIUsage converts OpenAI's inclusive prompt_tokens counter into the
// store's disjoint fresh/cache-read counters. Some compatible backends have
// emitted inconsistent details, so cached tokens are clamped to [0, prompt].
func splitOpenAIUsage(u openAIUsage) (fresh, cached, output int64) {
	prompt := u.PromptTokens
	if prompt < 0 {
		prompt = 0
	}
	cached = u.PromptTokensDetails.CachedTokens
	if cached < 0 {
		cached = 0
	}
	if cached > prompt {
		cached = prompt
	}
	output = u.CompletionTokens
	if output < 0 {
		output = 0
	}
	return prompt - cached, cached, output
}

type openAIUsageEnvelope struct {
	Usage openAIUsage `json:"usage"`
}

// injectStreamUsageOption ensures a streaming request body asks the
// OpenAI-compatible backend to emit a final usage-bearing SSE chunk. If the
// caller already set stream_options, it is left untouched. Non-JSON bodies
// are returned unchanged (best-effort — never blocks forwarding).
func injectStreamUsageOption(body []byte) []byte {
	var raw map[string]interface{}
	if err := json.Unmarshal(body, &raw); err != nil {
		return body // leave untouched if not valid JSON
	}
	if _, exists := raw["stream_options"]; exists {
		return body // caller already set it, don't override
	}
	raw["stream_options"] = map[string]bool{"include_usage": true}
	if rewritten, err := json.Marshal(raw); err == nil {
		return rewritten
	}
	return body
}

// recordEconomicsUsage records one request's token usage for model into the
// server's economics store, if both a store and a non-empty model are
// available. cacheCreationTokens/cacheReadTokens carry Anthropic prompt-cache
// counters (always 0 on the OpenAI-compatible path). Best-effort: never
// called when usage is entirely zero (an upstream response with no usage
// field parses to zero tokens). Shared by both the OpenAI-compatible (Regolo)
// and Anthropic passthrough forwarders.
func (s *Server) recordEconomicsUsage(model string, promptTokens, cacheCreationTokens, cacheReadTokens, completionTokens int64) {
	if s.economicsStore == nil || model == "" {
		return
	}
	if promptTokens == 0 && cacheCreationTokens == 0 && cacheReadTokens == 0 && completionTokens == 0 {
		return
	}
	s.economicsStore.RecordCachedUsage(model, promptTokens, cacheCreationTokens, cacheReadTokens, completionTokens)
}

// forwardToBackend forwards the request to the selected backend and streams
// the response back to the client. When maskModel is non-empty, the "model"
// field in the JSON response body is rewritten to hide the real backend model.
func (s *Server) forwardToBackend(w http.ResponseWriter, clientReq *http.Request, result *RoutingResult, maskModel ...string) {
	_ = s.forwardToBackendChecked(w, clientReq, result, false, maskModel...)
}

// forwardToBackendChecked is like forwardToBackend but can return a retryable
// upstream error without writing to the client when returnRetryable is true.
// This allows callers to fall back to another model before any response bytes
// are committed.
func (s *Server) forwardToBackendChecked(w http.ResponseWriter, clientReq *http.Request, result *RoutingResult, returnRetryable bool, maskModel ...string) error {
	started := result.AcceptedAt
	if started.IsZero() {
		started = time.Now().UTC()
	}
	providerStarted := time.Now()
	finish := func(status string, cause error, input, output *int64) {
		if s.callHistory == nil {
			return
		}
		source := result.RoutingSource
		if source == "" {
			source = "routed"
		}
		reasoning := result.ReasoningMode
		if reasoning == "" {
			reasoning = "default"
		}
		finished := time.Now().UTC()
		providerMS, overallMS := time.Since(providerStarted).Milliseconds(), finished.Sub(started).Milliseconds()
		record := callRecord{CallID: newBrickCallID(), StartedAt: started, FinishedAt: finished, Model: result.Model, ReasoningMode: reasoning, RoutingSource: source, Status: status, Error: sanitizeCallError(cause), InputTokens: input, OutputTokens: output, RoutingLatencyMS: result.RoutingLatencyMS, ProviderLatencyMS: &providerMS, OverallLatencyMS: &overallMS}
		applyRouteObservation(&record, result.Route)
		if err := s.callHistory.append(record); err != nil {
			logging.Warnf("Call history: append failed: %v", err)
		}
	}
	modelMask := ""
	if len(maskModel) > 0 {
		modelMask = maskModel[0]
	}
	// For streaming requests, ask the upstream to emit a final usage-bearing
	// SSE chunk so token counts can be tracked for economics purposes.
	if result.IsStreaming {
		result.ForwardBody = injectStreamUsageOption(result.ForwardBody)
	}
	// Build the upstream URL
	endpoint := result.ForwardEndpoint
	if !strings.HasPrefix(endpoint, "http") {
		endpoint = "http://" + endpoint
	}
	// Strip trailing slash from endpoint
	endpoint = strings.TrimRight(endpoint, "/")
	upstreamURL := endpoint + result.ForwardPath

	logging.Infof("Forwarding to backend: %s (streaming=%v, body_size=%d)",
		upstreamURL, result.IsStreaming, len(result.ForwardBody))

	// Create upstream request
	upstreamReq, err := http.NewRequestWithContext(
		clientReq.Context(),
		http.MethodPost,
		upstreamURL,
		strings.NewReader(string(result.ForwardBody)),
	)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("failed to create upstream request: %v", err))
		finish("failed", err, nil, nil)
		return nil
	}

	// Set standard headers
	upstreamReq.Header.Set("Content-Type", "application/json")

	// Apply headers from routing pipeline
	for key, value := range result.ForwardHeaders {
		// Skip pseudo-headers (Envoy-specific)
		if strings.HasPrefix(key, ":") {
			continue
		}
		// Skip internal routing headers
		if strings.HasPrefix(key, "x-vsr-") || key == "x-selected-model" {
			continue
		}
		upstreamReq.Header.Set(key, value)
	}

	// Never log credentials or token prefixes: even partial API keys are
	// sensitive and logs often leave the machine. Keep only the diagnostic
	// fact that credential propagation succeeded.
	if upstreamReq.Header.Get("Authorization") != "" {
		logging.Infof("Forwarding with authorization header")
	} else {
		logging.Warnf("Forwarding WITHOUT auth header — upstream will likely reject")
	}

	// Copy safe headers from original client request. Do not forward
	// Accept-Encoding: Go's transport handles compression and transparent
	// decompression; forwarding it can make us read raw compressed bytes.
	// OpenCode's gateways classify free-tier eligibility from the full session
	// header set the client sends (session id, project, client name, affinity);
	// forwarding only the session header makes free models fail with
	// FreeUsageLimitError even though the same request works direct.
	for _, safeHeader := range []string{"Accept", "User-Agent", "X-Opencode-Session", "X-Opencode-Session-Id", "X-Opencode-Parent-Session-Id", "X-Parent-Session-Id", "X-Session-Id", "X-Opencode-Project", "X-Opencode-Client", "X-Session-Affinity"} {
		if v := clientReq.Header.Get(safeHeader); v != "" {
			if upstreamReq.Header.Get(safeHeader) == "" {
				upstreamReq.Header.Set(safeHeader, v)
			}
		}
	}

	// Send upstream request with retry on transient failures.
	client := &http.Client{
		Timeout: 10 * time.Minute, // LLM reasoning requests can be very slow
	}

	var upstreamResp *http.Response
	var lastErr error
	for attempt := 1; attempt <= upstreamMaxRetries; attempt++ {
		// Recreate the request body reader for each attempt.
		upstreamReq.Body = io.NopCloser(strings.NewReader(string(result.ForwardBody)))

		upstreamResp, lastErr = client.Do(upstreamReq)
		if lastErr == nil {
			// Got a response — retry same upstream on transient overload/rate-limit.
			if upstreamResp.StatusCode == http.StatusServiceUnavailable ||
				upstreamResp.StatusCode == http.StatusGatewayTimeout ||
				upstreamResp.StatusCode == http.StatusTooManyRequests ||
				upstreamResp.StatusCode == http.StatusBadGateway {
				upstreamResp.Body.Close()
				lastErr = fmt.Errorf("upstream returned status %d", upstreamResp.StatusCode)
				upstreamResp = nil
			} else {
				break // got a final response
			}
		} else if errors.Is(lastErr, context.Canceled) {
			// Client disconnected — no point retrying.
			logging.Warnf("Client cancelled request, aborting upstream forward")
			writeError(w, http.StatusBadGateway, "client cancelled request")
			return nil
		}

		if attempt < upstreamMaxRetries {
			logging.Warnf("Upstream attempt %d/%d failed: %v — retrying in %v",
				attempt, upstreamMaxRetries, lastErr, upstreamRetryWait)
			time.Sleep(upstreamRetryWait)
		}
	}

	if lastErr != nil {
		logging.Errorf("Upstream request failed after %d attempts: %v", upstreamMaxRetries, lastErr)
		finish("failed", lastErr, nil, nil)
		if returnRetryable {
			return fmt.Errorf("%w: %v", errRetryableUpstream, lastErr)
		}
		writeError(w, http.StatusBadGateway, fmt.Sprintf("upstream request failed after %d attempts: %v", upstreamMaxRetries, lastErr))
		return nil
	}
	defer upstreamResp.Body.Close()

	logging.Infof("Upstream response: status=%d content-type=%s",
		upstreamResp.StatusCode, upstreamResp.Header.Get("Content-Type"))

	// For routed requests, allow model failover on model/provider-specific failures
	// before any bytes are written to the client.
	if returnRetryable && isModelFallbackStatus(upstreamResp.StatusCode) {
		b, _ := io.ReadAll(io.LimitReader(upstreamResp.Body, 4096))
		finish("failed", fmt.Errorf("upstream returned status %d", upstreamResp.StatusCode), nil, nil)
		return fmt.Errorf("%w: upstream returned status %d: %s", errRetryableUpstream, upstreamResp.StatusCode, strings.TrimSpace(string(b)))
	}

	// Check if this is a streaming response
	contentType := upstreamResp.Header.Get("Content-Type")
	isSSE := strings.Contains(contentType, "text/event-stream")

	var input, output *int64
	if isSSE {
		input, output = s.streamSSEResponse(w, upstreamResp, modelMask, result.Model)
	} else {
		input, output = s.forwardNonStreamingResponse(w, upstreamResp, modelMask, result.Model)
	}
	if upstreamResp.StatusCode >= 200 && upstreamResp.StatusCode < 300 {
		finish("completed", nil, input, output)

	} else {
		finish("failed", fmt.Errorf("upstream returned status %d", upstreamResp.StatusCode), input, output)
	}
	return nil
}

// streamSSEResponse streams an SSE response from the backend to the client.
// This is critical for chat completions with stream=true.
// When maskModel is non-empty, the "model" field in each SSE data chunk is
// rewritten to hide the real backend model name. The model argument (the real
// selected model) is used only to attribute token usage to the economics
// store; it never alters what is streamed to the client.
func (s *Server) streamSSEResponse(w http.ResponseWriter, upstreamResp *http.Response, maskModel, model string) (*int64, *int64) {
	// Set SSE headers
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Transfer-Encoding", "chunked")

	// Copy other safe response headers
	for _, h := range []string{"X-Request-Id", "Openai-Processing-Ms"} {
		if v := upstreamResp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}

	w.WriteHeader(upstreamResp.StatusCode)

	// Get flusher for streaming
	flusher, ok := w.(http.Flusher)
	if !ok {
		logging.Errorf("ResponseWriter does not support Flusher interface")
		return nil, nil
	}

	// Track the last usage seen across chunks; some backends emit usage in a
	// dedicated final chunk, so the last non-zero usage wins.
	var lastUsage openAIUsage

	// Stream SSE line-by-line so we can rewrite the model field in each chunk
	scanner := bufio.NewScanner(upstreamResp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024) // allow up to 1MB lines
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data: ") && line != "data: [DONE]" {
			payload := strings.TrimPrefix(line, "data: ")
			// Observe usage as a side-channel without altering the streamed line.
			var env openAIUsageEnvelope
			if err := json.Unmarshal([]byte(payload), &env); err == nil {
				if env.Usage.PromptTokens != 0 || env.Usage.CompletionTokens != 0 {
					lastUsage = env.Usage
				}
			}
			if maskModel != "" {
				line = "data: " + string(rewriteModelInResponseBody([]byte(payload), maskModel))
			}
		}
		fmt.Fprintf(w, "%s\n", line)
		flusher.Flush()
	}
	if err := scanner.Err(); err != nil {
		logging.Errorf("Error reading upstream SSE stream: %v", err)
	}

	fresh, cached, output := splitOpenAIUsage(lastUsage)
	s.recordEconomicsUsage(model, fresh, 0, cached, output)
	if lastUsage.PromptTokens == 0 && lastUsage.CompletionTokens == 0 {
		return nil, nil
	}
	input := fresh + cached
	return &input, &output
}

// forwardNonStreamingResponse forwards a non-streaming response from the backend.
// When maskModel is non-empty, the "model" field in the JSON response is rewritten.
// The model argument (the real selected model) is used only to attribute token
// usage to the economics store; it never alters the forwarded body.
func (s *Server) forwardNonStreamingResponse(w http.ResponseWriter, upstreamResp *http.Response, maskModel, model string) (*int64, *int64) {
	// Copy response headers (except Content-Length, which may change after rewrite)
	for key, values := range upstreamResp.Header {
		if maskModel != "" && strings.EqualFold(key, "Content-Length") {
			continue
		}
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}

	// Read full body so we can optionally rewrite the model field
	bodyBytes, err := io.ReadAll(upstreamResp.Body)
	if err != nil {
		logging.Errorf("Error reading upstream response body: %v", err)
		w.WriteHeader(upstreamResp.StatusCode)
		return nil, nil
	}

	// Observe usage as a side-channel before any rewriting; never blocks or
	// alters forwarding if the body has no usage field or isn't JSON.
	var env openAIUsageEnvelope
	var input, outputPtr *int64
	if jsonErr := json.Unmarshal(bodyBytes, &env); jsonErr == nil {
		fresh, cached, outputTokens := splitOpenAIUsage(env.Usage)
		s.recordEconomicsUsage(model, fresh, 0, cached, outputTokens)
		if env.Usage.PromptTokens != 0 || env.Usage.CompletionTokens != 0 {
			total := fresh + cached
			input = &total
			out := outputTokens
			outputPtr = &out
		}
	}

	if maskModel != "" {
		bodyBytes = rewriteModelInResponseBody(bodyBytes, maskModel)
	}

	w.WriteHeader(upstreamResp.StatusCode)
	if _, err := w.Write(bodyBytes); err != nil {
		logging.Errorf("Error writing response body to client: %v", err)
	}
	return input, outputPtr
}

// rewriteModelInResponseBody replaces the "model" field in a JSON body with newModel.
// Returns the original body unchanged if parsing fails or no "model" field exists.
func rewriteModelInResponseBody(body []byte, newModel string) []byte {
	var raw map[string]interface{}
	if err := json.Unmarshal(body, &raw); err != nil {
		return body
	}
	if _, ok := raw["model"]; ok {
		raw["model"] = newModel
		if rewritten, err := json.Marshal(raw); err == nil {
			return rewritten
		}
	}
	return body
}
