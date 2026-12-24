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
		"blank":       " 	 ",
		"space":       "MY KEY",
		"equals":      "KEY=secret",
		"newline":     "KEY\nNAME",
		"nul":         "KEY\x00NAME",
		"invalidutf8": "KEY\xff",
		"zero_width":  "KEY\u200bNAME",
		"bidi":        "KEY\u202eNAME",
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
	if err := ValidateName(""); err != nil {
		t.Errorf("ValidateName(\"\") = %v, want nil", err)
	}
}

func TestValidateHelper(t *testing.T) {
	if err := ValidateHelper("/bin/get-key"); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if err := ValidateHelper("  /bin/get-key  "); err != nil {
		t.Errorf("unexpected error for padded path: %v", err)
	}
	if err := ValidateHelper(" 	 "); err == nil || !strings.Contains(err.Error(), "blank") {
		t.Fatalf("expected blank-helper error, got %v", err)
	}
	for _, path := range []string{"a\nb", "a\x1bb", "a\xffb"} {
		if err := ValidateHelper(path); err == nil {
			t.Errorf("ValidateHelper(%q) = nil, want error", path)
		}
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
	if got := EnvHint("PI_KEY"); !strings.Contains(got, "export PI_KEY='<api-key>'") {
		t.Errorf("EnvHint(PI_KEY) = %q, want export hint", got)
	}
	for _, name := range []string{"a-b", "1KEY", "-KEY", "KEY;id", "KEY$(id)", "KEY`id`", "KEY'x"} {
		got := EnvHint(name)
		if strings.Contains(got, "export") {
			t.Errorf("EnvHint(%q) = %q, must not emit export", name, got)
		}
		want := "env -- " + ShellQuote(name+"=<api-key>") + " soda"
		if !strings.Contains(got, want) {
			t.Errorf("EnvHint(%q) = %q, want %q", name, got, want)
		}
	}
}
