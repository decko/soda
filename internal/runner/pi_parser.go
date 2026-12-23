package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// PiEvent represents a single JSONL record from Pi's JSON mode.
//
// The first record is the session header ({"type":"session"}); the rest are
// session events: agent_start, turn_start, message_start, message_update,
// message_end, turn_end, agent_end, agent_settled, plus retry and compaction
// events. Pi's docs/json.md is the canonical reference.
type PiEvent struct {
	Type                  string                   `json:"type"`
	Message               *PiMessage               `json:"message"`
	Usage                 *PiUsage                 `json:"usage"`
	AssistantMessageEvent *PiAssistantMessageEvent `json:"assistantMessageEvent"`
	Aborted               *bool                    `json:"aborted"`
	WillRetry             *bool                    `json:"willRetry"`
	Success               *bool                    `json:"success"`
	FinalError            string                   `json:"finalError"`
	ErrorMessage          string                   `json:"errorMessage"`
	Error                 string                   `json:"error"`
	Attempt               int                      `json:"attempt"`
	MaxAttempts           int                      `json:"maxAttempts"`
}

// PiAssistantMessageEvent is the nested streaming update carried by
// message_update records. JSON mode omits the cumulative snapshots, so only the
// type, delta, and error fields are populated.
type PiAssistantMessageEvent struct {
	Type         string `json:"type"`
	ContentIndex int    `json:"contentIndex"`
	Delta        string `json:"delta"`
	Content      string `json:"content"`
	Reason       string `json:"reason"`
	Error        string `json:"error"`
	ID           string `json:"id"`
	ToolName     string `json:"toolName"`
}

// PiMessage is an AgentMessage as it appears on the wire. Content is either a
// plain string (system messages) or an array of content blocks (user and
// assistant messages).
type PiMessage struct {
	Role         string          `json:"role"`
	Content      json.RawMessage `json:"content"`
	Usage        *PiUsage        `json:"usage"`
	StopReason   string          `json:"stopReason"`
	ErrorMessage string          `json:"errorMessage"`
	Provider     string          `json:"provider"`
	Model        string          `json:"model"`
}

// PiContent is one content block inside a PiMessage.
type PiContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
	Name string `json:"name"`
}

// PiUsage holds token and cost data Pi reports for an assistant message.
type PiUsage struct {
	Input       int64   `json:"input"`
	Output      int64   `json:"output"`
	CacheRead   int64   `json:"cacheRead"`
	CacheWrite  int64   `json:"cacheWrite"`
	TotalTokens int64   `json:"totalTokens"`
	Cost        *PiCost `json:"cost"`
}

// PiCost holds the cost breakdown Pi computes from its model catalog.
type PiCost struct {
	Total float64 `json:"total"`
}

// PiStreamResult holds the accumulated result of parsing a Pi JSONL stream.
type PiStreamResult struct {
	Output      json.RawMessage // structured result extracted from the final assistant text
	RawText     string          // final assistant text
	CostUSD     float64
	TokensIn    int64
	TokensOut   int64
	CacheTokens int64
	Turns       int
}

// Text returns the concatenated text blocks of a message.
func (m *PiMessage) Text() string {
	if m == nil || len(m.Content) == 0 {
		return ""
	}
	trimmed := bytes.TrimSpace(m.Content)
	if len(trimmed) == 0 {
		return ""
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err == nil {
			return text
		}
		return ""
	}

	var blocks []PiContent
	if err := json.Unmarshal(trimmed, &blocks); err != nil {
		return ""
	}
	var parts []string
	for _, block := range blocks {
		if block.Type == "text" && block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "")
}

