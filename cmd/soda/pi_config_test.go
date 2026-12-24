package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/decko/soda/internal/config"
)

// piEnv returns a doctorEnv with the parsed config pre-populated, following the
// allPassEnv fixture used by the other doctor tests.
func piEnv(cfg *config.Config) *doctorEnv {
	env := allPassEnv()
	env.ParsedConfig = cfg
	// Helper checks need real filesystem semantics; the allPassEnv fixture
	// reports every path as an executable directory.
	env.Stat = os.Stat
	return env
}

func TestCheckPiAuth_SkippedWithoutPiRunner(t *testing.T) {
	tests := map[string]*config.Config{
		"nil_config":              nil,
		"claude_runner":           {Runner: "claude"},
		"opencode_runner":         {Runner: "opencode"},
		"claude_invalid_pi_block": {Runner: "claude", Pi: config.PiConfig{APIKeyEnv: "MY KEY"}},
	}
	for name, cfg := range tests {
		t.Run(name, func(t *testing.T) {
			r := checkPiAuth(piEnv(cfg))
			if !r.skipped {
				t.Fatalf("expected skipped check, got %+v", r)
			}
		})
	}
}

func TestCheckPiAuth_Helper(t *testing.T) {
	t.Run("executable_helper_passes", func(t *testing.T) {
		helper := filepath.Join(t.TempDir(), "get-key")
		if err := os.WriteFile(helper, []byte("#!/bin/sh\necho sk-test\n"), 0o755); err != nil {
			t.Fatalf("write helper: %v", err)
		}
		cfg := &config.Config{Runner: "pi", Model: "m", Pi: config.PiConfig{APIKeyHelper: helper}}
		r := checkPiAuth(piEnv(cfg))
		if !r.passed || !r.required {
			t.Fatalf("expected required pass, got %+v", r)
		}
		if !strings.Contains(r.detail, "api_key_helper") {
			t.Errorf("detail = %q", r.detail)
		}
	})

	t.Run("missing_helper_fails", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyHelper: filepath.Join(t.TempDir(), "nope")},
		}
		r := checkPiAuth(piEnv(cfg))
		if r.passed || !r.required {
			t.Fatalf("expected required failure, got %+v", r)
		}
		if r.fix == "" {
			t.Error("expected a fix suggestion")
		}
	})

	t.Run("non_executable_helper_fails", func(t *testing.T) {
		helper := filepath.Join(t.TempDir(), "not-executable")
		if err := os.WriteFile(helper, []byte("data"), 0o644); err != nil {
			t.Fatalf("write helper: %v", err)
		}
		cfg := &config.Config{Runner: "pi", Model: "m", Pi: config.PiConfig{APIKeyHelper: helper}}
		r := checkPiAuth(piEnv(cfg))
		if r.passed {
			t.Fatalf("expected failure for non-executable helper, got %+v", r)
		}
		if !strings.Contains(r.fix, "chmod") {
			t.Errorf("fix = %q, want chmod hint", r.fix)
		}
	})

	t.Run("directory_helper_fails", func(t *testing.T) {
		cfg := &config.Config{Runner: "pi", Model: "m", Pi: config.PiConfig{APIKeyHelper: t.TempDir()}}
		r := checkPiAuth(piEnv(cfg))
		if r.passed {
			t.Fatalf("expected failure for directory helper, got %+v", r)
		}
		if !strings.Contains(r.detail, "not executable") {
			t.Errorf("detail = %q", r.detail)
		}
	})

	t.Run("blank_helper_fails", func(t *testing.T) {
		cfg := &config.Config{Runner: "pi", Model: "m", Pi: config.PiConfig{APIKeyHelper: "  	 "}}
		r := checkPiAuth(piEnv(cfg))
		if r.passed || !r.required {
			t.Fatalf("expected required failure for blank helper, got %+v", r)
		}
		if !strings.Contains(r.detail, "api_key_helper is blank") {
			t.Errorf("detail = %q", r.detail)
		}
	})

	t.Run("provider_without_model_fails", func(t *testing.T) {
		cfg := &config.Config{Runner: "pi", Pi: config.PiConfig{Provider: "anthropic"}}
		r := checkPiAuth(piEnv(cfg))
		if r.passed || !r.required {
			t.Fatalf("expected required failure for provider without model, got %+v", r)
		}
		if !strings.Contains(r.detail, "requires a model") {
			t.Errorf("detail = %q", r.detail)
		}
	})

	t.Run("missing_agent_dir_fails", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{AgentDir: filepath.Join(t.TempDir(), "missing")},
		}
		r := checkPiAuth(piEnv(cfg))
		if r.passed || !r.required {
			t.Fatalf("expected required failure for missing agent_dir, got %+v", r)
		}
		if !strings.Contains(r.detail, "does not exist") {
			t.Errorf("detail = %q", r.detail)
		}
	})

	t.Run("non_directory_agent_dir_fails", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "agent-file")
		if err := os.WriteFile(path, []byte("file"), 0o644); err != nil {
			t.Fatalf("write file: %v", err)
		}
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{AgentDir: path},
		}
		r := checkPiAuth(piEnv(cfg))
		if r.passed || !r.required {
			t.Fatalf("expected required failure for non-directory agent_dir, got %+v", r)
		}
		if !strings.Contains(r.detail, "not a directory") {
			t.Errorf("detail = %q", r.detail)
		}
	})

	t.Run("inaccessible_agent_dir_fails", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{AgentDir: "/locked/agent"},
		}
		env := piEnv(cfg)
		env.Stat = func(string) (os.FileInfo, error) {
			return nil, errors.New("permission denied")
		}
		r := checkPiAuth(env)
		if r.passed || !r.required {
			t.Fatalf("expected required failure for inaccessible agent_dir, got %+v", r)
		}
		if !strings.Contains(r.detail, "not accessible") {
			t.Errorf("detail = %q", r.detail)
		}
	})
}

