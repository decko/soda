package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEffectivePiModel(t *testing.T) {
	t.Run("pi_model_wins", func(t *testing.T) {
		cfg := &Config{Model: "global-model", Pi: PiConfig{Model: "pi-model"}}
		if got := cfg.EffectivePiModel(); got != "pi-model" {
			t.Errorf("EffectivePiModel() = %q, want pi-model", got)
		}
	})

	t.Run("falls_back_to_global_model", func(t *testing.T) {
		cfg := &Config{Model: "global-model"}
		if got := cfg.EffectivePiModel(); got != "global-model" {
			t.Errorf("EffectivePiModel() = %q, want global-model", got)
		}
	})

	t.Run("empty_when_nothing_configured", func(t *testing.T) {
		cfg := &Config{}
		if got := cfg.EffectivePiModel(); got != "" {
			t.Errorf("EffectivePiModel() = %q, want empty", got)
		}
	})
}

func TestValidatePi(t *testing.T) {
	t.Run("ignored_when_runner_is_not_pi", func(t *testing.T) {
		cfg := &Config{
			Runner: "claude",
			Pi:     PiConfig{Provider: "anthropic", APIKeyHelper: "/bin/key", APIKeyEnv: "KEY"},
		}
		if err := cfg.ValidatePi(); err != nil {
			t.Errorf("unexpected error for non-pi runner: %v", err)
		}
	})

	t.Run("provider_without_model_is_an_error", func(t *testing.T) {
		cfg := &Config{Runner: "pi", Pi: PiConfig{Provider: "anthropic"}}
		err := cfg.ValidatePi()
		if err == nil || !strings.Contains(err.Error(), "requires a model") {
			t.Fatalf("expected provider-requires-model error, got %v", err)
		}
	})

	t.Run("provider_with_global_model_is_valid", func(t *testing.T) {
		cfg := &Config{Runner: "pi", Model: "claude-sonnet-4-6", Pi: PiConfig{Provider: "anthropic"}}
		if err := cfg.ValidatePi(); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("provider_with_pi_model_is_valid", func(t *testing.T) {
		cfg := &Config{Runner: "pi", Pi: PiConfig{Provider: "anthropic", Model: "claude-sonnet-4-6"}}
		if err := cfg.ValidatePi(); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("helper_and_env_conflict", func(t *testing.T) {
		cfg := &Config{
			Runner: "pi",
			Model:  "claude-sonnet-4-6",
			Pi:     PiConfig{APIKeyHelper: "/bin/key", APIKeyEnv: "KEY"},
		}
		err := cfg.ValidatePi()
		if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
			t.Fatalf("expected mutual-exclusion error, got %v", err)
		}
	})

	t.Run("whitespace_env_is_treated_as_unset", func(t *testing.T) {
		cfg := &Config{
			Runner: "pi",
			Model:  "claude-sonnet-4-6",
			Pi:     PiConfig{APIKeyHelper: "/bin/key", APIKeyEnv: "  	 "},
		}
		if err := cfg.ValidatePi(); err != nil {
			t.Errorf("whitespace-only api_key_env must not conflict with helper: %v", err)
		}
	})

	t.Run("whitespace_env_does_not_require_model", func(t *testing.T) {
		cfg := &Config{Runner: "pi", Pi: PiConfig{APIKeyEnv: "  	 "}}
		if err := cfg.ValidatePi(); err != nil {
			t.Errorf("whitespace-only api_key_env must behave as unset: %v", err)
		}
	})

	t.Run("no_provider_or_model_is_allowed", func(t *testing.T) {
		cfg := &Config{Runner: "pi"}
		if err := cfg.ValidatePi(); err != nil {
			t.Errorf("ambient pi configuration must be valid: %v", err)
		}
	})

	t.Run("key_without_model_is_an_error", func(t *testing.T) {
		cfg := &Config{Runner: "pi", Pi: PiConfig{APIKeyEnv: "KEY"}}
		err := cfg.ValidatePi()
		if err == nil || !strings.Contains(err.Error(), "requires a model") {
			t.Fatalf("expected resolved-key-requires-model error, got %v", err)
		}
	})

	t.Run("sandbox_proxy_is_rejected", func(t *testing.T) {
		cfg := &Config{
			Runner:  "pi",
			Model:   "claude-sonnet-4-6",
			Sandbox: SandboxConfig{Enabled: true, Proxy: SandboxProxyConfig{Enabled: true}},
		}
		err := cfg.ValidatePi()
		if err == nil || !strings.Contains(err.Error(), "sandbox.proxy") {
			t.Fatalf("expected sandbox.proxy rejection, got %v", err)
		}
	})

	t.Run("sandbox_without_proxy_is_allowed", func(t *testing.T) {
		cfg := &Config{
			Runner:  "pi",
			Model:   "claude-sonnet-4-6",
			Sandbox: SandboxConfig{Enabled: true},
		}
		if err := cfg.ValidatePi(); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})
}

func TestLoad_PiTildeExpansion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	dir := t.TempDir()
	path := filepath.Join(dir, "soda.yaml")
	content := "runner: pi\n" +
		"model: claude-sonnet-4-6\n" +
		"pi:\n" +
		"  binary: ~/bin/pi\n" +
		"  agent_dir: ~/.pi/agent\n" +
		"  api_key_helper: ~/bin/get-pi-key\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Pi.Binary != filepath.Join(home, "bin/pi") {
		t.Errorf("Pi.Binary = %q, want expanded path", cfg.Pi.Binary)
	}
	if cfg.Pi.AgentDir != filepath.Join(home, ".pi/agent") {
		t.Errorf("Pi.AgentDir = %q, want expanded path", cfg.Pi.AgentDir)
	}
	if cfg.Pi.APIKeyHelper != filepath.Join(home, "bin/get-pi-key") {
		t.Errorf("Pi.APIKeyHelper = %q, want expanded path", cfg.Pi.APIKeyHelper)
	}
}
