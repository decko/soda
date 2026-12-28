package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestParsePiStreamFromFixture exercises the parser against
// testdata/pi-stream.jsonl, a hand-authored minimal stream rather than a real
// Pi capture; see testdata/README.md.
func TestParsePiStreamFromFixture(t *testing.T) {
	data, err := os.ReadFile("testdata/pi-stream.jsonl")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	var chunks []string
	result, err := ParsePiStream(data, func(chunk string) {
		chunks = append(chunks, chunk)
	})
	if err != nil {
		t.Fatalf("ParsePiStream: %v", err)
	}

	// Structured output is the JSON object from the final assistant message.
	var output struct {
		TasksCompleted []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"tasks_completed"`
		Summary string `json:"summary"`
	}
	if err := json.Unmarshal(result.Output, &output); err != nil {
		t.Fatalf("output is not the expected JSON object: %v (raw=%q)", err, string(result.Output))
	}
	if output.Summary != "Implemented the change" {
		t.Errorf("summary = %q, want %q", output.Summary, "Implemented the change")
	}
	if len(output.TasksCompleted) != 1 || output.TasksCompleted[0].Status != "done" {
		t.Errorf("tasks_completed = %+v, want one done task", output.TasksCompleted)
	}

	// RawText is the final assistant text, not every intermediate turn.
	if strings.Contains(result.RawText, "Reading the ticket") {
		t.Errorf("RawText should be the final assistant message, got %q", result.RawText)
	}
	if !strings.Contains(result.RawText, `"summary":"Implemented the change"`) {
		t.Errorf("RawText = %q, want final assistant JSON", result.RawText)
	}

	// Usage is summed across assistant messages (two turns).
	if result.TokensIn != 3600 {
		t.Errorf("TokensIn = %d, want 3600", result.TokensIn)
	}
	if result.TokensOut != 210 {
		t.Errorf("TokensOut = %d, want 210", result.TokensOut)
	}
	if result.CacheTokens != 1800 {
		t.Errorf("CacheTokens = %d, want 1800", result.CacheTokens)
	}
	if math.Abs(result.CostUSD-0.01449) > 1e-9 {
		t.Errorf("CostUSD = %v, want 0.01449", result.CostUSD)
	}
	if result.Turns != 2 {
		t.Errorf("Turns = %d, want 2", result.Turns)
	}

	// Text deltas are streamed to the caller.
	if len(chunks) != 2 {
		t.Fatalf("onChunk called %d times, want 2: %v", len(chunks), chunks)
	}
	if chunks[0] != "Reading the ticket" {
		t.Errorf("first chunk = %q", chunks[0])
	}
}

func TestParsePiStream(t *testing.T) {
	t.Run("empty_stream_returns_empty_result", func(t *testing.T) {
		result, err := ParsePiStream(nil, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result.Output != nil || result.RawText != "" || result.Turns != 0 {
			t.Errorf("expected empty result, got %+v", result)
		}
	})

	t.Run("skips_non_json_lines", func(t *testing.T) {
		stream := "not json\n" +
			`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}],"usage":{"input":1,"output":2,"cost":{"total":0.5}}}}` + "\n"
		result, err := ParsePiStream([]byte(stream), nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(result.Output) != `{"ok":true}` {
			t.Errorf("Output = %s", result.Output)
		}
		if result.CostUSD != 0.5 {
			t.Errorf("CostUSD = %v, want 0.5", result.CostUSD)
		}
	})

	t.Run("message_end_replaces_streamed_partial", func(t *testing.T) {
		stream := `{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"partial {"}}` + "\n" +
			`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}],"stopReason":"stop"}}` + "\n"
		result, err := ParsePiStream([]byte(stream), nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result.RawText != `{"ok":true}` {
			t.Errorf("RawText = %q, want authoritative message_end text", result.RawText)
		}
		if string(result.Output) != `{"ok":true}` {
			t.Errorf("Output = %s", result.Output)
		}
	})

	t.Run("uses_streamed_text_when_message_end_missing", func(t *testing.T) {
		stream := `{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"{\"ok\""}}` + "\n" +
			`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":":true}"}}` + "\n"
		result, err := ParsePiStream([]byte(stream), nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(result.Output) != `{"ok":true}` {
			t.Errorf("Output = %s, want extracted JSON", result.Output)
		}
	})

	t.Run("ignores_non_assistant_messages", func(t *testing.T) {
		stream := `{"type":"message_end","message":{"role":"user","content":[{"type":"text","text":"{\"user\":true}"}],"usage":{"input":5,"output":6}}}` + "\n"
		result, err := ParsePiStream([]byte(stream), nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result.RawText != "" || result.Output != nil {
			t.Errorf("user message must not become the result: %+v", result)
		}
		if result.TokensIn != 0 {
			t.Errorf("user message usage must not count: %d", result.TokensIn)
		}
	})

	t.Run("transient_error_event", func(t *testing.T) {
		stream := `{"type":"error","error":"429 too many requests"}` + "\n"
		_, err := ParsePiStream([]byte(stream), nil)
		var te *TransientError
		if !errors.As(err, &te) {
			t.Fatalf("expected TransientError, got %v", err)
		}
		if te.Reason != "rate_limit" {
			t.Errorf("Reason = %q, want rate_limit", te.Reason)
		}
	})

	t.Run("assistant_stop_reason_error_is_semantic", func(t *testing.T) {
		stream := `{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"provider refused"}}` + "\n"
		_, err := ParsePiStream([]byte(stream), nil)
		var se *SemanticError
		if !errors.As(err, &se) {
			t.Fatalf("expected SemanticError, got %v", err)
		}
		if !strings.Contains(se.Message, "provider refused") {
			t.Errorf("Message = %q", se.Message)
		}
	})

	t.Run("failed_turn_with_infra_reason_is_transient", func(t *testing.T) {
		// Pi reports provider failures as a failed assistant turn; a 429 must
		// stay retryable instead of turning into a prompt-rewrite retry.
		stream := `{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"429 rate limit exceeded"}}` + "\n"
		_, err := ParsePiStream([]byte(stream), nil)
		var te *TransientError
		if !errors.As(err, &te) {
			t.Fatalf("expected TransientError, got %v", err)
		}
		if te.Reason != "rate_limit" {
			t.Errorf("Reason = %q, want rate_limit", te.Reason)
		}
	})

	t.Run("retry_failure_is_not_downgraded_by_trailing_error_turn", func(t *testing.T) {
		// Real ordering: auto_retry_end reports the final transport failure,
		// then the loop closes with a message_end stopReason error.
		stream := `{"type":"auto_retry_end","attempt":3,"maxAttempts":3,"success":false,"finalError":"529 overloaded"}` + "\n" +
			`{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"request failed"}}` + "\n"
		_, err := ParsePiStream([]byte(stream), nil)
		var te *TransientError
		if !errors.As(err, &te) {
			t.Fatalf("expected TransientError, got %v", err)
		}
	})

	t.Run("real_connection_failure_sequence_is_transient", func(t *testing.T) {
		// Captured from pi 1.8.0 against an unreachable endpoint: the failed
		// turn precedes the automatic retries and their final failure.
		stream := `{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"Connection error.: connect ECONNREFUSED 127.0.0.1:8765"}}` + "\n" +
			`{"type":"auto_retry_start","attempt":1,"maxAttempts":3,"delayMs":2000,"errorMessage":"Connection error.: connect ECONNREFUSED 127.0.0.1:8765"}` + "\n" +
			`{"type":"auto_retry_end","success":false,"attempt":3,"finalError":"Connection error.: connect ECONNREFUSED 127.0.0.1:8765"}` + "\n"
		_, err := ParsePiStream([]byte(stream), nil)
		var te *TransientError
		if !errors.As(err, &te) {
			t.Fatalf("expected TransientError, got %v", err)
		}
		if te.Reason != "connection" {
			t.Errorf("Reason = %q, want connection", te.Reason)
		}
	})

	t.Run("auth_failure_is_not_retryable", func(t *testing.T) {
		// Real 401 body from a provider with a rejected key.
		stream := `{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"401: {\"message\":\"invalid api key\",\"type\":\"invalid_request_error\"}"}}` + "\n"
		_, err := ParsePiStream([]byte(stream), nil)
		if err == nil {
			t.Fatal("expected an error")
		}
		var te *TransientError
		var se *SemanticError
		if errors.As(err, &te) || errors.As(err, &se) {
			t.Fatalf("auth failure must not be retryable, got %v", err)
		}
		if !strings.Contains(err.Error(), "rejected the credential") {
			t.Errorf("error should explain the credential problem: %v", err)
		}
	})

	t.Run("auto_retry_end_auth_is_fatal", func(t *testing.T) {
		stream := `{"type":"auto_retry_end","success":false,"attempt":3,"finalError":"401: invalid api key"}` + "\n"
		_, err := ParsePiStream([]byte(stream), nil)
		if err == nil || !piIsFatal(err) {
			t.Fatalf("expected fatal auth error, got %v", err)
		}
		var te *TransientError
		var se *SemanticError
		if errors.As(err, &te) || errors.As(err, &se) {
			t.Fatalf("auth failure must not be retryable, got %v", err)
		}
		if !strings.Contains(err.Error(), "rejected the credential") {
			t.Errorf("error should explain the credential problem: %v", err)
		}
	})

	t.Run("auto_retry_end_unknown_is_not_transient", func(t *testing.T) {
		stream := `{"type":"auto_retry_end","success":false,"attempt":3,"finalError":"something unexpected"}` + "\n"
		_, err := ParsePiStream([]byte(stream), nil)
		if err == nil {
			t.Fatal("expected an error")
		}
		var te *TransientError
		if errors.As(err, &te) {
			t.Fatalf("exhausted retries must not be transient with reason unknown: %v", err)
		}
	})

	t.Run("fatal_auth_error_survives_later_completion", func(t *testing.T) {
		stream := `{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"401 invalid api key"}}` + "\n" +
			`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}],"stopReason":"stop"}}` + "\n"
		_, err := ParsePiStream([]byte(stream), nil)
		if err == nil || !piIsFatal(err) {
			t.Fatalf("fatal auth error must survive a later completed turn, got %v", err)
		}
	})

	t.Run("fatal_auth_error_outranks_prior_transient", func(t *testing.T) {
		stream := `{"type":"auto_retry_end","success":false,"attempt":3,"finalError":"529 overloaded"}` + "\n" +
			`{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":"401 invalid api key"}}` + "\n"
		_, err := ParsePiStream([]byte(stream), nil)
		if err == nil || !piIsFatal(err) {
			t.Fatalf("fatal auth error must outrank transient, got %v", err)
		}
	})

	t.Run("fatal_config_strings_are_fatal", func(t *testing.T) {
		messages := []string{
			"No API key found for anthropic.",
			"No models available. Use /login to log into a provider via OAuth or API key.",
			"credentials_not_configured",
			`Unknown provider "notreal".`,
			"Unknown model foo/bar",
		}
		for _, msg := range messages {
			stream := fmt.Sprintf(`{"type":"message_end","message":{"role":"assistant","content":[],"stopReason":"error","errorMessage":%q}}`, msg) + "\n"
			_, err := ParsePiStream([]byte(stream), nil)
			if err == nil || !piIsFatal(err) {
				t.Errorf("message %q: expected fatal config error, got %v", msg, err)
			}
		}
	})

	t.Run("multi_megabyte_line_is_parsed", func(t *testing.T) {
		// agent_end embeds the whole message array; a write tool call embeds
		// file contents. Lines above 1 MiB are normal on real runs.
		big := strings.Repeat("x", 2*1024*1024)
		stream := `{"type":"agent_end","messages":[{"role":"assistant","content":[{"type":"text","text":"` + big + `"}]}],"willRetry":false}` + "\n" +
			`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}],"stopReason":"stop"}}` + "\n"
		result, err := ParsePiStream([]byte(stream), nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(result.Output) != `{"ok":true}` {
			t.Errorf("Output = %s", result.Output)
		}
	})

	t.Run("completed_turn_clears_earlier_error", func(t *testing.T) {
		stream := `{"type":"message_update","assistantMessageEvent":{"type":"error","error":"rate limit"}}` + "\n" +
			`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}],"stopReason":"stop"}}` + "\n"
		result, err := ParsePiStream([]byte(stream), nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(result.Output) != `{"ok":true}` {
			t.Errorf("Output = %s", result.Output)
		}
	})

	t.Run("aborted_run_is_semantic", func(t *testing.T) {
		stream := `{"type":"agent_settled","aborted":true}` + "\n"
		_, err := ParsePiStream([]byte(stream), nil)
		var se *SemanticError
		if !errors.As(err, &se) {
			t.Fatalf("expected SemanticError, got %v", err)
		}
	})

	t.Run("no_json_object_leaves_output_empty", func(t *testing.T) {
		stream := `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"I could not do it."}]}}` + "\n"
		result, err := ParsePiStream([]byte(stream), nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if result.Output != nil {
			t.Errorf("Output = %s, want nil", result.Output)
		}
		if result.RawText != "I could not do it." {
			t.Errorf("RawText = %q", result.RawText)
		}
	})
}

func TestPiMessageText(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{"array_of_text_blocks", `[{"type":"text","text":"a"},{"type":"text","text":"b"}]`, "ab"},
		{"thinking_blocks_ignored", `[{"type":"thinking","thinking":"secret"},{"type":"text","text":"answer"}]`, "answer"},
		{"plain_string_content", `"system text"`, "system text"},
		{"empty_array", `[]`, ""},
		{"invalid_content", `{`, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := &PiMessage{Content: json.RawMessage(tt.content)}
			if got := msg.Text(); got != tt.want {
				t.Errorf("Text() = %q, want %q", got, tt.want)
			}
		})
	}

	var nilMsg *PiMessage
	if got := nilMsg.Text(); got != "" {
		t.Errorf("nil message Text() = %q", got)
	}
}

func TestValidatePiOutput(t *testing.T) {
	schema := `{"type":"object","required":["status","summary"]}`

	t.Run("passes_with_all_required_fields", func(t *testing.T) {
		output := json.RawMessage(`{"status":"ok","summary":"done"}`)
		if err := ValidatePiOutput(output, schema); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("fails_with_missing_required_field", func(t *testing.T) {
		output := json.RawMessage(`{"status":"ok"}`)
		err := ValidatePiOutput(output, schema)
		var pe *ParseError
		if !errors.As(err, &pe) {
			t.Fatalf("expected ParseError, got %v", err)
		}
		if !strings.Contains(pe.Error(), "summary") {
			t.Errorf("error should name the missing field: %v", err)
		}
	})

	t.Run("passes_with_empty_schema", func(t *testing.T) {
		if err := ValidatePiOutput(json.RawMessage(`{"a":1}`), ""); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("passes_with_no_required_fields_in_schema", func(t *testing.T) {
		if err := ValidatePiOutput(json.RawMessage(`{"a":1}`), `{"type":"object"}`); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("fails_with_empty_output", func(t *testing.T) {
		var pe *ParseError
		if err := ValidatePiOutput(nil, schema); !errors.As(err, &pe) {
			t.Fatalf("expected ParseError, got %v", err)
		}
	})

	t.Run("passes_with_invalid_schema_json", func(t *testing.T) {
		if err := ValidatePiOutput(json.RawMessage(`{"a":1}`), `{`); err != nil {
			t.Errorf("invalid schema must not blame the agent: %v", err)
		}
	})
}

func TestMapPiToolName(t *testing.T) {
	tests := map[string]string{
		"Read":        "read",
		"Write":       "write",
		"Edit":        "edit",
		"Glob":        "find",
		"Grep":        "grep",
		"Bash":        "bash",
		"Search":      "grep",
		"Read(file)":  "read",
		"Bash(git:*)": "bash",
		"read":        "read",
		"WebFetch":    "webfetch",
	}
	for input, want := range tests {
		t.Run(input, func(t *testing.T) {
			if got := MapPiToolName(input); got != want {
				t.Errorf("MapPiToolName(%q) = %q, want %q", input, got, want)
			}
		})
	}
}

func TestValidatePiPrompt(t *testing.T) {
	if err := ValidatePiPrompt(strings.Repeat("x", piMaxPromptBytes)); err != nil {
		t.Errorf("prompt at limit must be accepted: %v", err)
	}
	err := ValidatePiPrompt(strings.Repeat("x", piMaxPromptBytes+1))
	if err == nil || !strings.Contains(err.Error(), "per-argument") {
		t.Fatalf("oversized prompt must fail with the OS limit message, got %v", err)
	}
	if err := ValidatePiPrompt("@" + strings.Repeat("x", piMaxPromptBytes-2)); err != nil {
		t.Errorf("@ prompt at boundary must be accepted: %v", err)
	}
	if err := ValidatePiPrompt("@" + strings.Repeat("x", piMaxPromptBytes-1)); err == nil {
		t.Error("@ prompt one byte over must be rejected")
	}
}

func TestValidatePiModelOverride(t *testing.T) {
	if err := ValidatePiModelOverride(RunOpts{Model: "openrouter/foo"}, PiSettings{Provider: "anthropic", Model: "claude-sonnet-4-6"}); err == nil {
		t.Error("expected provider mismatch error")
	}
	if err := ValidatePiModelOverride(RunOpts{Model: "claude-opus"}, PiSettings{Provider: "anthropic", Model: "claude-sonnet-4-6"}); err != nil {
		t.Errorf("same-provider override should pass: %v", err)
	}
	if err := ValidatePiModelOverride(RunOpts{Model: "anthropic/bar"}, PiSettings{Model: "openrouter/foo", APIKey: "sk"}); err == nil {
		t.Error("expected cross-provider override with bound key to fail")
	}
	if err := ValidatePiModelOverride(RunOpts{Model: "openrouter/bar"}, PiSettings{Model: "openrouter/foo", APIKey: "sk"}); err != nil {
		t.Errorf("same-provider override with bound key should pass: %v", err)
	}
}

func TestClassifyPiScanError(t *testing.T) {
	oversize := classifyPiScanError(bufio.ErrTooLong)
	var pe *ParseError
	if errors.As(oversize, &pe) {
		t.Error("oversized line must not be a retryable ParseError")
	}
	readErr := classifyPiScanError(io.ErrUnexpectedEOF)
	if !errors.As(readErr, &pe) {
		t.Errorf("read error should remain ParseError, got %v", readErr)
	}
}

func TestPiWidenedTools(t *testing.T) {
	got := PiWidenedTools([]string{"Read", "Bash(git:*)", "Grep", "Read(file)", "mcp__x__y(z)"})
	if strings.Join(got, ",") != "Bash(git:*),Read(file)" {
		t.Errorf("PiWidenedTools = %v", got)
	}
}

func TestPiTools(t *testing.T) {
	t.Run("maps_dedupes_and_drops_unsupported", func(t *testing.T) {
		mapped, dropped := PiTools([]string{"Read", "Bash(git:*)", "Grep", "Bash", "WebFetch", "Read(file)"})
		want := []string{"read", "bash", "grep"}
		if strings.Join(mapped, ",") != strings.Join(want, ",") {
			t.Errorf("mapped = %v, want %v", mapped, want)
		}
		if len(dropped) != 1 || dropped[0] != "WebFetch" {
			t.Errorf("dropped = %v, want [WebFetch]", dropped)
		}
	})

	t.Run("empty_input", func(t *testing.T) {
		mapped, dropped := PiTools(nil)
		if len(mapped) != 0 || len(dropped) != 0 {
			t.Errorf("mapped = %v, dropped = %v", mapped, dropped)
		}
	})
}

func TestResolvePiSettings(t *testing.T) {
	noEnv := func(string) string { return "" }
	envWith := func(values map[string]string) func(string) string {
		return func(key string) string { return values[key] }
	}
	helperReturning := func(key string) func(string) (string, error) {
		return func(string) (string, error) { return key + "\n", nil }
	}
	helperFailing := func(string) (string, error) {
		return "", errors.New("vault sealed")
	}

	t.Run("ambient_credentials_when_nothing_configured", func(t *testing.T) {
		settings, err := ResolvePiSettings(PiSettingsInput{Provider: "anthropic", Model: "claude-sonnet-4-6"}, noEnv, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if settings.APIKey != "" {
			t.Errorf("expected no resolved key, got %+v", settings)
		}
	})

	t.Run("api_key_env_is_resolved", func(t *testing.T) {
		settings, err := ResolvePiSettings(PiSettingsInput{
			Provider:  "anthropic",
			Model:     "claude-sonnet-4-6",
			APIKeyEnv: "MY_ANTHROPIC_KEY",
		}, envWith(map[string]string{"MY_ANTHROPIC_KEY": "test-key"}), nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if settings.APIKey != "test-key" {
			t.Errorf("APIKey = %q", settings.APIKey)
		}
	})

	t.Run("api_key_env_value_is_trimmed", func(t *testing.T) {
		const sentinel = "SECRETSENTINEL"
		settings, err := ResolvePiSettings(PiSettingsInput{
			Provider:  "anthropic",
			Model:     "claude-sonnet-4-6",
			APIKeyEnv: "  MY_ANTHROPIC_KEY  ",
		}, envWith(map[string]string{"MY_ANTHROPIC_KEY": " 	" + sentinel + "\n"}), nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if settings.APIKey != sentinel {
			t.Errorf("APIKey = %q, want trimmed key", settings.APIKey)
		}
	})

	t.Run("api_key_helper_is_executed", func(t *testing.T) {
		var received string
		settings, err := ResolvePiSettings(PiSettingsInput{
			Provider:     "openai",
			Model:        "gpt-5",
			APIKeyHelper: "/bin/fake-key-helper",
		}, noEnv, func(helper string) (string, error) {
			received = helper
			return "sk-openai-test\n", nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if received != "/bin/fake-key-helper" {
			t.Errorf("helper path = %q", received)
		}
		if settings.APIKey != "sk-openai-test" {
			t.Errorf("APIKey = %q", settings.APIKey)
		}
	})

	t.Run("helper_and_env_are_mutually_exclusive", func(t *testing.T) {
		_, err := ResolvePiSettings(PiSettingsInput{
			Provider:     "anthropic",
			Model:        "claude-sonnet-4-6",
			APIKeyHelper: "/bin/key",
			APIKeyEnv:    "SOME_KEY",
		}, noEnv, nil)
		if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
			t.Fatalf("expected mutual-exclusion error, got %v", err)
		}
	})

	t.Run("provider_requires_model", func(t *testing.T) {
		_, err := ResolvePiSettings(PiSettingsInput{Provider: "anthropic"}, noEnv, nil)
		if err == nil || !strings.Contains(err.Error(), "requires a model") {
			t.Fatalf("expected provider-requires-model error, got %v", err)
		}
	})

	t.Run("missing_env_var_is_an_error", func(t *testing.T) {
		_, err := ResolvePiSettings(PiSettingsInput{
			Provider:  "anthropic",
			Model:     "claude-sonnet-4-6",
			APIKeyEnv: "MISSING_KEY",
		}, noEnv, nil)
		if err == nil || !strings.Contains(err.Error(), "MISSING_KEY") {
			t.Fatalf("expected missing-env error, got %v", err)
		}
	})

	t.Run("whitespace_env_value_is_an_error", func(t *testing.T) {
		_, err := ResolvePiSettings(PiSettingsInput{
			Provider:  "anthropic",
			Model:     "claude-sonnet-4-6",
			APIKeyEnv: "PI_KEY",
		}, envWith(map[string]string{"PI_KEY": " 	\n"}), nil)
		if err == nil || !strings.Contains(err.Error(), "PI_KEY") {
			t.Fatalf("expected whitespace-only env value error, got %v", err)
		}
	})

	t.Run("blank_env_name_is_an_error", func(t *testing.T) {
		_, err := ResolvePiSettings(PiSettingsInput{
			Provider:  "anthropic",
			Model:     "claude-sonnet-4-6",
			APIKeyEnv: "  	 ",
		}, noEnv, nil)
		if err == nil || !strings.Contains(err.Error(), "api_key_env is blank") {
			t.Fatalf("expected blank api_key_env error, got %v", err)
		}
	})

	t.Run("invalid_env_name_is_an_error", func(t *testing.T) {
		_, err := ResolvePiSettings(PiSettingsInput{
			Provider:  "anthropic",
			Model:     "claude-sonnet-4-6",
			APIKeyEnv: "MY KEY",
		}, noEnv, nil)
		if err == nil || !strings.Contains(err.Error(), "not a valid environment variable name") {
			t.Fatalf("expected invalid env-name error, got %v", err)
		}
	})

	t.Run("empty_env_name_uses_ambient_credentials", func(t *testing.T) {
		settings, err := ResolvePiSettings(PiSettingsInput{
			Provider:  "anthropic",
			Model:     "claude-sonnet-4-6",
			APIKeyEnv: "",
		}, noEnv, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if settings.APIKey != "" {
			t.Errorf("expected ambient resolution for empty api_key_env, got %+v", settings)
		}
	})

	t.Run("blank_helper_is_an_error", func(t *testing.T) {
		_, err := ResolvePiSettings(PiSettingsInput{
			Provider:     "anthropic",
			Model:        "claude-sonnet-4-6",
			APIKeyHelper: "  	 ",
		}, noEnv, nil)
		if err == nil || !strings.Contains(err.Error(), "api_key_helper is blank") {
			t.Fatalf("expected blank helper error, got %v", err)
		}
	})

	t.Run("failing_helper_is_an_error", func(t *testing.T) {
		_, err := ResolvePiSettings(PiSettingsInput{
			Provider:     "anthropic",
			Model:        "claude-sonnet-4-6",
			APIKeyHelper: "/bin/key",
		}, noEnv, helperFailing)
		if err == nil || !strings.Contains(err.Error(), "vault sealed") {
			t.Fatalf("expected helper failure, got %v", err)
		}
	})

	t.Run("empty_helper_output_is_an_error", func(t *testing.T) {
		_, err := ResolvePiSettings(PiSettingsInput{
			Provider:     "anthropic",
			Model:        "claude-sonnet-4-6",
			APIKeyHelper: "/bin/key",
		}, noEnv, helperReturning(""))
		if err == nil || !strings.Contains(err.Error(), "no output") {
			t.Fatalf("expected empty-helper error, got %v", err)
		}
	})

	t.Run("helper_without_provider_needs_model", func(t *testing.T) {
		_, err := ResolvePiSettings(PiSettingsInput{
			APIKeyHelper: "/bin/key",
		}, noEnv, helperReturning("sk-test"))
		if err == nil || !strings.Contains(err.Error(), "needs pi.model") {
			t.Fatalf("expected model-required error, got %v", err)
		}
	})

	t.Run("extra_env_is_carried_through", func(t *testing.T) {
		settings, err := ResolvePiSettings(PiSettingsInput{
			Model:    "provider/model",
			ExtraEnv: map[string]string{"HTTPS_PROXY": "http://proxy:3128"},
		}, noEnv, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if settings.ExtraEnv["HTTPS_PROXY"] != "http://proxy:3128" {
			t.Errorf("ExtraEnv = %v", settings.ExtraEnv)
		}
	})
}

func TestBuildPiArgs(t *testing.T) {
	baseSettings := PiSettings{
		Provider: "anthropic",
		Model:    "claude-sonnet-4-6",
		AgentDir: "/home/user/.pi/agent",
	}

	t.Run("uses_json_mode_and_disables_soda_conflicting_discovery", func(t *testing.T) {
		args := BuildPiArgs(RunOpts{}, baseSettings, "")
		assertContainsArg(t, args, "--mode", "json")
		for _, required := range []string{"--no-session", "--no-context-files", "--no-skills", "--no-extensions", "--no-mcp"} {
			if !containsArg(args, required) {
				t.Errorf("args %v missing %s", args, required)
			}
		}
		// Flags that belong to other agents must never appear.
		for _, forbidden := range []string{"--print", "--output-format", "--allowed-tools", "--json-schema"} {
			if containsArg(args, forbidden) {
				t.Errorf("args %v must not contain %s", args, forbidden)
			}
		}
	})

	t.Run("provider_model_and_agent_dir", func(t *testing.T) {
		args := BuildPiArgs(RunOpts{}, baseSettings, "")
		assertContainsArg(t, args, "--provider", "anthropic")
		assertContainsArg(t, args, "--model", "claude-sonnet-4-6")
		assertContainsArg(t, args, "--agent-dir", "/home/user/.pi/agent")
	})

	t.Run("per_phase_model_overrides_runner_default", func(t *testing.T) {
		args := BuildPiArgs(RunOpts{Model: "anthropic/claude-opus-4-6"}, baseSettings, "")
		assertContainsArg(t, args, "--model", "anthropic/claude-opus-4-6")
	})

	t.Run("system_prompt_path", func(t *testing.T) {
		args := BuildPiArgs(RunOpts{}, baseSettings, "/tmp/prompt.md")
		assertContainsArg(t, args, "--system-prompt", "/tmp/prompt.md")
	})

	t.Run("tools_are_comma_joined", func(t *testing.T) {
		args := BuildPiArgs(RunOpts{AllowedTools: []string{"Read", "Glob", "Grep", "Bash(git:*)"}}, baseSettings, "")
		assertContainsArg(t, args, "--tools", "read,find,grep,bash")
	})

	t.Run("no_tools_flag_when_phase_declares_none", func(t *testing.T) {
		args := BuildPiArgs(RunOpts{}, baseSettings, "")
		if containsArg(args, "--tools") {
			t.Errorf("args %v must not set --tools when no tools are declared", args)
		}
	})

	t.Run("all_unsupported_tools_disable_defaults", func(t *testing.T) {
		args := BuildPiArgs(RunOpts{AllowedTools: []string{"WebFetch", "Task"}}, baseSettings, "")
		if !containsArg(args, "--no-tools") {
			t.Errorf("args %v should disable tools when nothing maps", args)
		}
		if containsArg(args, "--tools") {
			t.Errorf("args %v must not set --tools when nothing maps", args)
		}
	})

	t.Run("prompt_is_positional_after_separator", func(t *testing.T) {
		args := BuildPiArgs(RunOpts{UserPrompt: "--help"}, baseSettings, "")
		if len(args) < 2 {
			t.Fatalf("args too short: %v", args)
		}
		if args[len(args)-2] != "--" || args[len(args)-1] != "--help" {
			t.Errorf("args must end with -- <prompt>, got %v", args)
		}
	})

	t.Run("resolved_key_always_uses_runtime_override", func(t *testing.T) {
		settings := baseSettings
		settings.APIKey = "sk-test"
		args := BuildPiArgs(RunOpts{}, settings, "")
		assertContainsArg(t, args, "--api-key", "sk-test")
	})

	t.Run("prompt_starting_with_at_is_not_a_file_arg", func(t *testing.T) {
		args := BuildPiArgs(RunOpts{UserPrompt: "@alice please check"}, baseSettings, "")
		if len(args) < 2 {
			t.Fatalf("args too short: %v", args)
		}
		if args[len(args)-2] != "--" {
			t.Fatalf("prompt must follow the -- separator: %v", args)
		}
		if !strings.HasPrefix(args[len(args)-1], "\n@") {
			t.Errorf("prompt = %q, want a leading newline so Pi does not treat @ as a file", args[len(args)-1])
		}
	})
}

func TestPiSystemPromptSuffix(t *testing.T) {
	if got := PiSystemPromptSuffix(""); got != "" {
		t.Errorf("empty schema should append nothing, got %q", got)
	}

	schema := `{"type":"object","required":["status"]}`
	got := PiSystemPromptSuffix(schema)
	if !strings.Contains(got, "Output Schema") {
		t.Errorf("suffix missing header: %q", got)
	}
	if !strings.Contains(got, schema) {
		t.Errorf("suffix missing schema: %q", got)
	}
}

func TestPiProcessEnv(t *testing.T) {
	t.Run("merges_overrides_without_duplicating_keys", func(t *testing.T) {
		merged := mergeEnv([]string{"PATH=/usr/bin", "HOME=/home/user"}, map[string]string{"PATH": "/opt/bin"})
		count := 0
		for _, entry := range merged {
			if strings.HasPrefix(entry, "PATH=") {
				count++
				if entry != "PATH=/opt/bin" {
					t.Errorf("PATH = %q, want /opt/bin", entry)
				}
			}
		}
		if count != 1 {
			t.Errorf("PATH appears %d times, want 1", count)
		}
	})

	t.Run("pi_env_overrides_are_applied", func(t *testing.T) {
		env := piProcessEnv(PiSettings{
			ExtraEnv: map[string]string{"HTTP_PROXY": "http://proxy:3128"},
		})
		if !containsEnv(env, "HTTP_PROXY=http://proxy:3128") {
			t.Error("extra env missing")
		}
	})

	t.Run("resolved_key_is_not_exported", func(t *testing.T) {
		// The key travels on the command line so it outranks Pi's stored
		// credential; it must not also be sprayed into the environment.
		env := piProcessEnv(PiSettings{APIKey: "resolved"})
		if containsEnv(env, "ANTHROPIC_API_KEY=resolved") {
			t.Error("resolved key must not be exported by soda")
		}
	})
}

func TestPiProviderEnvVars(t *testing.T) {
	t.Run("uses_pi_canonical_provider_ids", func(t *testing.T) {
		tests := map[string]string{
			"moonshotai":    "MOONSHOT_API_KEY",
			"kimi-coding":   "KIMI_API_KEY",
			"opencode-go":   "OPENCODE_API_KEY",
			"zai-coding-cn": "ZAI_CODING_CN_API_KEY",
			"google":        "GEMINI_API_KEY",
		}
		for provider, want := range tests {
			vars := PiProviderEnvVars(provider)
			if len(vars) == 0 || vars[0] != want {
				t.Errorf("PiProviderEnvVars(%q) = %v, want first entry %q", provider, vars, want)
			}
		}
	})

	t.Run("rejects_invented_aliases", func(t *testing.T) {
		for _, provider := range []string{"gemini", "kimi", "moonshot", "zai-cn", "opencode-zen"} {
			if vars := PiProviderEnvVars(provider); vars != nil {
				t.Errorf("PiProviderEnvVars(%q) = %v; Pi does not accept this provider id", provider, vars)
			}
		}
	})

	t.Run("all_credential_vars_are_sorted_and_unique", func(t *testing.T) {
		vars := PiAllCredentialEnvVars()
		if len(vars) == 0 {
			t.Fatal("expected credential variables")
		}
		seen := make(map[string]bool, len(vars))
		for idx, name := range vars {
			if seen[name] {
				t.Errorf("%q duplicated", name)
			}
			seen[name] = true
			if idx > 0 && vars[idx-1] > name {
				t.Errorf("variables are not sorted: %q before %q", vars[idx-1], name)
			}
		}
	})
}

func TestClassifyPiExitError(t *testing.T) {
	settings := PiSettings{Provider: "anthropic", Model: "claude-sonnet-4-6"}

	t.Run("missing_credentials_is_not_retryable", func(t *testing.T) {
		err := classifyPiExitError(settings, errors.New("exit 1"), []byte("No API key found for anthropic.\n"))
		var te *TransientError
		if errors.As(err, &te) {
			t.Fatalf("credential failure must not be transient, got %v", err)
		}
		if !strings.Contains(err.Error(), "api_key_helper") || !strings.Contains(err.Error(), "pi auth login anthropic") {
			t.Errorf("error should be actionable: %v", err)
		}
	})

	t.Run("unknown_provider_is_not_retryable", func(t *testing.T) {
		// Exact stderr from pi 1.8.0.
		err := classifyPiExitError(settings, errors.New("exit 1"), []byte(`Error: Unknown provider "notreal". Use --list-models to see available providers/models.`+"\n"))
		var te *TransientError
		if errors.As(err, &te) {
			t.Fatalf("unknown provider must not be transient, got %v", err)
		}
		if !strings.Contains(err.Error(), "notreal") && !strings.Contains(err.Error(), "anthropic") {
			t.Errorf("error should name the provider: %v", err)
		}
	})

	t.Run("no_models_available_is_not_retryable", func(t *testing.T) {
		// Exact stderr from pi 1.8.0 when no provider has credentials.
		err := classifyPiExitError(settings, errors.New("exit 1"), []byte("No models available. Use /login to log into a provider via OAuth or API key.\n"))
		var te *TransientError
		if errors.As(err, &te) {
			t.Fatalf("no-models failure must not be transient, got %v", err)
		}
		if !strings.Contains(err.Error(), "pi auth login") {
			t.Errorf("error should suggest logging in: %v", err)
		}
	})

	t.Run("invalid_credential_is_not_retryable", func(t *testing.T) {
		err := classifyPiExitError(settings, errors.New("exit 1"), []byte(`Error: 401: {"message":"invalid api key"}`+"\n"))
		var te *TransientError
		if errors.As(err, &te) {
			t.Fatalf("401 must not be transient, got %v", err)
		}
		if !strings.Contains(err.Error(), "rejected the configured credential") {
			t.Errorf("error should explain the credential problem: %v", err)
		}
	})

	t.Run("rate_limit_is_transient", func(t *testing.T) {
		err := classifyPiExitError(settings, errors.New("exit 1"), []byte("429 Too Many Requests"))
		var te *TransientError
		if !errors.As(err, &te) {
			t.Fatalf("expected TransientError, got %v", err)
		}
		if te.Reason != "rate_limit" {
			t.Errorf("Reason = %q, want rate_limit", te.Reason)
		}
	})

	t.Run("unknown_stderr_is_transient_unknown", func(t *testing.T) {
		err := classifyPiExitError(settings, errors.New("exit 1"), []byte("something odd"))
		var te *TransientError
		if !errors.As(err, &te) {
			t.Fatalf("expected TransientError, got %v", err)
		}
		if te.Reason != "unknown" {
			t.Errorf("Reason = %q, want unknown", te.Reason)
		}
	})
}

func TestClassifyPiError(t *testing.T) {
	tests := map[string]string{
		"rate limit exceeded":                 "rate_limit",
		"HTTP 429":                            "rate_limit",
		"request timeout":                     "timeout",
		"HTTP 529":                            "timeout",
		"provider overloaded":                 "overloaded",
		"connection refused":                  "connection",
		"connect ECONNREFUSED 127.0.0.1:8765": "connection",
		"something unexpected":                "unknown",
	}
	for input, want := range tests {
		t.Run(want+"_"+input, func(t *testing.T) {
			if got := classifyPiError(input); got != want {
				t.Errorf("classifyPiError(%q) = %q, want %q", input, got, want)
			}
		})
	}
}

func TestPiLimitedBuffer(t *testing.T) {
	t.Run("truncates_at_limit", func(t *testing.T) {
		lb := &piLimitedBuffer{max: 10}
		lb.Write([]byte("hello"))
		lb.Write([]byte("world!"))

		if lb.Len() != 10 {
			t.Errorf("Len() = %d, want 10", lb.Len())
		}
		if !lb.overflow {
			t.Error("expected overflow to be true")
		}
		if string(lb.Bytes()) != "helloworld" {
			t.Errorf("Bytes() = %q, want %q", string(lb.Bytes()), "helloworld")
		}
	})

	t.Run("write_returns_full_length", func(t *testing.T) {
		lb := &piLimitedBuffer{max: 5}
		n, err := lb.Write([]byte("hello world"))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if n != 11 {
			t.Errorf("Write returned %d, want 11", n)
		}
		n, err = lb.Write([]byte("more data"))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if n != 9 {
			t.Errorf("Write returned %d, want 9", n)
		}
	})
}

// newLinkedWorktreeRepo creates a committed repository plus a linked worktree
// containing the given files, returning the worktree path.
func newLinkedWorktreeRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	base := t.TempDir()
	main := filepath.Join(base, "main")
	if err := os.MkdirAll(main, 0o755); err != nil {
		t.Fatalf("mkdir main: %v", err)
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = main
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init")
	runGit("config", "user.email", "test@example.com")
	runGit("config", "user.name", "Test")
	for name, content := range files {
		full := filepath.Join(main, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", name, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	runGit("add", ".")
	runGit("commit", "-m", "init")
	wt := filepath.Join(base, "wt")
	runGit("worktree", "add", wt)
	gitDirCmd := exec.Command("git", "-C", wt, "rev-parse", "--absolute-git-dir")
	gitDirOut, err := gitDirCmd.Output()
	if err != nil {
		t.Fatalf("rev-parse worktree git dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(strings.TrimSpace(string(gitDirOut)), "soda-managed"), []byte("managed by soda\n"), 0o644); err != nil {
		t.Fatalf("mark worktree managed: %v", err)
	}
	return wt
}

func TestRevertWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	dir := newLinkedWorktreeRepo(t, map[string]string{
		"file.txt":   "original",
		"staged.txt": "staged-original",
		".gitignore": "ignored.log\n",
	})
	testFile := filepath.Join(dir, "file.txt")
	stagedFile := filepath.Join(dir, "staged.txt")
	ignoredFile := filepath.Join(dir, "ignored.log")

	if err := os.WriteFile(testFile, []byte("modified"), 0o644); err != nil {
		t.Fatalf("modify file: %v", err)
	}
	untrackedFile := filepath.Join(dir, "agent-created.txt")
	if err := os.WriteFile(untrackedFile, []byte("scratch"), 0o644); err != nil {
		t.Fatalf("write untracked file: %v", err)
	}
	untrackedDir := filepath.Join(dir, "agent-dir")
	if err := os.MkdirAll(untrackedDir, 0o755); err != nil {
		t.Fatalf("mkdir untracked dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(untrackedDir, "nested.txt"), []byte("nested"), 0o644); err != nil {
		t.Fatalf("write nested file: %v", err)
	}
	if err := os.WriteFile(ignoredFile, []byte("keep me"), 0o644); err != nil {
		t.Fatalf("write ignored file: %v", err)
	}
	if err := os.WriteFile(stagedFile, []byte("staged-modified"), 0o644); err != nil {
		t.Fatalf("modify staged file: %v", err)
	}
	if out, err := exec.Command("git", "-C", dir, "add", "staged.txt").CombinedOutput(); err != nil {
		t.Fatalf("stage modified file: %v\n%s", err, out)
	}
	stagedNew := filepath.Join(dir, "staged-new.txt")
	if err := os.WriteFile(stagedNew, []byte("new"), 0o644); err != nil {
		t.Fatalf("write staged new file: %v", err)
	}
	if out, err := exec.Command("git", "-C", dir, "add", "staged-new.txt").CombinedOutput(); err != nil {
		t.Fatalf("stage new file: %v\n%s", err, out)
	}
	sodaState := filepath.Join(dir, ".soda", "state.json")
	if err := os.MkdirAll(filepath.Dir(sodaState), 0o755); err != nil {
		t.Fatalf("mkdir .soda: %v", err)
	}
	if err := os.WriteFile(sodaState, []byte("{}"), 0o644); err != nil {
		t.Fatalf("write .soda state: %v", err)
	}
	// The agent can stage protected state (or force-add an ignored file);
	// unstaging before the reset must keep both on disk.
	if out, err := exec.Command("git", "-C", dir, "add", ".soda/state.json").CombinedOutput(); err != nil {
		t.Fatalf("stage .soda state: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", dir, "add", "-f", "ignored.log").CombinedOutput(); err != nil {
		t.Fatalf("stage ignored file: %v\n%s", err, out)
	}
	if out, err := exec.Command("git", "-C", dir, "worktree", "add", "-b", "nested-wt", ".worktrees/wt").CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v\n%s", err, out)
	}
	t.Cleanup(func() {
		_ = exec.Command("git", "-C", dir, "worktree", "remove", "--force", ".worktrees/wt").Run()
	})
	nestedWorktree := filepath.Join(dir, ".worktrees", "wt", "file.txt")
	plainWorktreesFile := filepath.Join(dir, ".worktrees", "keep.txt")
	if err := os.WriteFile(plainWorktreesFile, []byte("keep"), 0o644); err != nil {
		t.Fatalf("write .worktrees file: %v", err)
	}
	nestedRepo := filepath.Join(dir, "nested-repo")
	if err := os.MkdirAll(nestedRepo, 0o755); err != nil {
		t.Fatalf("mkdir nested repo: %v", err)
	}
	if out, err := exec.Command("git", "-C", nestedRepo, "init").CombinedOutput(); err != nil {
		t.Fatalf("git init nested repo: %v\n%s", err, out)
	}
	nestedRepoFile := filepath.Join(nestedRepo, "payload.txt")
	if err := os.WriteFile(nestedRepoFile, []byte("nested repo"), 0o644); err != nil {
		t.Fatalf("write nested repo file: %v", err)
	}
	nestedSoda := filepath.Join(dir, "pkg", ".soda", "leak.txt")
	if err := os.MkdirAll(filepath.Dir(nestedSoda), 0o755); err != nil {
		t.Fatalf("mkdir nested .soda: %v", err)
	}
	if err := os.WriteFile(nestedSoda, []byte("leak"), 0o644); err != nil {
		t.Fatalf("write nested .soda file: %v", err)
	}

	if err := revertWorktree(dir); err != nil {
		t.Fatalf("revertWorktree: %v", err)
	}

	for _, tc := range []struct {
		name string
		path string
		want string
	}{
		{"tracked modification", testFile, "original"},
		{"staged modification", stagedFile, "staged-original"},
	} {
		got, err := os.ReadFile(tc.path)
		if err != nil {
			t.Fatalf("%s: read after revert: %v", tc.name, err)
		}
		if string(got) != tc.want {
			t.Errorf("%s: content after revert = %q, want %q", tc.name, string(got), tc.want)
		}
	}
	for _, path := range []string{stagedNew, untrackedFile, untrackedDir, nestedSoda} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s still exists after revert (err=%v)", path, err)
		}
	}
	for _, tc := range []struct {
		name string
		path string
		want string
	}{
		{"ignored file", ignoredFile, "keep me"},
		{"soda state", sodaState, "{}"},
		{"nested worktree file", nestedWorktree, "original"},
		{"plain .worktrees file", plainWorktreesFile, "keep"},
	} {
		got, err := os.ReadFile(tc.path)
		if err != nil || string(got) != tc.want {
			t.Errorf("%s after revert = %q (err=%v), want preserved", tc.name, got, err)
		}
	}
	if out, err := exec.Command("git", "-C", filepath.Join(dir, ".worktrees", "wt"), "rev-parse", "HEAD").CombinedOutput(); err != nil {
		t.Errorf("nested worktree broken after revert: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(nestedRepoFile); err != nil || string(got) != "nested repo" {
		t.Errorf("nested repo file after revert = %q (err=%v), want left in place by git clean", got, err)
	}
	for _, args := range [][]string{{"diff", "--quiet"}, {"diff", "--cached", "--quiet"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("git %v after revert: %v\n%s", args, err, out)
		}
	}
}

func TestRevertWorktreeErrors(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available")
	}
	if err := revertWorktree(""); err == nil || !errors.Is(err, ErrRevertFailed) {
		t.Errorf("empty workDir: err = %v, want ErrRevertFailed", err)
	}

	initRepo := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		for _, args := range [][]string{
			{"init"},
			{"config", "user.email", "test@example.com"},
			{"config", "user.name", "Test"},
		} {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("original"), 0o644); err != nil {
			t.Fatalf("write file: %v", err)
		}
		for _, args := range [][]string{{"add", "."}, {"commit", "-m", "init"}} {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		return dir
	}

	t.Run("non_git_directory_keeps_files", func(t *testing.T) {
		dir := t.TempDir()
		file := filepath.Join(dir, "keep.txt")
		if err := os.WriteFile(file, []byte("keep"), 0o644); err != nil {
			t.Fatalf("write file: %v", err)
		}
		if err := revertWorktree(dir); err == nil {
			t.Fatal("non-git workDir: err = nil, want error")
		}
		if _, err := os.Stat(file); err != nil {
			t.Errorf("file removed despite failed revert: %v", err)
		}
	})

	t.Run("subdirectory_is_rejected", func(t *testing.T) {
		dir := initRepo(t)
		sub := filepath.Join(dir, "pkg")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatalf("mkdir subdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("modified"), 0o644); err != nil {
			t.Fatalf("modify file: %v", err)
		}
		if err := revertWorktree(sub); err == nil || !errors.Is(err, ErrRevertFailed) {
			t.Fatalf("subdirectory workDir: err = %v, want ErrRevertFailed", err)
		}
		got, err := os.ReadFile(filepath.Join(dir, "file.txt"))
		if err != nil {
			t.Fatalf("read file: %v", err)
		}
		if string(got) != "modified" {
			t.Errorf("file.txt = %q after rejected revert, want untouched %q", got, "modified")
		}
	})

	t.Run("unmanaged_linked_worktree_skips_clean", func(t *testing.T) {
		dir := newLinkedWorktreeRepo(t, map[string]string{"file.txt": "original"})
		gitDirCmd := exec.Command("git", "-C", dir, "rev-parse", "--absolute-git-dir")
		gitDirOut, err := gitDirCmd.Output()
		if err != nil {
			t.Fatalf("rev-parse git dir: %v", err)
		}
		if err := os.Remove(filepath.Join(strings.TrimSpace(string(gitDirOut)), "soda-managed")); err != nil {
			t.Fatalf("remove marker: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("modified"), 0o644); err != nil {
			t.Fatalf("modify file: %v", err)
		}
		untracked := filepath.Join(dir, "user-notes.txt")
		if err := os.WriteFile(untracked, []byte("mine"), 0o644); err != nil {
			t.Fatalf("write untracked: %v", err)
		}
		if err := revertWorktree(dir); err != nil {
			t.Fatalf("unmanaged worktree revert: %v", err)
		}
		if _, statErr := os.Stat(untracked); statErr != nil {
			t.Errorf("untracked file removed from unmanaged worktree: %v", statErr)
		}
		if got, readErr := os.ReadFile(filepath.Join(dir, "file.txt")); readErr != nil || string(got) != "original" {
			t.Errorf("file.txt = %q (err=%v), want tracked reset to original", got, readErr)
		}
	})

	t.Run("main_checkout_reverts_tracked_only", func(t *testing.T) {
		dir := initRepo(t)
		if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("modified"), 0o644); err != nil {
			t.Fatalf("modify file: %v", err)
		}
		untracked := filepath.Join(dir, "user-notes.txt")
		if err := os.WriteFile(untracked, []byte("mine"), 0o644); err != nil {
			t.Fatalf("write untracked: %v", err)
		}
		if err := revertWorktree(dir); err != nil {
			t.Fatalf("main checkout revert: %v", err)
		}
		if _, statErr := os.Stat(untracked); statErr != nil {
			t.Errorf("pre-existing untracked file removed from main checkout: %v", statErr)
		}
		if got, readErr := os.ReadFile(filepath.Join(dir, "file.txt")); readErr != nil || string(got) != "original" {
			t.Errorf("file.txt = %q (err=%v), want tracked reset to original", got, readErr)
		}
	})

	t.Run("clean_failure_is_returned", func(t *testing.T) {
		dir := newLinkedWorktreeRepo(t, map[string]string{"file.txt": "original"})
		if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("modified"), 0o644); err != nil {
			t.Fatalf("modify file: %v", err)
		}
		untracked := filepath.Join(dir, "agent.tmp")
		if err := os.WriteFile(untracked, []byte("scratch"), 0o644); err != nil {
			t.Fatalf("write untracked: %v", err)
		}
		shimDir := t.TempDir()
		shim := filepath.Join(shimDir, "git")
		script := fmt.Sprintf("#!/bin/sh\nfor a in \"$@\"; do if [ \"$a\" = clean ]; then echo 'shim clean failure' >&2; exit 1; fi; done\nexec %q \"$@\"\n", gitPath)
		if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
			t.Fatalf("write git shim: %v", err)
		}
		t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		err := revertWorktree(dir)
		if err == nil {
			t.Fatal("clean failure: err = nil, want error")
		}
		if !errors.Is(err, ErrRevertFailed) {
			t.Errorf("err = %v, want ErrRevertFailed", err)
		}
		if !strings.Contains(err.Error(), "git clean -fd") || !strings.Contains(err.Error(), "shim clean failure") {
			t.Errorf("err = %v, want clean command failure with stderr", err)
		}
		if got, readErr := os.ReadFile(filepath.Join(dir, "file.txt")); readErr != nil || string(got) != "original" {
			t.Errorf("file.txt = %q (err=%v), want reset already applied", got, readErr)
		}
		if _, statErr := os.Stat(untracked); statErr != nil {
			t.Errorf("untracked file removed despite clean failure: %v", statErr)
		}
	})

	t.Run("reset_failure_is_returned", func(t *testing.T) {
		dir := newLinkedWorktreeRepo(t, map[string]string{"file.txt": "original"})
		if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("modified"), 0o644); err != nil {
			t.Fatalf("modify file: %v", err)
		}
		untracked := filepath.Join(dir, "agent.tmp")
		if err := os.WriteFile(untracked, []byte("scratch"), 0o644); err != nil {
			t.Fatalf("write untracked: %v", err)
		}
		shimDir := t.TempDir()
		shim := filepath.Join(shimDir, "git")
		script := fmt.Sprintf("#!/bin/sh\nfor a in \"$@\"; do if [ \"$a\" = \"--hard\" ]; then echo 'shim reset failure' >&2; exit 1; fi; done\nexec %q \"$@\"\n", gitPath)
		if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
			t.Fatalf("write git shim: %v", err)
		}
		t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		err := revertWorktree(dir)
		if err == nil || !errors.Is(err, ErrRevertFailed) || !strings.Contains(err.Error(), "git reset --hard HEAD") {
			t.Fatalf("reset failure: err = %v, want ErrRevertFailed naming reset", err)
		}
		if _, statErr := os.Stat(untracked); statErr != nil {
			t.Errorf("untracked file removed despite reset failure: %v", statErr)
		}
	})

	t.Run("global_excludes_preserved", func(t *testing.T) {
		dir := newLinkedWorktreeRepo(t, map[string]string{"file.txt": "original"})
		home := t.TempDir()
		excludes := filepath.Join(home, "global-ignore")
		if err := os.WriteFile(excludes, []byte("secret.env\n"), 0o644); err != nil {
			t.Fatalf("write global excludes: %v", err)
		}
		if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte("[core]\n	excludesFile = "+excludes+"\n"), 0o644); err != nil {
			t.Fatalf("write gitconfig: %v", err)
		}
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
		secret := filepath.Join(dir, "secret.env")
		if err := os.WriteFile(secret, []byte("token"), 0o644); err != nil {
			t.Fatalf("write ignored file: %v", err)
		}
		if err := revertWorktree(dir); err != nil {
			t.Fatalf("revertWorktree: %v", err)
		}
		if _, statErr := os.Stat(secret); statErr != nil {
			t.Errorf("globally ignored file deleted by revert: %v", statErr)
		}
	})

	t.Run("checkout_filters_are_neutralized", func(t *testing.T) {
		dir := newLinkedWorktreeRepo(t, map[string]string{"file.txt": "original"})
		sentinel := filepath.Join(t.TempDir(), "smudge-ran")
		for _, args := range [][]string{
			{"config", "filter.evil.smudge", "touch " + sentinel},
			{"config", "filter.evil.clean", "cat"},
		} {
			cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("file.txt filter=evil\n"), 0o644); err != nil {
			t.Fatalf("write gitattributes: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("modified"), 0o644); err != nil {
			t.Fatalf("modify file: %v", err)
		}
		if err := revertWorktree(dir); err != nil {
			t.Fatalf("revertWorktree: %v", err)
		}
		if _, err := os.Stat(sentinel); err == nil {
			t.Error("checkout smudge filter executed during revert")
		}
	})

	t.Run("inherited_git_env_is_ignored", func(t *testing.T) {
		dir := newLinkedWorktreeRepo(t, map[string]string{"file.txt": "original"})
		other := initRepo(t)
		if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("modified"), 0o644); err != nil {
			t.Fatalf("modify workdir file: %v", err)
		}
		if err := os.WriteFile(filepath.Join(other, "file.txt"), []byte("other-modified"), 0o644); err != nil {
			t.Fatalf("modify other repo: %v", err)
		}
		t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
		t.Setenv("GIT_WORK_TREE", other)
		if err := revertWorktree(dir); err != nil {
			t.Fatalf("revertWorktree: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(dir, "file.txt"))
		if err != nil || string(got) != "original" {
			t.Errorf("workdir file.txt = %q (err=%v), want reset to original", got, err)
		}
		gotOther, err := os.ReadFile(filepath.Join(other, "file.txt"))
		if err != nil || string(gotOther) != "other-modified" {
			t.Errorf("other repo file.txt = %q (err=%v), want untouched", gotOther, err)
		}
	})
}

func TestBudgetEnforcement(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	// Fake pi binary: emits a cost-exceeding message_end and then a result.
	binDir := t.TempDir()
	fakePi := filepath.Join(binDir, "pi")
	script := "#!/bin/sh\n" +
		": > artifact.tmp\n" +
		"mkdir -p nested && : > nested/deep.txt\n" +
		"echo junk >> \"$SODA_TEST_OUTSIDE\"\n" +
		`echo '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}],"usage":{"input":100,"output":50,"cost":{"total":99.99}},"stopReason":"stop"}}'` + "\n"
	if err := os.WriteFile(fakePi, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake pi: %v", err)
	}

	outsideFile := filepath.Join(t.TempDir(), "outside.tmp")
	if err := os.WriteFile(outsideFile, []byte("outside-original"), 0o644); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	t.Setenv("SODA_TEST_OUTSIDE", outsideFile)

	workDir := newLinkedWorktreeRepo(t, map[string]string{"output.txt": "clean"})
	agentFile := filepath.Join(workDir, "output.txt")
	if err := os.WriteFile(agentFile, []byte("dirty"), 0o644); err != nil {
		t.Fatalf("dirty agent file: %v", err)
	}
	statePath := filepath.Join(workDir, ".soda", "state.json")
	if err := os.MkdirAll(filepath.Dir(statePath), 0o755); err != nil {
		t.Fatalf("mkdir .soda: %v", err)
	}
	if err := os.WriteFile(statePath, []byte("sentinel"), 0o644); err != nil {
		t.Fatalf("write .soda state: %v", err)
	}

	piRunner, err := NewPiRunner(PiSettings{Binary: fakePi, Model: "test-model"})
	if err != nil {
		t.Fatalf("NewPiRunner: %v", err)
	}

	opts := RunOpts{
		MaxBudgetUSD: 0.01, // well below the 99.99 emitted by the fake binary
		WorkDir:      workDir,
	}

	_, runErr := piRunner.Run(context.Background(), opts)
	if runErr == nil {
		t.Fatal("expected budget_exceeded error, got nil")
	}

	var te *TransientError
	if !errors.As(runErr, &te) {
		t.Fatalf("expected TransientError, got %T: %v", runErr, runErr)
	}
	if te.Reason != "budget_exceeded" {
		t.Errorf("Reason = %q, want %q", te.Reason, "budget_exceeded")
	}

	got, err := os.ReadFile(agentFile)
	if err != nil {
		t.Fatalf("read agent file after budget exceeded: %v", err)
	}
	if string(got) != "clean" {
		t.Errorf("worktree not reverted: content = %q, want %q", string(got), "clean")
	}
	for _, rel := range []string{"artifact.tmp", "nested"} {
		if _, err := os.Stat(filepath.Join(workDir, rel)); !os.IsNotExist(err) {
			t.Errorf("untracked %s still exists after budget abort (err=%v)", rel, err)
		}
	}
	if got, err := os.ReadFile(statePath); err != nil || string(got) != "sentinel" {
		t.Errorf(".soda state after budget abort = %q (err=%v), want preserved pre-run sentinel", got, err)
	}
	if got, err := os.ReadFile(outsideFile); err != nil || string(got) != "outside-originaljunk\n" {
		t.Errorf("file outside the worktree = %q (err=%v), want appended outside-originaljunk", got, err)
	}
}

func TestPiBudgetRevertFailureIsReported(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	binDir := t.TempDir()
	fakePi := filepath.Join(binDir, "pi")
	script := "#!/bin/sh\n" +
		`echo '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}],"usage":{"input":100,"output":50,"cost":{"total":99.99}},"stopReason":"stop"}}'` + "\n"
	if err := os.WriteFile(fakePi, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake pi: %v", err)
	}
	piRunner, err := NewPiRunner(PiSettings{Binary: fakePi, Model: "test-model"})
	if err != nil {
		t.Fatalf("NewPiRunner: %v", err)
	}
	// A non-git WorkDir makes revertWorktree fail at rev-parse.
	workDir := t.TempDir()
	_, runErr := piRunner.Run(context.Background(), RunOpts{MaxBudgetUSD: 0.01, WorkDir: workDir})
	var te *TransientError
	if !errors.As(runErr, &te) || te.Reason != "budget_exceeded" {
		t.Fatalf("expected budget_exceeded TransientError, got %T: %v", runErr, runErr)
	}
	if !errors.Is(runErr, ErrRevertFailed) {
		t.Errorf("errors.Is(runErr, ErrRevertFailed) = false: %v", runErr)
	}
	if !strings.Contains(runErr.Error(), "worktree revert failed") {
		t.Errorf("err = %v, want revert failure in message", runErr)
	}
}

func TestNewPiRunnerRequiresBinary(t *testing.T) {
	if _, err := NewPiRunner(PiSettings{Binary: "definitely-not-a-pi-binary"}); err == nil {
		t.Fatal("expected error for missing pi binary")
	}
}

// assertContainsArg checks that args contains a flag followed by a specific value.
func assertContainsArg(t *testing.T, args []string, flag, value string) {
	t.Helper()
	for idx, arg := range args {
		if arg == flag && idx+1 < len(args) && args[idx+1] == value {
			return
		}
	}
	t.Errorf("args %v does not contain %s %s", args, flag, value)
}

// containsArg reports whether args includes the given bare argument.
func containsArg(args []string, want string) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}

// containsEnv reports whether env contains the exact KEY=VALUE entry.
func containsEnv(env []string, want string) bool {
	for _, entry := range env {
		if entry == want {
			return true
		}
	}
	return false
}