func TestCheckPiAuth_Env(t *testing.T) {
	t.Run("set_variable_passes", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyEnv: "PI_TEST_KEY"},
		}
		env := piEnv(cfg)
		env.Getenv = func(key string) string {
			if key == "PI_TEST_KEY" {
				return "sk-test"
			}
			return ""
		}
		r := checkPiAuth(env)
		if !r.passed || !r.required {
			t.Fatalf("expected required pass, got %+v", r)
		}
	})

	t.Run("unset_variable_fails", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyEnv: "PI_TEST_KEY"},
		}
		env := piEnv(cfg)
		env.Getenv = func(string) string { return "" }
		r := checkPiAuth(env)
		if r.passed || !r.required {
			t.Fatalf("expected required failure, got %+v", r)
		}
		if !strings.Contains(r.detail, "PI_TEST_KEY") {
			t.Errorf("detail = %q", r.detail)
		}
	})

	t.Run("whitespace_variable_fails", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyEnv: "PI_TEST_KEY"},
		}
		env := piEnv(cfg)
		env.Getenv = func(string) string { return " 	\n" }
		r := checkPiAuth(env)
		if r.passed || !r.required {
			t.Fatalf("expected required failure for whitespace-only value, got %+v", r)
		}
		if !strings.Contains(r.detail, "not set, empty, or whitespace-only") {
			t.Errorf("detail = %q", r.detail)
		}
	})

	t.Run("whitespace_name_fails", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Pi:     config.PiConfig{APIKeyEnv: "  	 "},
		}
		env := piEnv(cfg)
		env.RunCmd = func(string, ...string) (string, error) {
			t.Error("auth check must not run for a blank env name")
			return "", nil
		}
		r := checkPiAuth(env)
		if r.passed || !r.required {
			t.Fatalf("expected required failure for blank env name, got %+v", r)
		}
		if !strings.Contains(r.detail, "api_key_env is blank") {
			t.Errorf("detail = %q", r.detail)
		}
		if strings.Contains(r.fix, "export") {
			t.Errorf("fix = %q, must not suggest exporting an invalid name", r.fix)
		}
	})

	t.Run("padded_variable_uses_trimmed_name", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyEnv: "  PI_TEST_KEY  "},
		}
		env := piEnv(cfg)
		var lookedUp string
		env.Getenv = func(key string) string {
			lookedUp = key
			if key == "PI_TEST_KEY" {
				return "sk-test"
			}
			return ""
		}
		r := checkPiAuth(env)
		if !r.passed || !r.required {
			t.Fatalf("expected required pass, got %+v", r)
		}
		if lookedUp != "PI_TEST_KEY" {
			t.Errorf("Getenv looked up %q, want trimmed PI_TEST_KEY", lookedUp)
		}
	})

	t.Run("empty_variable_name_is_ambient", func(t *testing.T) {
		cfg := &config.Config{Runner: "pi", Model: "m", Pi: config.PiConfig{APIKeyEnv: ""}}
		env := piEnv(cfg)
		env.RunCmd = func(name string, args ...string) (string, error) {
			if name == "pi" && len(args) > 0 && args[0] == "auth" {
				return `{"status":"ready","provider":"anthropic","authType":"api_key"}`, nil
			}
			return "", nil
		}
		r := checkPiAuth(env)
		if !r.passed || !r.required {
			t.Fatalf("expected delegate pass for ambient auth, got %+v", r)
		}
	})

	t.Run("invalid_variable_name_fails", func(t *testing.T) {
		cfg := &config.Config{Runner: "pi", Model: "m", Pi: config.PiConfig{APIKeyEnv: "MY KEY"}}
		env := piEnv(cfg)
		r := checkPiAuth(env)
		if r.passed || !r.required {
			t.Fatalf("expected failure for invalid env name, got %+v", r)
		}
		if strings.Contains(r.fix, "export") {
			t.Errorf("fix = %q, must not suggest exporting an invalid name", r.fix)
		}
	})

	t.Run("non_shell_safe_name_gets_plain_fix", func(t *testing.T) {
		cfg := &config.Config{Runner: "pi", Model: "m", Pi: config.PiConfig{APIKeyEnv: "a-b"}}
		env := piEnv(cfg)
		env.Getenv = func(string) string { return "" }
		r := checkPiAuth(env)
		if r.passed || !r.required {
			t.Fatalf("expected failure for unset variable, got %+v", r)
		}
		if strings.Contains(r.fix, "export") {
			t.Errorf("fix = %q, must not emit an export hint for a non-shell-safe name", r.fix)
		}
		if !strings.Contains(r.fix, "env -- 'a-b=<api-key>' soda") {
			t.Errorf("fix = %q, want actionable env hint", r.fix)
		}
		if !strings.Contains(r.detail, "not set, empty, or whitespace-only") {
			t.Errorf("detail = %q", r.detail)
		}
	})

	t.Run("mutual_exclusion_fails", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyHelper: "/bin/key", APIKeyEnv: "PI_TEST_KEY"},
		}
		env := piEnv(cfg)
		env.Getenv = func(string) string { return "sk-test" }
		r := checkPiAuth(env)
		if r.passed || !r.required {
			t.Fatalf("expected failure for helper+env, got %+v", r)
		}
		if !strings.Contains(r.detail, "mutually exclusive") {
			t.Errorf("detail = %q", r.detail)
		}
	})

	t.Run("padded_helper_uses_trimmed_path", func(t *testing.T) {
		helper := filepath.Join(t.TempDir(), "get key")
		if err := os.WriteFile(helper, []byte("#!/bin/sh\necho sk-test\n"), 0o755); err != nil {
			t.Fatalf("write helper: %v", err)
		}
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyHelper: "  " + helper + "  "},
		}
		env := piEnv(cfg)
		var statted string
		env.Stat = func(path string) (os.FileInfo, error) {
			statted = path
			return os.Stat(path)
		}
		r := checkPiAuth(env)
		if !r.passed || !r.required {
			t.Fatalf("expected pass for padded helper, got %+v", r)
		}
		if statted != helper {
			t.Errorf("Stat(%q), want trimmed %q", statted, helper)
		}
	})

	t.Run("helper_with_spaces_quotes_fix_hint", func(t *testing.T) {
		helper := filepath.Join(t.TempDir(), "get key")
		if err := os.WriteFile(helper, []byte("data"), 0o644); err != nil {
			t.Fatalf("write helper: %v", err)
		}
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyHelper: helper},
		}
		env := piEnv(cfg)
		r := checkPiAuth(env)
		if r.passed {
			t.Fatalf("expected failure for non-executable helper, got %+v", r)
		}
		want := "chmod +x -- '" + helper + "'"
		if !strings.Contains(r.fix, want) {
			t.Errorf("fix = %q, want quoted path %q", r.fix, want)
		}
	})
}

