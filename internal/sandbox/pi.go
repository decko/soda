package sandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/decko/soda/internal/runner"
)

// PiAdapter implements AgentAdapter for the Pi coding agent CLI.
type PiAdapter struct {
	binary    string            // resolved absolute path to pi binary
	settings  runner.PiSettings // provider/model/credential settings
	readPaths []string          // read paths needed for pi binary and agent dir
}

// compile-time interface check
var _ AgentAdapter = (*PiAdapter)(nil)

// NewPiAdapter resolves the pi binary and returns a PiAdapter.
//
// settings carries the same provider/model/credential configuration as the
// standalone runner. When no agent_dir is configured and no resolved key is
// present, the host's default Pi agent directory (~/.pi/agent) is used if it
// exists: the sandbox overrides HOME, so auth.json and models.json must be
// addressed explicitly. A configured key makes the ambient store unnecessary,
// so it is not auto-mounted.
func NewPiAdapter(settings runner.PiSettings) (*PiAdapter, error) {
	resolved, readPaths, err := resolvePiPaths(settings.Binary)
	if err != nil {
		return nil, err
	}

	if settings.AgentDir == "" && settings.APIKey == "" {
		if home, homeErr := os.UserHomeDir(); homeErr == nil {
			defaultDir := filepath.Join(home, ".pi", "agent")
			if info, statErr := os.Stat(defaultDir); statErr == nil && info.IsDir() {
				settings.AgentDir = defaultDir
			}
		}
	}
	if settings.AgentDir != "" {
		if abs, absErr := filepath.Abs(settings.AgentDir); absErr == nil {
			settings.AgentDir = abs
		}
		readPaths = append(readPaths, settings.AgentDir)
	}

	return &PiAdapter{
		binary:    resolved,
		settings:  settings,
		readPaths: readPaths,
	}, nil
}

// Binary returns the resolved absolute path to the pi binary.
func (a *PiAdapter) Binary() string {
	return a.binary
}

// BuildArgs writes the phase system prompt into the sandbox temp directory and
// returns the CLI argument list for a Pi invocation.
//
// Pi reads --system-prompt from a file path. Writing the prompt to tmpDir (a
// sandbox write path) keeps it readable inside the Landlock profile regardless
// of where WorkDir lives.
func (a *PiAdapter) BuildArgs(opts runner.RunOpts, tmpDir string) ([]string, error) {
	if err := runner.ValidatePiModelOverride(opts, a.settings); err != nil {
		return nil, err
	}
	if err := runner.ValidatePiPrompt(opts.UserPrompt); err != nil {
		return nil, err
	}
	var systemPromptPath string
	if opts.SystemPrompt != "" || opts.OutputSchema != "" {
		promptPath := filepath.Join(tmpDir, "pi-system-prompt.md")
		content := opts.SystemPrompt + runner.PiSystemPromptSuffix(opts.OutputSchema)
		if err := os.WriteFile(promptPath, []byte(content), 0o644); err != nil {
			return nil, fmt.Errorf("sandbox: write pi system prompt: %w", err)
		}
		systemPromptPath = promptPath
	}

	return runner.BuildPiArgs(opts, a.settings, systemPromptPath), nil
}

// BuildEnv returns the environment variables for a sandboxed Pi process.
func (a *PiAdapter) BuildEnv(opts runner.RunOpts, tmpDir string, proxyURL string) []string {
	return piEnv(tmpDir, opts, a.binary, proxyURL, a.settings)
}

// ParseOutput parses buffered stdout from a Pi invocation into a RunResult.
func (a *PiAdapter) ParseOutput(stdout []byte, opts runner.RunOpts) (*runner.RunResult, error) {
	result, err := runner.ParsePiStream(stdout, nil)
	if err != nil {
		return nil, mapPiParseError(err)
	}

	runResult := &runner.RunResult{
		Output:        result.Output,
		RawText:       result.RawText,
		CostUSD:       result.CostUSD,
		TokensIn:      result.TokensIn,
		TokensOut:     result.TokensOut,
		CacheTokensIn: result.CacheTokens,
		Turns:         result.Turns,
	}

	// Validate output against schema if provided.
	if opts.OutputSchema != "" {
		if valErr := runner.ValidatePiOutput(result.Output, opts.OutputSchema); valErr != nil {
			return nil, mapPiParseError(valErr)
		}
	}

	return runResult, nil
}

// ExtraPaths returns additional read and write paths required by Pi.
func (a *PiAdapter) ExtraPaths(opts runner.RunOpts) (read []string, write []string) {
	read = append(read, a.readPaths...)

	// Allow the sandbox to read the helper script's parent directory.
	if opts.ApiKeyHelper != "" && filepath.IsAbs(opts.ApiKeyHelper) {
		read = append(read, filepath.Dir(opts.ApiKeyHelper))
	}

	return read, nil
}

// MCPExtraPaths returns empty paths — Pi does not support MCP servers.
func (a *PiAdapter) MCPExtraPaths(_ map[string]runner.MCPServerConfig) (read []string, write []string) {
	return nil, nil
}

