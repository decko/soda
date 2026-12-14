package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPiAuthFilePath(t *testing.T) {
	t.Run("explicit_agent_dir", func(t *testing.T) {
		path, err := PiAuthFilePath("/opt/pi/agent")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if path != filepath.Join("/opt/pi/agent", "auth.json") {
			t.Errorf("path = %q", path)
		}
	})

	t.Run("default_agent_dir_uses_home", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		path, err := PiAuthFilePath("")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := filepath.Join(home, ".pi", "agent", "auth.json")
		if path != want {
			t.Errorf("path = %q, want %q", path, want)
		}
	})
}

func TestPiStoredCredential(t *testing.T) {
	writeAuth := func(t *testing.T, content string) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(content), 0o600); err != nil {
			t.Fatalf("write auth.json: %v", err)
		}
		return dir
	}

	t.Run("api_key_credential_detected", func(t *testing.T) {
		dir := writeAuth(t, `{"openai":{"type":"api_key","key":"redacted"}}`)
		credType, path := PiStoredCredential(dir, "openai")
		if credType != "api_key" {
			t.Errorf("credType = %q, want api_key", credType)
		}
		if path != filepath.Join(dir, "auth.json") {
			t.Errorf("path = %q", path)
		}
	})

	t.Run("oauth_credential_detected", func(t *testing.T) {
		dir := writeAuth(t, `{"anthropic":{"type":"oauth","access":"redacted"}}`)
		credType, _ := PiStoredCredential(dir, "anthropic")
		if credType != "oauth" {
			t.Errorf("credType = %q, want oauth", credType)
		}
	})

	t.Run("other_provider_is_not_matched", func(t *testing.T) {
		dir := writeAuth(t, `{"openai":{"type":"api_key","key":"redacted"}}`)
		credType, _ := PiStoredCredential(dir, "anthropic")
		if credType != "" {
			t.Errorf("credType = %q, want empty", credType)
		}
	})

	t.Run("missing_or_malformed_store_is_not_an_error", func(t *testing.T) {
		if credType, _ := PiStoredCredential(t.TempDir(), "openai"); credType != "" {
			t.Errorf("missing file: credType = %q, want empty", credType)
		}
		dir := writeAuth(t, `{not json`)
		if credType, _ := PiStoredCredential(dir, "openai"); credType != "" {
			t.Errorf("malformed file: credType = %q, want empty", credType)
		}
	})

	t.Run("entry_without_type_is_reported_as_credential", func(t *testing.T) {
		dir := writeAuth(t, `{"openai":{}}`)
		credType, _ := PiStoredCredential(dir, "openai")
		if credType != "credential" {
			t.Errorf("credType = %q, want credential", credType)
		}
	})

	t.Run("empty_provider_short_circuits", func(t *testing.T) {
		dir := writeAuth(t, `{"openai":{"type":"api_key"}}`)
		if credType, path := PiStoredCredential(dir, ""); credType != "" || path != "" {
			t.Errorf("got (%q, %q), want empty", credType, path)
		}
	})

	t.Run("default_agent_dir_resolves_from_home", func(t *testing.T) {
		home := t.TempDir()
		agentDir := filepath.Join(home, ".pi", "agent")
		if err := os.MkdirAll(agentDir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(agentDir, "auth.json"), []byte(`{"openai":{"type":"api_key"}}`), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		t.Setenv("HOME", home)
		credType, path := PiStoredCredential("", "openai")
		if credType != "api_key" {
			t.Errorf("credType = %q, want api_key", credType)
		}
		if !strings.HasSuffix(path, filepath.Join(".pi", "agent", "auth.json")) {
			t.Errorf("path = %q", path)
		}
	})
}