func TestCheckPiAuth_AppliesPiEnv(t *testing.T) {
	newCfg := func(t *testing.T, envValue string) *config.Config {
		t.Helper()
		return &config.Config{
			Runner: "pi",
			Pi: config.PiConfig{
				Provider: "anthropic",
				Model:    "claude-sonnet-4-6",
				AgentDir: t.TempDir(),
				Env:      map[string]string{"PI_AUTH_TEST": envValue},
			},
		}
	}

	t.Run("success_uses_pi_env", func(t *testing.T) {
		cfg := newCfg(t, "ready")
		env := piEnv(cfg)
		var gotEnv map[string]string
		var gotArgs []string
		env.RunCmd = func(string, ...string) (string, error) {
			t.Fatal("RunCmd must not be used when RunCmdWithEnv is available")
			return "", nil
		}
		env.RunCmdWithEnv = func(name string, args []string, extraEnv map[string]string) (string, error) {
			gotArgs = append([]string{}, args...)
			gotEnv = make(map[string]string, len(extraEnv))
			for key, value := range extraEnv {
				gotEnv[key] = value
			}
			if name == "pi" && len(args) > 0 && args[0] == "auth" && extraEnv["PI_AUTH_TEST"] == "ready" {
				return `{"status":"ready","provider":"anthropic","authType":"oauth"}`, nil
			}
			return `{"status":"not_ready","provider":"anthropic","reason":"missing_env"}`, errors.New("exit status 1")
		}
		r := checkPiAuth(env)
		if !r.passed || !r.required {
			t.Fatalf("expected required pass, got %+v", r)
		}
		if !reflect.DeepEqual(gotEnv, map[string]string{"PI_AUTH_TEST": "ready"}) {
			t.Errorf("RunCmdWithEnv extraEnv = %v, want PI_AUTH_TEST=ready", gotEnv)
		}
		wantArgs := []string{"auth", "check", "--json", "--no-refresh", "--provider", "anthropic", "--agent-dir", cfg.Pi.AgentDir}
		if !reflect.DeepEqual(gotArgs, wantArgs) {
			t.Errorf("RunCmdWithEnv args = %v, want %v", gotArgs, wantArgs)
		}
	})

	t.Run("failure_is_reported", func(t *testing.T) {
		cfg := newCfg(t, "missing")
		env := piEnv(cfg)
		env.RunCmdWithEnv = func(name string, args []string, extraEnv map[string]string) (string, error) {
			if !reflect.DeepEqual(extraEnv, map[string]string{"PI_AUTH_TEST": "missing"}) {
				t.Errorf("extraEnv = %v, want cfg.Pi.Env", extraEnv)
			}
			return `{"status":"not_ready","provider":"anthropic","reason":"missing_env"}`, errors.New("exit status 1")
		}
		r := checkPiAuth(env)
		if r.passed || !r.required {
			t.Fatalf("expected required failure, got %+v", r)
		}
		if !strings.Contains(r.detail, "missing_env") {
			t.Errorf("detail = %q", r.detail)
		}
	})

	t.Run("fallback_without_env_runner_fails_when_env_set", func(t *testing.T) {
		env := piEnv(newCfg(t, "ready"))
		r := checkPiAuth(env)
		if r.passed || !r.required {
			t.Fatalf("expected failure when pi.env cannot be applied, got %+v", r)
		}
		if !strings.Contains(r.detail, "cannot apply pi.env") {
			t.Errorf("detail = %q", r.detail)
		}
	})
}