// ParsePiStream parses a JSONL byte stream from Pi's --mode json and
// accumulates usage, cost, and the final assistant text. onChunk is called for
// each streamed text delta; it may be nil.
func ParsePiStream(data []byte, onChunk func(string)) (*PiStreamResult, error) {
	result := &PiStreamResult{}
	var finalText string
	var streamedText strings.Builder

	scanner := newLineScanner(bytes.NewReader(data))

	var lastErr error
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}

		var event PiEvent
		if err := json.Unmarshal(line, &event); err != nil {
			// Skip non-JSON lines: diagnostics belong on stderr, but tolerate
			// the occasional stray line on stdout.
			continue
		}

		switch event.Type {
		case "message_update":
			update := event.AssistantMessageEvent
			if update == nil {
				continue
			}
			switch update.Type {
			case "text_delta":
				if update.Delta != "" {
					streamedText.WriteString(update.Delta)
					if onChunk != nil {
						onChunk(update.Delta)
					}
				}
			case "error":
				lastErr = preferPiError(lastErr, piErrorFromMessage(update.Error))
			}

		case "message_end":
			msg := event.Message
			if msg == nil {
				continue
			}
			if msg.Role != "assistant" {
				continue
			}
			// message_end is authoritative: replace any streamed partial.
			if text := msg.Text(); text != "" {
				finalText = text
			}
			if msg.Usage != nil {
				result.TokensIn += msg.Usage.Input
				result.TokensOut += msg.Usage.Output
				result.CacheTokens += msg.Usage.CacheRead + msg.Usage.CacheWrite
				if msg.Usage.Cost != nil {
					result.CostUSD += msg.Usage.Cost.Total
				}
			}
			switch msg.StopReason {
			case "error":
				// Pi's normal loop reports provider failures as a failed
				// assistant turn, not as message_update error events. Keep
				// infra failures retryable: classify before treating the turn
				// as a semantic failure.
				message := msg.ErrorMessage
				if message == "" {
					message = "assistant turn failed"
				}
				lastErr = preferPiError(lastErr, piErrorFromMessage(message))
			case "aborted":
				lastErr = preferPiError(lastErr, &SemanticError{Message: "pi: run aborted"})
			default:
				// A completed assistant turn supersedes earlier transient
				// failures: Pi retries provider errors internally. Never
				// clear a fatal credential/config error.
				if !piIsFatal(lastErr) {
					lastErr = nil
				}
			}

		case "turn_end":
			result.Turns++

		case "auto_retry_end":
			if event.Success != nil && !*event.Success {
				message := event.FinalError
				if message == "" {
					message = "provider retry failed"
				}
				lastErr = preferPiError(lastErr, piErrorFromMessage(message))
			}

		case "agent_settled":
			if event.Aborted != nil && *event.Aborted {
				lastErr = preferPiError(lastErr, &SemanticError{Message: "pi: run aborted before settling"})
			}

		case "error":
			lastErr = preferPiError(lastErr, piErrorFromMessage(event.Error))
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, &ParseError{Err: fmt.Errorf("pi: scan stream: %w", err)}
	}

	if lastErr != nil {
		return nil, lastErr
	}

	if finalText == "" {
		finalText = streamedText.String()
	}
	result.RawText = finalText

	// Pi has no --json-schema and no result envelope: the structured output is
	// the JSON object the agent was told to emit in its final message.
	if result.RawText != "" {
		trimmed := strings.TrimSpace(result.RawText)
		if extracted := extractJSONFromText(trimmed); extracted != nil {
			result.Output = extracted
		} else if json.Valid([]byte(trimmed)) {
			result.Output = json.RawMessage(trimmed)
		}
	}

	return result, nil
}

// ValidatePiOutput checks that the structured output satisfies the required
// fields declared in the output schema. It parses the schema's "required"
// array and verifies each key exists in the output JSON object.
func ValidatePiOutput(output json.RawMessage, schemaJSON string) error {
	if len(output) == 0 {
		return &ParseError{Err: fmt.Errorf("pi: empty structured output")}
	}

	if schemaJSON == "" {
		return nil
	}

	// Extract the "required" array from the schema.
	var schema struct {
		Required []string `json:"required"`
	}
	if err := json.Unmarshal([]byte(schemaJSON), &schema); err != nil {
		// Schema itself is invalid — not the agent's fault.
		return nil
	}

	if len(schema.Required) == 0 {
		return nil
	}

	// Parse the output as a generic map to check for required keys.
	var outputMap map[string]json.RawMessage
	if err := json.Unmarshal(output, &outputMap); err != nil {
		return &ParseError{Err: fmt.Errorf("pi: output is not a JSON object: %w", err)}
	}

	var missing []string
	for _, key := range schema.Required {
		if _, ok := outputMap[key]; !ok {
			missing = append(missing, key)
		}
	}

	if len(missing) > 0 {
		return &ParseError{
			Err: fmt.Errorf("pi: output missing required fields: %s", strings.Join(missing, ", ")),
		}
	}

	return nil
}