// resolvePiPaths finds the pi binary and collects paths needed for the
// sandbox read profile.
func resolvePiPaths(binary string) (resolved string, readPaths []string, err error) {
	if binary == "" {
		binary = "pi"
	}

	resolved, err = exec.LookPath(binary)
	if err != nil {
		return "", nil, fmt.Errorf("sandbox: pi binary not found: %w", err)
	}

	resolved, err = filepath.EvalSymlinks(resolved)
	if err != nil {
		return "", nil, fmt.Errorf("sandbox: resolve pi symlink: %w", err)
	}

	// The pi binary directory needs read access.
	readPaths = append(readPaths, filepath.Dir(resolved))

	return resolved, readPaths, nil
}

// piEnv builds the environment for a sandboxed Pi process. It forwards pi.env
// overrides, the ambient provider credentials Pi reads, and git credentials;
// credentials resolved from soda.yaml travel on the command line instead.
func piEnv(tmpDir string, opts runner.RunOpts, piBin, proxyURL string, settings runner.PiSettings) []string {
	// pi.env is explicit operator intent for non-reserved keys, but sandbox-
	// controlled variables must not be overridable by it.
	overrides := map[string]string{}
	for key, val := range settings.ExtraEnv {
		overrides[key] = val
	}

	overrides["HOME"] = tmpDir
	overrides["TMPDIR"] = tmpDir
	overrides["LANG"] = envOrDefault("LANG", "en_US.UTF-8")

	// PATH: include pi binary dir, standard paths.
	pathDirs := []string{filepath.Dir(piBin)}
	pathDirs = append(pathDirs, "/usr/local/bin", "/usr/bin", "/bin")
	overrides["PATH"] = strings.Join(pathDirs, ":")

	// Forward ambient credentials only for the selected provider, and only
	// when no resolved key is in use. Unknown providers fail closed; pi.env
	// remains the explicit escape hatch for custom providers.
	provider := runner.PiEffectiveProvider(settings, opts)
	var credentialVars []string
	if settings.APIKey == "" {
		credentialVars = runner.PiProviderEnvVars(provider)
		if len(credentialVars) == 0 {
			reason := "no pi.provider selected"
			if provider != "" {
				reason = fmt.Sprintf("unknown pi.provider %q", provider)
			}
			fmt.Fprintf(os.Stderr, "pi sandbox: warning: %s; not forwarding ambient provider credentials (set pi.provider or pi.env explicitly)\n", reason)
		}
	}

	// A resolved pi.api_key_helper/api_key_env key is NOT forwarded here: it
	// travels on the command line (--api-key) so it outranks any stored
	// auth.json credential, and so an ambient host key cannot shadow it.
	for _, name := range credentialVars {
		if _, set := overrides[name]; set {
			continue
		}
		if val := os.Getenv(name); val != "" {
			overrides[name] = val
		}
	}

	// Sandbox proxy mode is rejected for runner: pi (see config.ValidatePi):
	// Pi has no ANTHROPIC_BASE_URL-style override, so traffic would bypass the
	// proxy. proxyURL is accepted for interface symmetry only.
	_ = proxyURL

	// Git/GitHub credentials for submit, follow-up, and monitor phases.
	gitVars := []string{
		"GH_TOKEN",
		"GITHUB_TOKEN",
		"GH_HOST",
		"SSH_AUTH_SOCK",
		"GIT_AUTHOR_NAME",
		"GIT_AUTHOR_EMAIL",
		"GIT_COMMITTER_NAME",
		"GIT_COMMITTER_EMAIL",
	}
	for _, key := range gitVars {
		if _, set := overrides[key]; set {
			continue
		}
		if val := os.Getenv(key); val != "" {
			overrides[key] = val
		}
	}

	// If no GH_TOKEN is set, try to extract from gh CLI keyring.
	if _, set := overrides["GH_TOKEN"]; !set {
		if _, set := overrides["GITHUB_TOKEN"]; !set {
			if token, err := exec.Command("gh", "auth", "token").Output(); err == nil {
				if tok := strings.TrimSpace(string(token)); tok != "" {
					overrides["GH_TOKEN"] = tok
				}
			}
		}
	}

	return envMapToSlice(overrides)
}

// envMapToSlice renders an environment map as sorted KEY=VALUE entries so the
// sandboxed process sees exactly one value per variable.
func envMapToSlice(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	entries := make([]string, 0, len(keys))
	for _, key := range keys {
		entries = append(entries, key+"="+env[key])
	}
	return entries
}

// mapPiParseError wraps Pi errors into runner error types.
// Pi errors from ParsePiStream/ValidatePiOutput are already runner.* types,
// so known types pass through unchanged. Unknown errors are wrapped in
// runner.ParseError.
func mapPiParseError(err error) error {
	var pe *runner.ParseError
	if errors.As(err, &pe) {
		return err
	}
	var se *runner.SemanticError
	if errors.As(err, &se) {
		return err
	}
	var te *runner.TransientError
	if errors.As(err, &te) {
		return err
	}
	return &runner.ParseError{Err: fmt.Errorf("sandbox: %w", err)}
}