func TestDefaultDoctorEnvRunCmdWithEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	t.Setenv("INHERITED_TEST", "inherited")
	t.Setenv("OVERRIDDEN_TEST", "old")

	env := defaultDoctorEnv()
	out, err := env.RunCmdWithEnv("sh", []string{"-c", `printf '%s|%s|%s' "$INHERITED_TEST" "$PI_AUTH_TEST" "$OVERRIDDEN_TEST"`},
		map[string]string{"PI_AUTH_TEST": "from-env", "OVERRIDDEN_TEST": "new"})
	if err != nil {
		t.Fatalf("RunCmdWithEnv: %v", err)
	}
	if out != "inherited|from-env|new" {
		t.Errorf("output = %q, want inherited|from-env|new", out)
	}
}

func TestMergeDoctorEnv(t *testing.T) {
	tests := []struct {
		name  string
		base  []string
		extra map[string]string
		want  []string
	}{
		{
			name:  "overrides_and_sorted_new_keys",
			base:  []string{"A=old", "B=keep", "C=old"},
			extra: map[string]string{"A": "new", "C": "newer", "Z": "last"},
			want:  []string{"B=keep", "A=new", "C=newer", "Z=last"},
		},
		{
			name:  "nil_extra_keeps_base",
			base:  []string{"A=1", "B=2"},
			extra: nil,
			want:  []string{"A=1", "B=2"},
		},
		{
			name:  "empty_base",
			base:  nil,
			extra: map[string]string{"A": "1"},
			want:  []string{"A=1"},
		},
		{
			name:  "empty_value_is_preserved",
			base:  []string{"A=1"},
			extra: map[string]string{"A": ""},
			want:  []string{"A="},
		},
		{
			name:  "malformed_extra_keys_are_skipped",
			base:  []string{"KEEP=1"},
			extra: map[string]string{"": "empty", "A=B": "bad", "A\x00B": "nul", "GOOD": "ok", "NULVAL": "a\x00b"},
			want:  []string{"KEEP=1", "GOOD=ok"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mergeDoctorEnv(tt.base, tt.extra)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("mergeDoctorEnv() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCheckPiAuth_DelegatesToPi(t *testing.T) {
	newEnv := func(t *testing.T, output string, err error) (*doctorEnv, *[]string, string) {
		t.Helper()
		agentDir := t.TempDir()
		cfg := &config.Config{
			Runner: "pi",
			Pi:     config.PiConfig{Provider: "anthropic", Model: "claude-sonnet-4-6", AgentDir: agentDir},
		}
		env := piEnv(cfg)
		var captured []string
		env.RunCmd = func(name string, args ...string) (string, error) {
			if name == "pi" && len(args) > 0 && args[0] == "auth" {
				captured = append([]string{}, args...)
				return output, err
			}
			return "", nil
		}
		return env, &captured, agentDir
	}

	t.Run("ready_provider", func(t *testing.T) {
		env, captured, agentDir := newEnv(t, `{"status":"ready","provider":"anthropic","authType":"api_key"}`, nil)
		r := checkPiAuth(env)
		if !r.passed || !r.required {
			t.Fatalf("expected required pass, got %+v", r)
		}
		if !strings.Contains(r.detail, "anthropic") || !strings.Contains(r.detail, "api_key") {
			t.Errorf("detail = %q", r.detail)
		}
		args := strings.Join(*captured, " ")
		if !strings.Contains(args, "check") || !strings.Contains(args, "--json") || !strings.Contains(args, "--no-refresh") {
			t.Errorf("auth check args = %q", args)
		}
		if !strings.Contains(args, "--provider anthropic") {
			t.Errorf("args should pass the provider: %q", args)
		}
		if !strings.Contains(args, "--agent-dir "+agentDir) {
			t.Errorf("args should pass the agent dir: %q", args)
		}
	})

	t.Run("ready_provider_with_stderr_noise", func(t *testing.T) {
		// RunCmd merges stderr into stdout; Pi may warn before the JSON.
		env, _, _ := newEnv(t, "Warning: no session dir\n"+`{"status":"ready","provider":"anthropic","authType":"api_key"}`, nil)
		r := checkPiAuth(env)
		if !r.passed {
			t.Fatalf("expected pass despite leading diagnostics, got %+v", r)
		}
	})

	t.Run("not_ready_provider", func(t *testing.T) {
		env, _, _ := newEnv(t, `{"status":"not_ready","provider":"anthropic","reason":"credentials_not_configured"}`, errors.New("exit status 1"))
		r := checkPiAuth(env)
		if r.passed || !r.required {
			t.Fatalf("expected required failure, got %+v", r)
		}
		if !strings.Contains(r.detail, "credentials_not_configured") {
			t.Errorf("detail = %q", r.detail)
		}
		if !strings.Contains(r.fix, "pi.api_key_helper") {
			t.Errorf("fix = %q", r.fix)
		}
	})

	t.Run("invalid_credentials", func(t *testing.T) {
		env, _, _ := newEnv(t, `{"status":"invalid","provider":"anthropic","reason":"expired"}`, errors.New("exit status 2"))
		r := checkPiAuth(env)
		if r.passed {
			t.Fatalf("expected failure, got %+v", r)
		}
		if !strings.Contains(r.fix, "pi auth login") {
			t.Errorf("fix = %q", r.fix)
		}
	})

	t.Run("unparseable_output", func(t *testing.T) {
		env, _, _ := newEnv(t, "not json", errors.New("boom"))
		r := checkPiAuth(env)
		if r.passed {
			t.Fatalf("expected failure, got %+v", r)
		}
	})
}

func TestCheckPiAuth_SkipsAmbientWithoutProvider(t *testing.T) {
	// Pi's auth check requires --provider or --model; with neither configured
	// soda cannot ask, and the run is still valid (Pi uses its default model).
	cfg := &config.Config{Runner: "pi"}
	env := piEnv(cfg)
	env.RunCmd = func(string, ...string) (string, error) {
		t.Error("auth check must not run without a provider or model")
		return "", nil
	}

	r := checkPiAuth(env)
	if !r.skipped {
		t.Fatalf("expected skipped check, got %+v", r)
	}
}

func TestCheckPi_UsesConfiguredBinary(t *testing.T) {
	cfg := &config.Config{Runner: "pi", Model: "m", Pi: config.PiConfig{Binary: "/opt/pi/bin/pi"}}
	env := piEnv(cfg)
	var lookedUp string
	env.LookPath = func(file string) (string, error) {
		lookedUp = file
		return "/opt/pi/bin/pi", nil
	}
	env.RunCmd = func(name string, args ...string) (string, error) {
		if name == "/opt/pi/bin/pi" && len(args) > 0 && args[0] == "--version" {
			return "1.8.0", nil
		}
		return "", nil
	}

	r := checkPi(env)
	if !r.passed {
		t.Fatalf("expected pass, got %+v", r)
	}
	if lookedUp != "/opt/pi/bin/pi" {
		t.Errorf("LookPath(%q), want the configured binary", lookedUp)
	}
	if !strings.Contains(r.detail, "1.8.0") {
		t.Errorf("detail = %q, want version", r.detail)
	}
}

func TestValidatePiConfig(t *testing.T) {
	statOK := func(string) (os.FileInfo, error) { return os.Stat(os.Args[0]) }
	getenvSet := func(string) string { return "sk-test" }
	getenvUnset := func(string) string { return "" }

	t.Run("not_selected", func(t *testing.T) {
		cfg := &config.Config{Runner: "claude"}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, getenvUnset, statOK)
		if result.hasErrors() || len(result.warnings) != 0 {
			t.Fatalf("unexpected findings: %+v", result)
		}
		if !strings.Contains(buf.String(), "pi: not selected") {
			t.Errorf("output = %q", buf.String())
		}
	})

	t.Run("provider_and_model_reported", func(t *testing.T) {
		cfg := &config.Config{Runner: "pi", Pi: config.PiConfig{Provider: "anthropic", Model: "claude-sonnet-4-6"}}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, getenvUnset, statOK)
		if result.hasErrors() {
			t.Fatalf("unexpected errors: %v", result.errors)
		}
		if !strings.Contains(buf.String(), "provider anthropic, model claude-sonnet-4-6") {
			t.Errorf("output = %q", buf.String())
		}
	})

	t.Run("mutual_exclusion_is_an_error", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyHelper: "/bin/key", APIKeyEnv: "KEY"},
		}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, getenvSet, statOK)
		if !result.hasErrors() {
			t.Fatal("expected an error")
		}
		if !strings.Contains(result.errors[0], "mutually exclusive") {
			t.Errorf("errors = %v", result.errors)
		}
	})

	t.Run("missing_helper_file_is_an_error", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyHelper: "/nonexistent/key"},
		}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, getenvUnset, func(string) (os.FileInfo, error) {
			return nil, errors.New("no such file")
		})
		if !result.hasErrors() {
			t.Fatal("expected an error")
		}
		if !strings.Contains(result.errors[0], "api_key_helper") {
			t.Errorf("errors = %v", result.errors)
		}
	})

	t.Run("non_executable_helper_is_an_error", func(t *testing.T) {
		helper := filepath.Join(t.TempDir(), "not-executable")
		if err := os.WriteFile(helper, []byte("data"), 0o644); err != nil {
			t.Fatalf("write helper: %v", err)
		}
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyHelper: helper},
		}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, getenvUnset, os.Stat)
		if !result.hasErrors() {
			t.Fatal("expected an error for a non-executable helper")
		}
		if !strings.Contains(result.errors[0], "not executable") {
			t.Errorf("errors = %v", result.errors)
		}
	})

	t.Run("directory_helper_is_an_error", func(t *testing.T) {
		result := &validationResult{}
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyHelper: t.TempDir()},
		}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, getenvUnset, os.Stat)
		if !result.hasErrors() {
			t.Fatal("expected an error for a directory helper")
		}
		if !strings.Contains(result.errors[0], "not executable") {
			t.Errorf("errors = %v", result.errors)
		}
	})

	t.Run("unset_env_is_an_error", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyEnv: "PI_KEY"},
		}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, getenvUnset, statOK)
		if !result.hasErrors() {
			t.Fatal("expected an error for an unset api_key_env variable")
		}
		if len(result.errors) != 1 {
			t.Errorf("errors = %v, want exactly one error", result.errors)
		}
		if len(result.warnings) != 0 {
			t.Errorf("warnings = %v, want no warning", result.warnings)
		}
		if !strings.Contains(result.errors[0], "PI_KEY") || !strings.Contains(result.errors[0], "not set, empty, or whitespace-only") {
			t.Errorf("errors = %v", result.errors)
		}
	})

	t.Run("whitespace_env_value_is_an_error", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyEnv: "PI_KEY"},
		}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, func(string) string { return " 	\n" }, statOK)
		if !result.hasErrors() {
			t.Fatal("expected an error for a whitespace-only api_key_env value")
		}
		if !strings.Contains(result.errors[0], "PI_KEY") {
			t.Errorf("errors = %v", result.errors)
		}
	})

	t.Run("whitespace_env_name_is_an_error", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyEnv: "  	 "},
		}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, getenvUnset, statOK)
		if !result.hasErrors() {
			t.Fatal("expected an error for a blank api_key_env name")
		}
		if len(result.warnings) != 0 {
			t.Errorf("warnings = %v, want no warning", result.warnings)
		}
		if !strings.Contains(result.errors[0], "api_key_env is blank") {
			t.Errorf("errors = %v", result.errors)
		}
		if strings.Contains(buf.String(), "ambient") {
			t.Errorf("output = %q, must not claim ambient auth for a blank name", buf.String())
		}
	})

	t.Run("padded_env_name_lookup_uses_trimmed_name", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyEnv: "  PI_KEY  "},
		}
		result := &validationResult{}
		var buf bytes.Buffer
		getenv := func(key string) string {
			if key == "PI_KEY" {
				return "sk-test"
			}
			return ""
		}
		validatePiConfig(&buf, result, cfg, getenv, statOK)
		if result.hasErrors() || len(result.warnings) != 0 {
			t.Fatalf("unexpected findings: %+v", result)
		}
		if !strings.Contains(buf.String(), "api_key_env PI_KEY (set)") {
			t.Errorf("output = %q, want trimmed env name lookup", buf.String())
		}
	})

	t.Run("invalid_env_name_is_an_error", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyEnv: "MY KEY"},
		}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, getenvUnset, statOK)
		if !result.hasErrors() {
			t.Fatal("expected an error for an invalid api_key_env name")
		}
		if !strings.Contains(result.errors[0], "not a valid environment variable name") {
			t.Errorf("errors = %v", result.errors)
		}
	})

	t.Run("padded_helper_uses_trimmed_path", func(t *testing.T) {
		helper := filepath.Join(t.TempDir(), "get key")
		if err := os.WriteFile(helper, []byte("#!/bin/sh\necho sk-test\n"), 0o755); err != nil {
			t.Fatalf("write helper: %v", err)
		}
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyHelper: "  " + helper + "  "},
		}
		result := &validationResult{}
		var buf bytes.Buffer
		var statted string
		validatePiConfig(&buf, result, cfg, getenvUnset, func(path string) (os.FileInfo, error) {
			statted = path
			return os.Stat(path)
		})
		if result.hasErrors() {
			t.Fatalf("unexpected errors: %v", result.errors)
		}
		if statted != helper {
			t.Errorf("stat(%q), want trimmed %q", statted, helper)
		}
	})

	t.Run("unset_env_non_shell_safe_name_uses_env_hint", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyEnv: "a-b"},
		}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, getenvUnset, statOK)
		if !result.hasErrors() {
			t.Fatal("expected an error for unset api_key_env")
		}
		if strings.Contains(result.errors[0], "export") {
			t.Errorf("errors = %v, must not emit an export hint for a non-shell-safe name", result.errors)
		}
		if !strings.Contains(result.errors[0], "env -- 'a-b=<api-key>' soda") {
			t.Errorf("errors = %v, want actionable env hint", result.errors)
		}
	})

	t.Run("blank_env_and_helper_has_one_error_per_field", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyEnv: "  ", APIKeyHelper: "  "},
		}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, getenvUnset, statOK)
		if len(result.errors) != 2 {
			t.Fatalf("errors = %v, want one error per invalid field", result.errors)
		}
		if result.errors[0] == result.errors[1] {
			t.Errorf("duplicate error: %v", result.errors)
		}
	})

	t.Run("config_only_downgrades_missing_env_to_warning", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyEnv: "PI_KEY"},
		}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfigWithOptions(&buf, result, cfg, getenvUnset, statOK, validateOptions{configOnly: true})
		if result.hasErrors() {
			t.Fatalf("unexpected errors in config-only mode: %v", result.errors)
		}
		if len(result.warnings) != 1 || !strings.Contains(result.warnings[0], "config-only") {
			t.Errorf("warnings = %v, want config-only warning", result.warnings)
		}
		if strings.Contains(buf.String(), "✓ pi auth") || strings.Contains(buf.String(), "export") {
			t.Errorf("output = %q, must not claim ready auth or emit export hint", buf.String())
		}
	})

	t.Run("mutual_exclusion_does_not_print_ready_auth", func(t *testing.T) {
		helper := filepath.Join(t.TempDir(), "get-key")
		if err := os.WriteFile(helper, []byte("#!/bin/sh\necho sk-test\n"), 0o755); err != nil {
			t.Fatalf("write helper: %v", err)
		}
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyHelper: helper, APIKeyEnv: "PI_KEY"},
		}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, getenvSet, statOK)
		if !result.hasErrors() {
			t.Fatal("expected mutual-exclusion error")
		}
		if strings.Contains(buf.String(), "✓ pi auth") {
			t.Errorf("output = %q, must not claim ready auth for invalid config", buf.String())
		}
	})

	t.Run("non_pi_runner_ignores_pi_block", func(t *testing.T) {
		cfg := &config.Config{Runner: "claude", Pi: config.PiConfig{APIKeyEnv: "MY KEY"}}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, getenvUnset, statOK)
		if result.hasErrors() || len(result.warnings) != 0 {
			t.Fatalf("unexpected findings: %+v", result)
		}
	})

	t.Run("empty_env_name_is_ambient", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{APIKeyEnv: ""},
		}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, getenvUnset, statOK)
		if result.hasErrors() || len(result.warnings) != 0 {
			t.Fatalf("unexpected findings: %+v", result)
		}
		if !strings.Contains(buf.String(), "ambient") {
			t.Errorf("output = %q, want ambient credentials", buf.String())
		}
	})

	t.Run("ambient_credentials_reported", func(t *testing.T) {
		cfg := &config.Config{Runner: "pi", Model: "m"}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, getenvUnset, statOK)
		if !strings.Contains(buf.String(), "ambient") {
			t.Errorf("output = %q", buf.String())
		}
	})

	t.Run("missing_agent_dir_is_an_error", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{AgentDir: "/nonexistent/agent"},
		}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, getenvUnset, func(string) (os.FileInfo, error) {
			return nil, os.ErrNotExist
		})
		if !result.hasErrors() {
			t.Fatal("expected an error for a missing agent_dir")
		}
		if !strings.Contains(result.errors[0], "agent_dir") || !strings.Contains(result.errors[0], "does not exist") {
			t.Errorf("errors = %v", result.errors)
		}
	})

	t.Run("inaccessible_agent_dir_is_an_error", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{AgentDir: "/locked/agent"},
		}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, getenvUnset, func(string) (os.FileInfo, error) {
			return nil, errors.New("permission denied")
		})
		if !result.hasErrors() {
			t.Fatal("expected an error for an inaccessible agent_dir")
		}
		if !strings.Contains(result.errors[0], "not accessible") {
			t.Errorf("errors = %v", result.errors)
		}
	})

	t.Run("non_directory_agent_dir_is_an_error", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "not-a-dir")
		cfg := &config.Config{
			Runner: "pi",
			Model:  "m",
			Pi:     config.PiConfig{AgentDir: path},
		}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, getenvUnset, func(string) (os.FileInfo, error) {
			return mockFileInfo{name: "not-a-dir", isDir: false}, nil
		})
		if !result.hasErrors() {
			t.Fatal("expected an error for a non-directory agent_dir")
		}
		if !strings.Contains(result.errors[0], "not a directory") {
			t.Errorf("errors = %v", result.errors)
		}
	})
}

