package config

import (
	"os"
	"path/filepath"
	"strconv"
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

	t.Run("blank_env_name_is_an_error", func(t *testing.T) {
		cfg := &Config{
			Runner: "pi",
			Model:  "claude-sonnet-4-6",
			Pi:     PiConfig{APIKeyHelper: "/bin/key", APIKeyEnv: "  	 "},
		}
		err := cfg.ValidatePi()
		if err == nil || !strings.Contains(err.Error(), "api_key_env is blank") {
			t.Fatalf("expected blank api_key_env error, got %v", err)
		}
	})

	t.Run("blank_env_name_is_an_error_without_model", func(t *testing.T) {
		cfg := &Config{Runner: "pi", Pi: PiConfig{APIKeyEnv: "  	 "}}
		err := cfg.ValidatePi()
		if err == nil || !strings.Contains(err.Error(), "api_key_env is blank") {
			t.Fatalf("expected blank api_key_env error, got %v", err)
		}
	})

	t.Run("padded_env_name_is_trimmed", func(t *testing.T) {
		cfg := &Config{Runner: "pi", Model: "m", Pi: PiConfig{APIKeyEnv: "  KEY  "}}
		if got := cfg.Pi.EffectiveAPIKeyEnv(); got != "KEY" {
			t.Errorf("EffectiveAPIKeyEnv() = %q, want KEY", got)
		}
		if err := cfg.ValidatePi(); err != nil {
			t.Errorf("padded api_key_env should be trimmed and valid: %v", err)
		}
	})

	t.Run("empty_env_name_is_unset", func(t *testing.T) {
		cfg := &Config{Runner: "pi", Pi: PiConfig{APIKeyEnv: ""}}
		if err := cfg.ValidatePi(); err != nil {
			t.Errorf("empty api_key_env means unset/ambient and must be valid: %v", err)
		}
	})

	t.Run("env_name_allows_os_supported_characters", func(t *testing.T) {
		for _, name := range []string{"a-b", "a.b", "1KEY", "KEYé"} {
			cfg := &Config{Runner: "pi", Model: "m", Pi: PiConfig{APIKeyEnv: name}}
			if err := cfg.ValidatePi(); err != nil {
				t.Errorf("api_key_env %q should be accepted by the process environment: %v", name, err)
			}
		}
	})

	t.Run("env_name_rejects_equals", func(t *testing.T) {
		cfg := &Config{Runner: "pi", Model: "m", Pi: PiConfig{APIKeyEnv: "KEY=abc"}}
		err := cfg.ValidatePi()
		if err == nil || !strings.Contains(err.Error(), "not a valid environment variable name") {
			t.Fatalf("expected invalid env-name error, got %v", err)
		}
		if strings.Contains(err.Error(), "KEY=abc") {
			t.Fatalf("error echoed the configured value: %v", err)
		}
	})

	t.Run("non_pi_runner_ignores_invalid_env_name", func(t *testing.T) {
		cfg := &Config{Runner: "claude", Pi: PiConfig{APIKeyEnv: "MY KEY"}}
		if err := cfg.ValidatePi(); err != nil {
			t.Errorf("non-pi runner must ignore invalid pi block: %v", err)
		}
	})

	t.Run("invalid_env_name_is_an_error", func(t *testing.T) {
		cfg := &Config{Runner: "pi", Model: "m", Pi: PiConfig{APIKeyEnv: "MY KEY"}}
		err := cfg.ValidatePi()
		if err == nil || !strings.Contains(err.Error(), "not a valid environment variable name") {
			t.Fatalf("expected invalid env-name error, got %v", err)
		}
		if strings.Contains(err.Error(), "MY KEY") {
			t.Fatalf("error echoed the configured value: %v", err)
		}
	})

	t.Run("mutual_exclusion_after_trimming", func(t *testing.T) {
		cfg := &Config{Runner: "pi", Model: "m", Pi: PiConfig{APIKeyHelper: "  /bin/key  ", APIKeyEnv: "  KEY  "}}
		err := cfg.ValidatePi()
		if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
			t.Fatalf("expected mutual-exclusion error after trimming, got %v", err)
		}
	})

	t.Run("blank_helper_is_an_error", func(t *testing.T) {
		cfg := &Config{Runner: "pi", Model: "m", Pi: PiConfig{APIKeyHelper: "  	 "}}
		err := cfg.ValidatePi()
		if err == nil || !strings.Contains(err.Error(), "api_key_helper is blank") {
			t.Fatalf("expected blank api_key_helper error, got %v", err)
		}
	})

	t.Run("padded_helper_is_trimmed", func(t *testing.T) {
		cfg := &Config{Runner: "pi", Model: "m", Pi: PiConfig{APIKeyHelper: "  /bin/key  "}}
		if got := cfg.Pi.EffectiveAPIKeyHelper(); got != "/bin/key" {
			t.Errorf("EffectiveAPIKeyHelper() = %q, want /bin/key", got)
		}
		if err := cfg.ValidatePi(); err != nil {
			t.Errorf("padded api_key_helper should be trimmed and valid: %v", err)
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

	t.Run("invalid_env_key_is_an_error", func(t *testing.T) {
		cfg := &Config{Runner: "pi", Model: "m", Pi: PiConfig{Env: map[string]string{"A=B": "v"}}}
		err := cfg.ValidatePi()
		if err == nil || !strings.Contains(err.Error(), "env key") {
			t.Fatalf("expected invalid-env-key error, got %v", err)
		}
	})

	t.Run("env_value_with_nul_is_an_error", func(t *testing.T) {
		cfg := &Config{Runner: "pi", Model: "m", Pi: PiConfig{Env: map[string]string{"KEY": "a\x00b"}}}
		err := cfg.ValidatePi()
		if err == nil || !strings.Contains(err.Error(), "NUL") {
			t.Fatalf("expected NUL-env-value error, got %v", err)
		}
	})

	t.Run("valid_env_map_is_allowed", func(t *testing.T) {
		cfg := &Config{Runner: "pi", Model: "m", Pi: PiConfig{Env: map[string]string{"KEY": "", "OTHER": "value"}}}
		if err := cfg.ValidatePi(); err != nil {
			t.Errorf("unexpected error: %v", err)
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

func TestLoad_PiAgentDirResolution(t *testing.T) {
	dir := t.TempDir()
	subdir := filepath.Join(dir, "project")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	absolute := filepath.Join(dir, "abs-agent")

	tests := []struct {
		name    string
		agent   string
		want    string
		wantErr bool
	}{
		{name: "unset_stays_empty", agent: "", want: ""},
		{name: "whitespace_only_is_unset", agent: "   ", want: ""},
		{name: "relative_resolves_against_config_dir", agent: "./pi-agent", want: filepath.Join(subdir, "pi-agent")},
		{name: "relative_with_parent_segments", agent: "../shared/agent", want: filepath.Join(dir, "shared/agent")},
		{name: "absolute_preserved", agent: absolute, want: absolute},
		{name: "tilde_expands_to_home", agent: "~/pi-agent", want: filepath.Join(dir, "pi-agent")},
		{name: "bare_tilde_is_rejected", agent: "~", wantErr: true},
		{name: "tilde_user_is_rejected", agent: "~user/agent", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("HOME", dir)
			path := filepath.Join(subdir, "soda.yaml")
			content := "runner: pi\nmodel: m\n"
			if tt.agent != "" {
				content += "pi:\n  agent_dir: " + strconv.Quote(tt.agent) + "\n"
			} else {
				content += "pi:\n  provider: anthropic\n"
			}
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatalf("write config: %v", err)
			}

			// Load from a different working directory to prove relative paths
			// are anchored at the config file directory, not the process cwd.
			t.Chdir(t.TempDir())

			cfg, err := Load(path)
			if tt.wantErr {
				if err == nil {
					t.Fatal("Load succeeded, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.Pi.AgentDir != tt.want {
				t.Errorf("Pi.AgentDir = %q, want %q", cfg.Pi.AgentDir, tt.want)
			}
		})
	}

	t.Run("relative_config_path", func(t *testing.T) {
		path := filepath.Join(subdir, "soda.yaml")
		content := "runner: pi\nmodel: m\npi:\n  agent_dir: ./pi-agent\n"
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write config: %v", err)
		}
		t.Chdir(dir)
		cfg, err := Load(filepath.Join("project", "soda.yaml"))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		want := filepath.Join(subdir, "pi-agent")
		if cfg.Pi.AgentDir != want {
			t.Errorf("Pi.AgentDir = %q, want %q", cfg.Pi.AgentDir, want)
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
