package pienv

import (
	"strings"
	"testing"
)

func TestValidateName(t *testing.T) {
	valid := []string{"KEY", "a-b", "a.b", "1KEY", "KEYé", " API_KEY "}
	for _, name := range valid {
		if err := ValidateName(name); err != nil {
			t.Errorf("ValidateName(%q) = %v, want nil", name, err)
		}
	}

	invalid := map[string]string{
		"blank":       " \t ",
		"space":       "MY KEY",
		"equals":      "KEY=secret",
		"newline":     "KEY\nNAME",
		"nul":         "KEY\x00NAME",
		"invalidutf8": "KEY\xff",
	}
	for label, name := range invalid {
		t.Run(label, func(t *testing.T) {
			err := ValidateName(name)
			if err == nil {
				t.Fatalf("ValidateName(%q) = nil, want error", name)
			}
			if strings.Contains(err.Error(), "secret") {
				t.Errorf("error echoed the configured value: %v", err)
			}
		})
	}
}

func TestValidateHelper(t *testing.T) {
	if err := ValidateHelper("/bin/get-key"); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if err := ValidateHelper("  /bin/get-key  "); err != nil {
		t.Errorf("unexpected error for padded path: %v", err)
	}
	if err := ValidateHelper(" \t "); err == nil || !strings.Contains(err.Error(), "blank") {
		t.Fatalf("expected blank-helper error, got %v", err)
	}
}

func TestIsShellSafeName(t *testing.T) {
	safe := []string{"KEY", "_KEY", "KEY_1"}
	for _, name := range safe {
		if !IsShellSafeName(name) {
			t.Errorf("IsShellSafeName(%q) = false, want true", name)
		}
	}
	unsafe := []string{"a-b", "a.b", "1KEY", "KEYé", "MY KEY", "A=B", ""}
	for _, name := range unsafe {
		if IsShellSafeName(name) {
			t.Errorf("IsShellSafeName(%q) = true, want false", name)
		}
	}
}

func TestShellQuote(t *testing.T) {
	cases := map[string]string{
		"":        "''",
		"abc":     "'abc'",
		"a b":     "'a b'",
		"a'b":     `'a'\''b'`,
		"line\nw": "'line\nw'",
	}
	for input, want := range cases {
		if got := ShellQuote(input); got != want {
			t.Errorf("ShellQuote(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestEnvHint(t *testing.T) {
	if got := EnvHint("PI_KEY"); !strings.Contains(got, "export PI_KEY=...") {
		t.Errorf("EnvHint(PI_KEY) = %q, want export hint", got)
	}
	got := EnvHint("a-b")
	if strings.Contains(got, "export") || !strings.Contains(got, "env 'a-b=...' soda") {
		t.Errorf("EnvHint(a-b) = %q, want safe env hint", got)
	}
}