// writePiAuthStore creates an agent directory containing an auth.json entry
// for provider and returns the directory path.
func writePiAuthStore(t *testing.T, provider, credType string) string {
	t.Helper()
	dir := t.TempDir()
	content := `{"` + provider + `":{"type":"` + credType + `"}}`
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(content), 0o600); err != nil {
		t.Fatalf("write auth.json: %v", err)
	}
	return dir
}

func TestCheckPiAuth_NotesStoredCredentialOverride(t *testing.T) {
	t.Run("helper_overrides_stored_login", func(t *testing.T) {
		helper := filepath.Join(t.TempDir(), "get-key")
		if err := os.WriteFile(helper, []byte("#!/bin/sh\necho sk-test\n"), 0o755); err != nil {
			t.Fatalf("write helper: %v", err)
		}
		agentDir := writePiAuthStore(t, "anthropic", "oauth")
		cfg := &config.Config{
			Runner: "pi",
			Pi: config.PiConfig{
				Provider:     "anthropic",
				Model:        "claude-sonnet-4-6",
				AgentDir:     agentDir,
				APIKeyHelper: helper,
			},
		}
		r := checkPiAuth(piEnv(cfg))
		if !r.passed {
			t.Fatalf("expected pass, got %+v", r)
		}
		if !strings.Contains(r.detail, "overrides saved oauth credential") {
			t.Errorf("detail = %q, want override note", r.detail)
		}
	})

	t.Run("env_overrides_stored_login", func(t *testing.T) {
		agentDir := writePiAuthStore(t, "openai", "api_key")
		cfg := &config.Config{
			Runner: "pi",
			Pi: config.PiConfig{
				Provider:  "openai",
				Model:     "gpt-5",
				AgentDir:  agentDir,
				APIKeyEnv: "PI_TEST_KEY",
			},
		}
		env := piEnv(cfg)
		env.Getenv = func(key string) string {
			if key == "PI_TEST_KEY" {
				return "sk-test"
			}
			return ""
		}
		r := checkPiAuth(env)
		if !r.passed {
			t.Fatalf("expected pass, got %+v", r)
		}
		if !strings.Contains(r.detail, "overrides saved api_key credential") {
			t.Errorf("detail = %q, want override note", r.detail)
		}
	})

	t.Run("no_note_when_nothing_stored", func(t *testing.T) {
		helper := filepath.Join(t.TempDir(), "get-key")
		if err := os.WriteFile(helper, []byte("#!/bin/sh\necho sk-test\n"), 0o755); err != nil {
			t.Fatalf("write helper: %v", err)
		}
		cfg := &config.Config{
			Runner: "pi",
			Pi: config.PiConfig{
				Provider:     "anthropic",
				Model:        "claude-sonnet-4-6",
				AgentDir:     t.TempDir(),
				APIKeyHelper: helper,
			},
		}
		r := checkPiAuth(piEnv(cfg))
		if !r.passed {
			t.Fatalf("expected pass, got %+v", r)
		}
		if strings.Contains(r.detail, "overrides") {
			t.Errorf("detail = %q, unexpected override note", r.detail)
		}
	})
}

