// Package pienv holds the shared rules for Pi credential-source configuration
// values (api_key_env and api_key_helper), so config validation, validate,
// doctor, and the runtime resolver apply identical trimming and validation.
package pienv

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var shellSafeNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// EffectiveName returns an api_key_env value with surrounding whitespace
// removed. An empty raw value means no env credential source; a non-empty
// value that trims to empty is invalid and must be rejected with ValidateName.
func EffectiveName(raw string) string {
	return strings.TrimSpace(raw)
}

// EffectiveHelper returns an api_key_helper value with surrounding whitespace
// removed. An empty raw value means no helper; a non-empty value that trims to
// empty is invalid and must be rejected with ValidateHelper.
func EffectiveHelper(raw string) string {
	return strings.TrimSpace(raw)
}

// ValidateName validates a configured pi.api_key_env value. An omitted
// (empty) value is valid and means ambient Pi auth; a present but blank name,
// or a name containing whitespace, control characters, or "=", is an error.
// Other names accepted by the process environment (for example names with
// dashes or dots) remain valid; use IsShellSafeName before emitting an export
// hint.
func ValidateName(raw string) error {
	if raw == "" {
		return nil
	}
	name := EffectiveName(raw)
	if name == "" {
		return fmt.Errorf("pi: api_key_env is blank; remove the key or set a variable name")
	}
	if !utf8.ValidString(name) {
		return fmt.Errorf("pi: api_key_env is not a valid environment variable name; use valid UTF-8 without whitespace, control characters, or '='")
	}
	for _, r := range name {
		if r == '=' || unicode.IsSpace(r) || !unicode.IsPrint(r) {
			return fmt.Errorf("pi: api_key_env is not a valid environment variable name; use a name without whitespace, non-printable characters, or '='")
		}
	}
	return nil
}

// IsShellSafeName reports whether name can be safely interpolated as an export
// variable name in a POSIX shell hint.
func IsShellSafeName(name string) bool {
	return shellSafeNamePattern.MatchString(name)
}

// ShellQuote returns value quoted for safe copy-paste into a POSIX shell
// command by wrapping it in single quotes and escaping embedded single quotes.
func ShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// EnvHint returns an actionable hint for setting an environment variable.
// Only shell-identifier names get an export command; other names (accepted by
// the process environment) use env -- with a quoted NAME=... operand.
func EnvHint(name string) string {
	if IsShellSafeName(name) {
		return fmt.Sprintf("export %s='<api-key>' before running soda", name)
	}
	return fmt.Sprintf("set it before running soda, e.g. env -- %s soda ...", ShellQuote(name+"=<api-key>"))
}

// ValidateHelper validates a configured pi.api_key_helper value. An omitted
// (empty) value is valid; a present but blank, invalid UTF-8, or control-
// character path is an error.
func ValidateHelper(raw string) error {
	if raw == "" {
		return nil
	}
	helper := EffectiveHelper(raw)
	if helper == "" {
		return fmt.Errorf("pi: api_key_helper is blank; remove the key or set an executable path")
	}
	if !utf8.ValidString(helper) {
		return fmt.Errorf("pi: api_key_helper is not a valid path")
	}
	for _, r := range helper {
		if unicode.IsControl(r) {
			return fmt.Errorf("pi: api_key_helper is not a valid path; remove control characters")
		}
	}
	return nil
}
