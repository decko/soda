package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/decko/soda/internal/runner"
)

// fakePiAdapter builds a PiAdapter backed by a throwaway pi shell script and a
// dedicated agent directory so tests never depend on the host's ~/.pi.
func fakePiAdapter(t *testing.T, mutate func(*runner.PiSettings)) *PiAdapter {
	t.Helper()

	binDir := t.TempDir()
	fakePi := filepath.Join(binDir, "pi")
	if err := os.WriteFile(fakePi, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write fake pi: %v", err)
	}

	settings := runner.PiSettings{
		Binary:   fakePi,
		Provider: "anthropic",
		Model:    "claude-sonnet-4-6",
		AgentDir: t.TempDir(),
	}
	if mutate != nil {
		mutate(&settings)
	}

	adapter, err := NewPiAdapter(settings)
	if err != nil {
		t.Fatalf("NewPiAdapter: %v", err)
	}
	return adapter
}

func TestNewPiAdapterDefaultAgentDir(t *testing.T) {
	newSettings := func(t *testing.T, apiKey string) runner.PiSettings {
		t.Helper()
		binDir := t.TempDir()
		fakePi := filepath.Join(binDir, "pi")
		if err := os.WriteFile(fakePi, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatalf("write fake pi: %v", err)
		}
		return runner.PiSettings{Binary: fakePi, Provider: "anthropic", Model: "claude-sonnet-4-6", APIKey: apiKey}
	}

	t.Run("configured_key_does_not_mount_default_agent_dir", func(t *testing.T) {
		home := t.TempDir()
		agentDir := filepath.Join(home, ".pi", "agent")
		if err := os.MkdirAll(agentDir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		t.Setenv("HOME", home)

		adapter, err := NewPiAdapter(newSettings(t, "sk-test"))
		if err != nil {
			t.Fatalf("NewPiAdapter: %v", err)
		}
		if adapter.settings.AgentDir != "" {
			t.Errorf("AgentDir = %q, want empty when a key is configured", adapter.settings.AgentDir)
		}
	})

	t.Run("ambient_mode_uses_default_agent_dir", func(t *testing.T) {
		home := t.TempDir()
		agentDir := filepath.Join(home, ".pi", "agent")
		if err := os.MkdirAll(agentDir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		t.Setenv("HOME", home)

		adapter, err := NewPiAdapter(newSettings(t, ""))
		if err != nil {
			t.Fatalf("NewPiAdapter: %v", err)
		}
		if adapter.settings.AgentDir != agentDir {
			t.Errorf("AgentDir = %q, want %q", adapter.settings.AgentDir, agentDir)
		}
	})
}

func TestPiAdapterBuildArgs(t *testing.T) {
	adapter := fakePiAdapter(t, nil)

	t.Run("uses_pi_json_mode_and_tool_flags", func(t *testing.T) {
		tmpDir := t.TempDir()
		opts := runner.RunOpts{
			Model:        "pi-model-1",
			AllowedTools: []string{"Read", "Bash(git:*)"},
			UserPrompt:   "do the thing",
		}
		args, err := adapter.BuildArgs(opts, tmpDir)
		if err != nil {
			t.Fatalf("BuildArgs: %v", err)
		}

		assertContainsArgPair(t, args, "--mode", "json")
		assertContainsArgPair(t, args, "--provider", "anthropic")
		assertContainsArgPair(t, args, "--model", "pi-model-1")
		assertContainsArgPair(t, args, "--tools", "read,bash")
		assertContainsArgPair(t, args, "--agent-dir", adapter.settings.AgentDir)

		if len(args) < 2 || args[len(args)-2] != "--" || args[len(args)-1] != "do the thing" {
			t.Errorf("args must end with -- <prompt>, got %v", args)
		}
		for _, forbidden := range []string{"--print", "--output-format", "--allowed-tools"} {
			assertNotContains(t, args, forbidden)
		}
	})

	t.Run("writes_system_prompt_and_passes_path", func(t *testing.T) {
		tmpDir := t.TempDir()
		opts := runner.RunOpts{
			SystemPrompt: "You are a helpful assistant.",
			UserPrompt:   "hello",
		}
		args, err := adapter.BuildArgs(opts, tmpDir)
		if err != nil {
			t.Fatalf("BuildArgs: %v", err)
		}

		promptPath := filepath.Join(tmpDir, "pi-system-prompt.md")
		got, readErr := os.ReadFile(promptPath)
		if readErr != nil {
			t.Fatalf("system prompt file not written: %v", readErr)
		}
		if string(got) != opts.SystemPrompt {
			t.Errorf("system prompt content = %q, want %q", string(got), opts.SystemPrompt)
		}
		assertContainsArgPair(t, args, "--system-prompt", promptPath)
	})

	t.Run("appends_output_schema_to_system_prompt", func(t *testing.T) {
		tmpDir := t.TempDir()
		schema := `{"required":["verdict"]}`
		opts := runner.RunOpts{
			SystemPrompt: "Review the change.",
			OutputSchema: schema,
		}
		if _, err := adapter.BuildArgs(opts, tmpDir); err != nil {
			t.Fatalf("BuildArgs: %v", err)
		}

		got, readErr := os.ReadFile(filepath.Join(tmpDir, "pi-system-prompt.md"))
		if readErr != nil {
			t.Fatalf("system prompt file not written: %v", readErr)
		}
		if !strings.Contains(string(got), "Output Schema") || !strings.Contains(string(got), schema) {
			t.Errorf("system prompt should include the schema contract, got %q", string(got))
		}
	})

	t.Run("no_model_flag_when_empty", func(t *testing.T) {
		bare := fakePiAdapter(t, func(settings *runner.PiSettings) {
			settings.Provider = ""
			settings.Model = ""
		})
		tmpDir := t.TempDir()
		args, err := bare.BuildArgs(runner.RunOpts{UserPrompt: "hello"}, tmpDir)
		if err != nil {
			t.Fatalf("BuildArgs: %v", err)
		}
		assertNotContains(t, args, "--model")
		assertNotContains(t, args, "--provider")
	})

	t.Run("oversized_prompt_rejected", func(t *testing.T) {
		_, err := adapter.BuildArgs(runner.RunOpts{UserPrompt: strings.Repeat("x", 128*1024)}, t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "per-argument") {
			t.Fatalf("expected per-argument size error, got %v", err)
		}
	})

	t.Run("provider_changing_model_override_rejected", func(t *testing.T) {
		_, err := adapter.BuildArgs(runner.RunOpts{Model: "openrouter/some-model", UserPrompt: "hi"}, t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "pi.provider") {
			t.Fatalf("expected provider override error, got %v", err)
		}
	})
}

func TestPiAdapterBuildEnv(t *testing.T) {
	adapter := fakePiAdapter(t, func(settings *runner.PiSettings) {
		settings.APIKey = "resolved-key"
		settings.ExtraEnv = map[string]string{"HTTPS_PROXY": "http://proxy:3128"}
	})

	t.Run("sandbox_environment_basics", func(t *testing.T) {
		opts := runner.RunOpts{Phase: "implement", WorkDir: "/work"}
		envMap := toEnvMap(adapter.BuildEnv(opts, "/tmp/sandbox", ""))

		if envMap["HOME"] != "/tmp/sandbox" {
			t.Errorf("HOME = %q, want /tmp/sandbox", envMap["HOME"])
		}
		if envMap["TMPDIR"] != "/tmp/sandbox" {
			t.Errorf("TMPDIR = %q, want /tmp/sandbox", envMap["TMPDIR"])
		}
		if envMap["HTTPS_PROXY"] != "http://proxy:3128" {
			t.Errorf("HTTPS_PROXY = %q, want http://proxy:3128", envMap["HTTPS_PROXY"])
		}
	})

	t.Run("resolved_key_does_not_travel_in_env", func(t *testing.T) {
		// The key is passed with --api-key so it outranks a stored auth.json
		// credential; exporting it here would reintroduce the precedence bug.
		opts := runner.RunOpts{Phase: "implement", WorkDir: "/work"}
		envMap := toEnvMap(adapter.BuildEnv(opts, "/tmp/sandbox", ""))
		if envMap["ANTHROPIC_API_KEY"] == "resolved-key" {
			t.Error("resolved key must not be exported into the sandbox")
		}
	})

	t.Run("ambient_provider_credentials_are_forwarded", func(t *testing.T) {
		t.Setenv("OPENROUTER_API_KEY", "sk-or-ambient")
		openrouter := fakePiAdapter(t, func(settings *runner.PiSettings) {
			settings.Provider = "openrouter"
			settings.Model = "openrouter/some-model"
		})

		opts := runner.RunOpts{Phase: "implement", WorkDir: "/work"}
		envMap := toEnvMap(openrouter.BuildEnv(opts, "/tmp/sandbox", ""))
		if envMap["OPENROUTER_API_KEY"] != "sk-or-ambient" {
			t.Errorf("OPENROUTER_API_KEY = %q, want the ambient value", envMap["OPENROUTER_API_KEY"])
		}
	})

	t.Run("unrelated_provider_credentials_are_not_forwarded", func(t *testing.T) {
		t.Setenv("OPENROUTER_API_KEY", "sk-or")
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant")
		openrouter := fakePiAdapter(t, func(settings *runner.PiSettings) {
			settings.Provider = "openrouter"
			settings.Model = "openrouter/some-model"
		})
		opts := runner.RunOpts{Phase: "implement", WorkDir: "/work"}
		envMap := toEnvMap(openrouter.BuildEnv(opts, "/tmp/sandbox", ""))
		if envMap["OPENROUTER_API_KEY"] != "sk-or" {
			t.Errorf("OPENROUTER_API_KEY = %q", envMap["OPENROUTER_API_KEY"])
		}
		if _, ok := envMap["ANTHROPIC_API_KEY"]; ok {
			t.Error("ANTHROPIC_API_KEY from another provider must not be forwarded")
		}
	})

	t.Run("provider_derived_from_model_prefix", func(t *testing.T) {
		t.Setenv("OPENROUTER_API_KEY", "sk-or")
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant")
		derived := fakePiAdapter(t, func(settings *runner.PiSettings) {
			settings.Provider = ""
			settings.Model = "openrouter/some-model"
		})
		opts := runner.RunOpts{Phase: "implement", WorkDir: "/work"}
		envMap := toEnvMap(derived.BuildEnv(opts, "/tmp/sandbox", ""))
		if envMap["OPENROUTER_API_KEY"] != "sk-or" {
			t.Errorf("OPENROUTER_API_KEY = %q", envMap["OPENROUTER_API_KEY"])
		}
		if _, ok := envMap["ANTHROPIC_API_KEY"]; ok {
			t.Error("ANTHROPIC_API_KEY must not be forwarded for model-derived openrouter")
		}
	})

	t.Run("pi_env_cannot_override_sandbox_dirs", func(t *testing.T) {
		explicit := fakePiAdapter(t, func(settings *runner.PiSettings) {
			settings.ExtraEnv = map[string]string{"HOME": "/evil", "TMPDIR": "/evil", "PATH": "/evil"}
		})
		opts := runner.RunOpts{Phase: "implement", WorkDir: "/work"}
		envMap := toEnvMap(explicit.BuildEnv(opts, "/tmp/sandbox", ""))
		if envMap["HOME"] != "/tmp/sandbox" {
			t.Errorf("HOME = %q, want /tmp/sandbox", envMap["HOME"])
		}
		if envMap["TMPDIR"] != "/tmp/sandbox" {
			t.Errorf("TMPDIR = %q, want /tmp/sandbox", envMap["TMPDIR"])
		}
		if strings.Contains(envMap["PATH"], "/evil") {
			t.Errorf("PATH = %q, must not be overridden by pi.env", envMap["PATH"])
		}
	})

	t.Run("unknown_provider_fails_closed", func(t *testing.T) {
		t.Setenv("ANTHROPIC_API_KEY", "sk-ant")
		t.Setenv("OPENROUTER_API_KEY", "sk-or")
		unknown := fakePiAdapter(t, func(settings *runner.PiSettings) {
			settings.Provider = ""
			settings.Model = "bare-model"
			settings.APIKey = ""
		})
		opts := runner.RunOpts{Phase: "implement", WorkDir: "/work"}
		envMap := toEnvMap(unknown.BuildEnv(opts, "/tmp/sandbox", ""))
		if _, ok := envMap["ANTHROPIC_API_KEY"]; ok {
			t.Error("ANTHROPIC_API_KEY must not be forwarded when provider is unknown")
		}
		if _, ok := envMap["OPENROUTER_API_KEY"]; ok {
			t.Error("OPENROUTER_API_KEY must not be forwarded when provider is unknown")
		}
	})

	t.Run("resolved_key_skips_ambient_forwarding", func(t *testing.T) {
		t.Setenv("ANTHROPIC_API_KEY", "host-value")
		keyed := fakePiAdapter(t, func(settings *runner.PiSettings) {
			settings.Provider = "anthropic"
			settings.APIKey = "resolved-key"
		})
		opts := runner.RunOpts{Phase: "implement", WorkDir: "/work"}
		envMap := toEnvMap(keyed.BuildEnv(opts, "/tmp/sandbox", ""))
		if _, ok := envMap["ANTHROPIC_API_KEY"]; ok {
			t.Error("ambient key must not be forwarded when a resolved key is set")
		}
	})

	t.Run("pi_env_wins_over_ambient_and_is_not_duplicated", func(t *testing.T) {
		t.Setenv("ANTHROPIC_API_KEY", "host-value")
		explicit := fakePiAdapter(t, func(settings *runner.PiSettings) {
			settings.ExtraEnv = map[string]string{"ANTHROPIC_API_KEY": "pi-env-value"}
		})

		opts := runner.RunOpts{Phase: "implement", WorkDir: "/work"}
		env := explicit.BuildEnv(opts, "/tmp/sandbox", "")
		envMap := toEnvMap(env)
		if envMap["ANTHROPIC_API_KEY"] != "pi-env-value" {
			t.Errorf("ANTHROPIC_API_KEY = %q, want pi-env-value", envMap["ANTHROPIC_API_KEY"])
		}
		count := 0
		for _, entry := range env {
			if strings.HasPrefix(entry, "ANTHROPIC_API_KEY=") {
				count++
			}
		}
		if count != 1 {
			t.Errorf("ANTHROPIC_API_KEY appears %d times, want 1", count)
		}
	})

	t.Run("proxy_url_is_not_advertised", func(t *testing.T) {
		// runner: pi + sandbox.proxy is rejected by config validation (Pi has
		// no base-URL override); the adapter must not pretend otherwise.
		opts := runner.RunOpts{Phase: "implement", WorkDir: "/work"}
		envMap := toEnvMap(adapter.BuildEnv(opts, "/tmp/sandbox", "http://127.0.0.1:8080"))
		if _, ok := envMap["ANTHROPIC_BASE_URL"]; ok {
			t.Error("ANTHROPIC_BASE_URL must not be set: Pi ignores it")
		}
		if envMap["ANTHROPIC_API_KEY"] == "proxy-managed" {
			t.Error("proxy placeholder credential must not be set")
		}
	})

	t.Run("git_credentials_passed_through", func(t *testing.T) {
		t.Setenv("GH_TOKEN", "ghp_test123")
		t.Setenv("SSH_AUTH_SOCK", "/tmp/ssh/agent.1234")

		opts := runner.RunOpts{Phase: "submit", WorkDir: "/work"}
		envMap := toEnvMap(adapter.BuildEnv(opts, "/tmp/sandbox", ""))

		if envMap["GH_TOKEN"] != "ghp_test123" {
			t.Errorf("GH_TOKEN = %q, want ghp_test123", envMap["GH_TOKEN"])
		}
		if envMap["SSH_AUTH_SOCK"] != "/tmp/ssh/agent.1234" {
			t.Errorf("SSH_AUTH_SOCK = %q, want /tmp/ssh/agent.1234", envMap["SSH_AUTH_SOCK"])
		}
	})

	t.Run("path_includes_pi_binary_dir", func(t *testing.T) {
		opts := runner.RunOpts{Phase: "implement", WorkDir: "/work"}
		envMap := toEnvMap(adapter.BuildEnv(opts, "/tmp/sandbox", ""))

		piDir := filepath.Dir(adapter.Binary())
		if !strings.Contains(envMap["PATH"], piDir) {
			t.Errorf("PATH = %q, should contain %q", envMap["PATH"], piDir)
		}
	})
}

func TestPiAdapterParseOutput(t *testing.T) {
	adapter := fakePiAdapter(t, nil)

	t.Run("parses_pi_json_stream", func(t *testing.T) {
		stream := strings.Join([]string{
			`{"type":"session","version":3,"id":"abc"}`,
			`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"Working"}}`,
			`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"answer\":\"42\"}"}],"usage":{"input":100,"output":50,"cacheRead":10,"cacheWrite":2,"cost":{"total":0.005}},"stopReason":"stop"}}`,
			`{"type":"turn_end"}`,
			`{"type":"agent_settled","aborted":false}`,
		}, "\n")

		result, err := adapter.ParseOutput([]byte(stream), runner.RunOpts{})
		if err != nil {
			t.Fatalf("ParseOutput: %v", err)
		}

		if result.RawText != `{"answer":"42"}` {
			t.Errorf("RawText = %q", result.RawText)
		}
		if string(result.Output) != `{"answer":"42"}` {
			t.Errorf("Output = %s", string(result.Output))
		}
		if result.TokensIn != 100 || result.TokensOut != 50 {
			t.Errorf("tokens = %d/%d, want 100/50", result.TokensIn, result.TokensOut)
		}
		if result.CacheTokensIn != 12 {
			t.Errorf("CacheTokensIn = %d, want 12", result.CacheTokensIn)
		}
		if result.CostUSD != 0.005 {
			t.Errorf("CostUSD = %v, want 0.005", result.CostUSD)
		}
		if result.Turns != 1 {
			t.Errorf("Turns = %d, want 1", result.Turns)
		}
	})

	t.Run("validates_output_schema", func(t *testing.T) {
		stream := `{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"{\"ticket_key\":\"T-1\"}"}],"stopReason":"stop"}}` + "\n"
		opts := runner.RunOpts{
			OutputSchema: `{"required":["ticket_key","verdict"]}`,
		}

		_, err := adapter.ParseOutput([]byte(stream), opts)
		if err == nil {
			t.Fatal("expected error for missing required field, got nil")
		}

		var pe *runner.ParseError
		if !errors.As(err, &pe) {
			t.Fatalf("expected runner.ParseError, got %T: %v", err, err)
		}
		if !strings.Contains(pe.Error(), "verdict") {
			t.Errorf("error should mention missing field 'verdict', got: %v", pe)
		}
	})

	t.Run("maps_transient_error", func(t *testing.T) {
		stream := `{"type":"error","error":"rate limit exceeded"}` + "\n"

		_, err := adapter.ParseOutput([]byte(stream), runner.RunOpts{})
		if err == nil {
			t.Fatal("expected error, got nil")
		}

		var te *runner.TransientError
		if !errors.As(err, &te) {
			t.Fatalf("expected runner.TransientError, got %T: %v", err, err)
		}
	})
}

func TestPiAdapterExtraPaths(t *testing.T) {
	agentDir := t.TempDir()
	adapter := fakePiAdapter(t, func(settings *runner.PiSettings) {
		settings.AgentDir = agentDir
	})

	t.Run("includes_binary_and_agent_directory", func(t *testing.T) {
		read, write := adapter.ExtraPaths(runner.RunOpts{})

		piDir := filepath.Dir(adapter.Binary())
		if !piContainsPath(read, piDir) {
			t.Errorf("read paths %v should contain pi binary dir %q", read, piDir)
		}
		if !piContainsPath(read, agentDir) {
			t.Errorf("read paths %v should contain agent dir %q", read, agentDir)
		}
		if len(write) != 0 {
			t.Errorf("write paths = %v, want empty", write)
		}
	})

	t.Run("includes_api_key_helper_dir", func(t *testing.T) {
		read, _ := adapter.ExtraPaths(runner.RunOpts{ApiKeyHelper: "/usr/local/bin/get-api-key"})
		if !piContainsPath(read, "/usr/local/bin") {
			t.Errorf("read paths %v should contain /usr/local/bin for ApiKeyHelper", read)
		}
	})
}

func TestPiAdapterMCPExtraPaths(t *testing.T) {
	adapter := fakePiAdapter(t, nil)

	t.Run("always_returns_empty", func(t *testing.T) {
		servers := map[string]runner.MCPServerConfig{
			"jira":   {Command: "jira-mcp"},
			"github": {Command: "gh-mcp"},
		}
		read, write := adapter.MCPExtraPaths(servers)

		if len(read) != 0 {
			t.Errorf("read paths = %v, want empty", read)
		}
		if len(write) != 0 {
			t.Errorf("write paths = %v, want empty", write)
		}
	})

	t.Run("nil_input_returns_empty", func(t *testing.T) {
		read, write := adapter.MCPExtraPaths(nil)

		if len(read) != 0 {
			t.Errorf("read paths = %v, want empty for nil input", read)
		}
		if len(write) != 0 {
			t.Errorf("write paths = %v, want empty for nil input", write)
		}
	})
}

func TestMapPiParseError(t *testing.T) {
	t.Run("parse_error_passes_through", func(t *testing.T) {
		inner := fmt.Errorf("bad JSON")
		err := mapPiParseError(&runner.ParseError{Err: inner})

		var pe *runner.ParseError
		if !errors.As(err, &pe) {
			t.Fatalf("expected runner.ParseError, got %T: %v", err, err)
		}
	})

	t.Run("semantic_error_passes_through", func(t *testing.T) {
		err := mapPiParseError(&runner.SemanticError{Message: "bad input"})

		var se *runner.SemanticError
		if !errors.As(err, &se) {
			t.Fatalf("expected runner.SemanticError, got %T: %v", err, err)
		}
	})

	t.Run("transient_error_passes_through", func(t *testing.T) {
		err := mapPiParseError(&runner.TransientError{Reason: "rate_limit", Err: fmt.Errorf("429")})

		var te *runner.TransientError
		if !errors.As(err, &te) {
			t.Fatalf("expected runner.TransientError, got %T: %v", err, err)
		}
	})

	t.Run("generic_error_becomes_parse_error", func(t *testing.T) {
		err := mapPiParseError(fmt.Errorf("something unexpected"))

		var pe *runner.ParseError
		if !errors.As(err, &pe) {
			t.Fatalf("expected runner.ParseError, got %T: %v", err, err)
		}
	})
}

// toEnvMap converts a []string of "KEY=VALUE" entries to a map.
func toEnvMap(env []string) map[string]string {
	result := make(map[string]string, len(env))
	for _, entry := range env {
		parts := strings.SplitN(entry, "=", 2)
		if len(parts) == 2 {
			result[parts[0]] = parts[1]
		}
	}
	return result
}

// piContainsPath reports whether paths includes the given entry.
func piContainsPath(paths []string, want string) bool {
	for _, path := range paths {
		if path == want {
			return true
		}
	}
	return false
}

// assertContains checks that a string slice contains the given value.
func assertContains(t *testing.T, slice []string, value string) {
	t.Helper()
	for _, item := range slice {
		if item == value {
			return
		}
	}
	t.Errorf("slice %v does not contain %q", slice, value)
}

// assertNotContains fails when args includes the given bare argument.
func assertNotContains(t *testing.T, args []string, value string) {
	t.Helper()
	for _, arg := range args {
		if arg == value {
			t.Errorf("args %v must not contain %q", args, value)
			return
		}
	}
}

// assertContainsArgPair checks that args contains flag followed by value.
func assertContainsArgPair(t *testing.T, args []string, flag, value string) {
	t.Helper()
	for idx, arg := range args {
		if arg == flag && idx+1 < len(args) && args[idx+1] == value {
			return
		}
	}
	t.Errorf("args %v does not contain %s %s", args, flag, value)
}