func TestValidatePiConfig_StoredCredentialOverride(t *testing.T) {
	getenvUnset := func(string) string { return "" }
	getenvSet := func(key string) string {
		if key == "PI_KEY" {
			return "sk-test"
		}
		return ""
	}
	newHelper := func(t *testing.T) string {
		t.Helper()
		helper := filepath.Join(t.TempDir(), "get-key")
		if err := os.WriteFile(helper, []byte("#!/bin/sh\necho sk-test\n"), 0o755); err != nil {
			t.Fatalf("write helper: %v", err)
		}
		return helper
	}
	hasOverrideWarning := func(result *validationResult) bool {
		for _, warning := range result.warnings {
			if strings.Contains(warning, "overrides it") {
				return true
			}
		}
		return false
	}

	t.Run("helper_override_warns", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "claude-sonnet-4-6",
			Pi: config.PiConfig{
				Provider:     "anthropic",
				AgentDir:     writePiAuthStore(t, "anthropic", "oauth"),
				APIKeyHelper: newHelper(t),
			},
		}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, getenvUnset, os.Stat)
		if result.hasErrors() {
			t.Fatalf("unexpected errors: %v", result.errors)
		}
		if !hasOverrideWarning(result) {
			t.Errorf("warnings = %v, want override note", result.warnings)
		}
	})

	t.Run("env_override_warns", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "gpt-5",
			Pi: config.PiConfig{
				Provider:  "openai",
				AgentDir:  writePiAuthStore(t, "openai", "api_key"),
				APIKeyEnv: "PI_KEY",
			},
		}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, getenvSet, os.Stat)
		if result.hasErrors() {
			t.Fatalf("unexpected errors: %v", result.errors)
		}
		if !hasOverrideWarning(result) {
			t.Errorf("warnings = %v, want override note", result.warnings)
		}
	})

	t.Run("ambient_stored_credential_is_not_an_override", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "claude-sonnet-4-6",
			Pi: config.PiConfig{
				Provider: "anthropic",
				AgentDir: writePiAuthStore(t, "anthropic", "oauth"),
			},
		}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, getenvUnset, os.Stat)
		if hasOverrideWarning(result) {
			t.Errorf("warnings = %v, ambient stored credential must not warn", result.warnings)
		}
	})

	t.Run("unset_env_does_not_claim_override", func(t *testing.T) {
		cfg := &config.Config{
			Runner: "pi",
			Model:  "claude-sonnet-4-6",
			Pi: config.PiConfig{
				Provider:  "anthropic",
				AgentDir:  writePiAuthStore(t, "anthropic", "oauth"),
				APIKeyEnv: "PI_KEY",
			},
		}
		result := &validationResult{}
		var buf bytes.Buffer
		validatePiConfig(&buf, result, cfg, getenvUnset, os.Stat)
		if hasOverrideWarning(result) {
			t.Errorf("warnings = %v, unset env means no override is in effect", result.warnings)
		}
	})
}