// piAuthError reports whether a Pi error message describes an authentication or
// authorization failure. Those are never fixed by retrying.
func piAuthError(message string) bool {
	lower := strings.ToLower(message)
	patterns := []string{"invalid api key", "invalid_api_key", "unauthorized", "401:", "401 unauthorized", "authentication failed", "authentication required"}
	for _, pattern := range patterns {
		if strings.Contains(lower, pattern) {
			return true
		}
	}
	return false
}

// piFatalConfigError reports credential/configuration failures that Pi can
// report in stream events too. They must fail fast like the exit classifier
// rather than becoming retryable prompt rewrites.
func piFatalConfigError(message string) bool {
	if piAuthError(message) {
		return true
	}
	lower := strings.ToLower(message)
	for _, pattern := range []string{
		"no api key found", "no models available", "credentials_not_configured",
		"unknown provider", "provider_not_found",
		"unknown model", "model not found", "no model",
		"auth checks require",
	} {
		if strings.Contains(lower, pattern) {
			return true
		}
	}
	return false
}

// piFatalError is a non-retryable credential or configuration failure. It is
// deliberately not a TransientError, ParseError or SemanticError: the pipeline
// treats it as uncategorized and fails fast without rewriting the prompt.
type piFatalError struct {
	message string
}

func (e *piFatalError) Error() string { return e.message }

func piIsFatal(err error) bool {
	var fe *piFatalError
	return errors.As(err, &fe)
}

// piErrorFromMessage classifies a Pi error string. Recognised infrastructure
// failures stay retryable; authentication failures are fatal (never retried);
// everything else is a semantic failure the pipeline can feed back to the model.
func piErrorFromMessage(message string) error {
	if message == "" {
		message = "unspecified agent error"
	}
	if piAuthError(message) {
		return &piFatalError{message: fmt.Sprintf("pi: provider rejected the credential: %s (check pi.api_key_helper/api_key_env, or run: pi auth login <provider>)", message)}
	}
	if piFatalConfigError(message) {
		return &piFatalError{message: fmt.Sprintf("pi: %s (check pi.provider/pi.model/pi.agent_dir and credential configuration)", message)}
	}
	if reason := classifyPiError(message); reason != "unknown" {
		return &TransientError{Reason: reason, Err: fmt.Errorf("pi: %s", message)}
	}
	return &SemanticError{Message: "pi: " + message}
}

// preferPiError keeps a fatal classification over everything else, and a
// transient classification when a later semantic or parse error describes the
// same failure. Pi's retry loop can emit both for one fault
// (auto_retry_end{success:false} followed by a message_end with stopReason
// "error"), and the transient category is the one that schedules a retry
// instead of a prompt rewrite.
func preferPiError(current, next error) error {
	if current == nil {
		return next
	}
	if next == nil {
		return current
	}
	if piIsFatal(current) {
		return current
	}
	if piIsFatal(next) {
		return next
	}
	var currentTransient *TransientError
	if errors.As(current, &currentTransient) {
		var nextTransient *TransientError
		if !errors.As(next, &nextTransient) {
			return current
		}
	}
	return next
}

// classifyPiError maps Pi error messages to transient error reason categories.
func classifyPiError(msg string) string {
	lower := strings.ToLower(msg)

	patterns := []struct {
		substrings []string
		reason     string
	}{
		{[]string{"rate limit", " 429", "too many requests"}, "rate_limit"},
		{[]string{"timeout", " 504", " 529"}, "timeout"},
		{[]string{"overloaded", " 500", " 502", " 503", "server error", "internal error"}, "overloaded"},
		{[]string{"connection refused", "econnrefused", "econnreset", "connection reset", "connection error"}, "connection"},
	}

	for _, pattern := range patterns {
		for _, sub := range pattern.substrings {
			if strings.Contains(lower, sub) {
				return pattern.reason
			}
		}
	}

	return "unknown"
}
