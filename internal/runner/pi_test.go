package runner

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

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
		if settings.APIKey != "" || settings.APIKeyEnvVar != "" {
			t.Errorf("expected no resolved key, got %+v", settings)
		}
	})

	t.Run("api_key_env_delivered_via_provider_variable", func(t *testing.T) {
		settings, err := ResolvePiSettings(PiSettingsInput{
			Provider:  "anthropic",
			Model:     "claude-sonnet-4-6",
			APIKeyEnv: "MY_ANTHROPIC_KEY",
		}, envWith(map[string]string{"MY_ANTHROPIC_KEY": "sk-ant-test"}), nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if settings.APIKey != "sk-ant-test" {
			t.Errorf("APIKey = %q", settings.APIKey)
		}
		if settings.APIKeyEnvVar != "ANTHROPIC_API_KEY" {
			t.Errorf("APIKeyEnvVar = %q, want ANTHROPIC_API_KEY", settings.APIKeyEnvVar)
		}
	})

	t.Run("unknown_provider_keeps_source_variable", func(t *testing.T) {
		settings, err := ResolvePiSettings(PiSettingsInput{
			Provider:  "some-proxy",
			Model:     "some-proxy/model",
			APIKeyEnv: "PROXY_KEY",
		}, envWith(map[string]string{"PROXY_KEY": "secret"}), nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if settings.APIKeyEnvVar != "PROXY_KEY" {
			t.Errorf("APIKeyEnvVar = %q, want PROXY_KEY", settings.APIKeyEnvVar)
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
		if settings.APIKeyEnvVar != "OPENAI_API_KEY" {
			t.Errorf("APIKeyEnvVar = %q, want OPENAI_API_KEY", settings.APIKeyEnvVar)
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
		for _, required := range []string{"--no-session", "--no-context-files", "--no-skills", "--no-mcp"} {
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

	t.Run("api_key_falls_back_to_flag_for_unknown_provider", func(t *testing.T) {
		settings := baseSettings
		settings.Provider = "custom-proxy"
		settings.APIKey = "sk-test"
		args := BuildPiArgs(RunOpts{}, settings, "")
		assertContainsArg(t, args, "--api-key", "sk-test")
	})

	t.Run("api_key_in_environment_is_not_put_on_argv", func(t *testing.T) {
		settings := baseSettings
		settings.APIKey = "sk-test"
		settings.APIKeyEnvVar = "ANTHROPIC_API_KEY"
		args := BuildPiArgs(RunOpts{}, settings, "")
		if containsArg(args, "--api-key") {
			t.Errorf("args %v must not contain the key when an env var carries it", args)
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

	t.Run("credential_is_exported_under_provider_variable", func(t *testing.T) {
		env := piProcessEnv(PiSettings{
			APIKey:       "sk-test",
			APIKeyEnvVar: "OPENROUTER_API_KEY",
			ExtraEnv:     map[string]string{"HTTP_PROXY": "http://proxy:3128"},
		})
		if !containsEnv(env, "OPENROUTER_API_KEY=sk-test") {
			t.Error("credential env var missing")
		}
		if !containsEnv(env, "HTTP_PROXY=http://proxy:3128") {
			t.Error("extra env missing")
		}
	})

	t.Run("credential_wins_over_extra_env", func(t *testing.T) {
		env := piProcessEnv(PiSettings{
			APIKey:       "resolved",
			APIKeyEnvVar: "ANTHROPIC_API_KEY",
			ExtraEnv:     map[string]string{"ANTHROPIC_API_KEY": "stale"},
		})
		if !containsEnv(env, "ANTHROPIC_API_KEY=resolved") {
			t.Error("resolved credential should override pi.env value")
		}
		if containsEnv(env, "ANTHROPIC_API_KEY=stale") {
			t.Error("stale pi.env value should be replaced")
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
		err := classifyPiExitError(settings, errors.New("exit 1"), []byte(`{"status":"not_ready","reason":"provider_not_found"}`))
		var te *TransientError
		if errors.As(err, &te) {
			t.Fatalf("provider_not_found must not be transient, got %v", err)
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
		"rate limit exceeded":  "rate_limit",
		"HTTP 429":             "rate_limit",
		"request timeout":      "timeout",
		"HTTP 529":             "timeout",
		"provider overloaded":  "overloaded",
		"connection refused":   "connection",
		"something unexpected": "unknown",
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

func TestRevertWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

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

	testFile := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(testFile, []byte("original"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	for _, args := range [][]string{{"add", "."}, {"commit", "-m", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	if err := os.WriteFile(testFile, []byte("modified"), 0o644); err != nil {
		t.Fatalf("modify file: %v", err)
	}

	revertWorktree(dir)

	got, err := os.ReadFile(testFile)
	if err != nil {
		t.Fatalf("read file after revert: %v", err)
	}
	if string(got) != "original" {
		t.Errorf("content after revert = %q, want %q", string(got), "original")
	}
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
		`echo '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"ok\":true}"}],"usage":{"input":100,"output":50,"cost":{"total":99.99}},"stopReason":"stop"}}'` + "\n"
	if err := os.WriteFile(fakePi, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake pi: %v", err)
	}

	workDir := t.TempDir()
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = workDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	agentFile := filepath.Join(workDir, "output.txt")
	if err := os.WriteFile(agentFile, []byte("clean"), 0o644); err != nil {
		t.Fatalf("write agent file: %v", err)
	}
	for _, args := range [][]string{{"add", "."}, {"commit", "-m", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = workDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(agentFile, []byte("dirty"), 0o644); err != nil {
		t.Fatalf("dirty agent file: %v", err)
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
