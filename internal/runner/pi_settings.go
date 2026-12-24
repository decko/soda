package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/decko/soda/internal/pienv"
)

// PiSettings carries everything the Pi CLI needs beyond a phase's prompts:
// which provider and model to use, where Pi keeps its configuration, and the
// credential soda should force onto the run.
//
// It is resolved once per run (see ResolvePiSettings) and shared by both the
// standalone PiRunner and the sandbox PiAdapter so both paths build identical
// command lines.
type PiSettings struct {
	Binary   string            // resolved pi executable (or binary name looked up in PATH)
	Provider string            // pi --provider; restricts --model lookup
	Model    string            // pi --model; may be "provider/id"
	AgentDir string            // pi --agent-dir; holds auth.json and models.json
	APIKey   string            // resolved key passed via --api-key; empty = let Pi resolve credentials
	ExtraEnv map[string]string // additional environment for the Pi process
}

// PiSettingsInput is the raw, user-supplied configuration for Pi. It mirrors
// config.PiConfig without importing it (the runner package must not depend on
// config).
type PiSettingsInput struct {
	Binary       string
	Provider     string
	Model        string
	AgentDir     string
	APIKeyHelper string            // executable that prints an API key on stdout
	APIKeyEnv    string            // name of an env var holding the API key
	ExtraEnv     map[string]string // extra environment for the Pi process
}

// piAPIKeyHelperTimeout bounds how long a key helper may run. A hung
// keychain/vault helper must not wedge the pipeline.
const piAPIKeyHelperTimeout = 30 * time.Second

// piProviderEnvVars maps Pi provider IDs to the environment variables Pi reads
// credentials from. IDs and variables mirror Pi's own env-api-keys table
// (packages/ai/src/env-api-keys.ts) — Pi rejects unknown provider IDs, so
// aliases are deliberately absent.
//
// soda no longer *delivers* resolved keys this way: Pi resolves environment
// variables after a stored auth.json credential, so a helper/env key would
// silently lose to a previous `pi auth login`. Resolved keys are passed with
// --api-key instead (Pi's highest-priority, non-persistent override). The table
// exists so the sandbox adapter can forward ambient credentials for the
// provider the user selected.
var piProviderEnvVars = map[string][]string{
	"anthropic":                     {"ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_OAUTH_TOKEN", "ANTHROPIC_API_KEY"},
	"ant-ling":                      {"ANT_LING_API_KEY"},
	"openai":                        {"OPENAI_API_KEY"},
	"azure":                         {"AZURE_OPENAI_API_KEY"},
	"nvidia":                        {"NVIDIA_API_KEY"},
	"deepseek":                      {"DEEPSEEK_API_KEY"},
	"google":                        {"GEMINI_API_KEY"},
	"google-vertex":                 {"GOOGLE_CLOUD_API_KEY"},
	"groq":                          {"GROQ_API_KEY"},
	"cerebras":                      {"CEREBRAS_API_KEY"},
	"xai":                           {"XAI_API_KEY"},
	"typesafe":                      {"TYPESAFE_API_KEY"},
	"radius":                        {"RADIUS_API_KEY"},
	"openrouter":                    {"OPENROUTER_API_KEY"},
	"vercel-ai-gateway":             {"AI_GATEWAY_API_KEY"},
	"zai":                           {"ZAI_API_KEY"},
	"zai-coding-cn":                 {"ZAI_CODING_CN_API_KEY"},
	"mistral":                       {"MISTRAL_API_KEY"},
	"minimax":                       {"MINIMAX_API_KEY"},
	"minimax-cn":                    {"MINIMAX_CN_API_KEY"},
	"moonshotai":                    {"MOONSHOT_API_KEY"},
	"moonshotai-cn":                 {"MOONSHOT_API_KEY"},
	"huggingface":                   {"HF_TOKEN"},
	"fireworks":                     {"FIREWORKS_API_KEY"},
	"together":                      {"TOGETHER_API_KEY"},
	"baseten":                       {"BASETEN_API_KEY"},
	"opencode":                      {"OPENCODE_API_KEY"},
	"opencode-go":                   {"OPENCODE_API_KEY"},
	"kimi-coding":                   {"KIMI_API_KEY"},
	"meta":                          {"META_API_KEY"},
	"cloudflare-workers-ai":         {"CLOUDFLARE_API_KEY"},
	"cloudflare-ai-gateway":         {"CLOUDFLARE_API_KEY"},
	"xiaomi":                        {"XIAOMI_API_KEY"},
	"xiaomi-token-plan-cn":          {"XIAOMI_TOKEN_PLAN_CN_API_KEY"},
	"xiaomi-token-plan-ams":         {"XIAOMI_TOKEN_PLAN_AMS_API_KEY"},
	"xiaomi-token-plan-sgp":         {"XIAOMI_TOKEN_PLAN_SGP_API_KEY"},
	"github-copilot":                {"COPILOT_GITHUB_TOKEN"},
	"qwen-token-plan":               {"QWEN_TOKEN_PLAN_TEAM_API_KEY", "QWEN_TOKEN_PLAN_API_KEY"},
	"qwen-token-plan-cn":            {"QWEN_TOKEN_PLAN_TEAM_CN_API_KEY", "QWEN_TOKEN_PLAN_CN_API_KEY"},
	"qwen-token-plan-individual":    {"QWEN_TOKEN_PLAN_INDIVIDUAL_API_KEY", "QWEN_TOKEN_PLAN_API_KEY"},
	"qwen-token-plan-individual-cn": {"QWEN_TOKEN_PLAN_INDIVIDUAL_CN_API_KEY", "QWEN_TOKEN_PLAN_CN_API_KEY"},
}

// PiProviderEnvVars returns the credential environment variables Pi reads for
// the given provider, or nil when the provider is not in the known table.
func PiProviderEnvVars(provider string) []string {
	return piProviderEnvVars[strings.ToLower(strings.TrimSpace(provider))]
}

// PiAllCredentialEnvVars returns every credential environment variable Pi can
// read, sorted and de-duplicated. The sandbox adapter uses it to forward
// ambient credentials without leaking unrelated secrets into the sandbox.
func PiAllCredentialEnvVars() []string {
	seen := make(map[string]bool)
	var vars []string
	for _, names := range piProviderEnvVars {
		for _, name := range names {
			if !seen[name] {
				seen[name] = true
				vars = append(vars, name)
			}
		}
	}
	sort.Strings(vars)
	return vars
}

// ResolvePiSettings validates the Pi configuration and resolves the API key
// (if any) that should be forced onto the child process.
//
// Credential precedence:
//  1. api_key_helper — executed once per run; its stdout is the key.
//  2. api_key_env — the named variable in soda's own environment.
//  3. neither — Pi resolves credentials itself (agent_dir auth.json, its own
//     provider environment variables, or an OAuth login).
//
// A resolved key is passed with --api-key rather than through the provider's
// environment variable: Pi checks the runtime override first, then the stored
// auth.json credential, then the environment. Delivering via env would let a
// stale `pi auth login` credential silently win over the configured key.
//
// Configuring both api_key_helper and api_key_env is rejected so the operator
// never has to guess which one won.
func ResolvePiSettings(in PiSettingsInput, getenv func(string) string, runHelper func(string) (string, error)) (PiSettings, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if runHelper == nil {
		runHelper = runPiAPIKeyHelper
	}

	settings := PiSettings{
		Binary:   strings.TrimSpace(in.Binary),
		Provider: strings.TrimSpace(in.Provider),
		Model:    strings.TrimSpace(in.Model),
		AgentDir: strings.TrimSpace(in.AgentDir),
		ExtraEnv: in.ExtraEnv,
	}

	if err := pienv.ValidateName(in.APIKeyEnv); err != nil {
		return PiSettings{}, err
	}
	if err := pienv.ValidateHelper(in.APIKeyHelper); err != nil {
		return PiSettings{}, err
	}
	helper := pienv.EffectiveHelper(in.APIKeyHelper)
	envName := pienv.EffectiveName(in.APIKeyEnv)
	if helper != "" && envName != "" {
		return PiSettings{}, fmt.Errorf("pi: api_key_helper and api_key_env are mutually exclusive; configure one")
	}

	// pi refuses --provider and --api-key without --model, so fail here with a
	// clearer message than the CLI's own diagnostic.
	if settings.Provider != "" && settings.Model == "" {
		return PiSettings{}, fmt.Errorf("pi: provider %q requires a model; set pi.model (or the top-level model)", settings.Provider)
	}

	switch {
	case helper != "":
		key, err := runHelper(helper)
		if err != nil {
			return PiSettings{}, fmt.Errorf("pi: api_key_helper %q failed: %w", helper, err)
		}
		key = strings.TrimSpace(key)
		if key == "" {
			return PiSettings{}, fmt.Errorf("pi: api_key_helper %q produced no output", helper)
		}
		settings.APIKey = key

	case envName != "":
		key := strings.TrimSpace(getenv(envName))
		if key == "" {
			return PiSettings{}, fmt.Errorf("pi: api_key_env %q is not set, empty, or whitespace-only", envName)
		}
		settings.APIKey = key
	}

	if settings.APIKey != "" && settings.Model == "" {
		return PiSettings{}, fmt.Errorf("pi: a resolved API key needs pi.model (or a top-level model) because pi requires --model with --api-key")
	}

	return settings, nil
}

// runPiAPIKeyHelper executes the helper script with a bounded timeout and
// returns its stdout. Stderr is included in the error so a failing keychain or
// vault integration is diagnosable.
func runPiAPIKeyHelper(helper string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), piAPIKeyHelperTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, helper)
	var stderr strings.Builder
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return "", fmt.Errorf("timed out after %s", piAPIKeyHelperTimeout)
		}
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", fmt.Errorf("%w: %s", err, msg)
		}
		return "", err
	}
	return string(out), nil
}

// PiSystemPromptSuffix returns text appended to the phase system prompt when
// the agent has no native structured-output flag (Pi has no --json-schema).
// It returns "" when no schema was supplied.
func PiSystemPromptSuffix(schemaJSON string) string {
	if schemaJSON == "" {
		return ""
	}
	return "\n\n## Output Schema\n\nYou MUST reply with a single JSON object conforming to this schema. " +
		"Do not wrap it in prose or a fenced code block unless the schema itself requires a string value.\n\n```json\n" +
		schemaJSON + "\n```\n"
}

// piModelProvider returns the provider prefix of a "provider/id" model when it
// names a provider Pi knows, otherwise "".
func piModelProvider(model string) string {
	model = strings.TrimSpace(model)
	if idx := strings.Index(model, "/"); idx > 0 {
		prefix := strings.ToLower(strings.TrimSpace(model[:idx]))
		if len(PiProviderEnvVars(prefix)) > 0 {
			return prefix
		}
	}
	return ""
}

// PiEffectiveProvider returns the provider a Pi invocation will use: the
// configured provider, or the provider prefix of the effective model.
func PiEffectiveProvider(settings PiSettings, opts RunOpts) string {
	if p := strings.ToLower(strings.TrimSpace(settings.Provider)); p != "" {
		return p
	}
	model := settings.Model
	if opts.Model != "" {
		model = opts.Model
	}
	return piModelProvider(model)
}

// ValidatePiModelOverride rejects per-phase model overrides that switch
// providers away from the runner configuration while a provider-bound key is
// in use.
func ValidatePiModelOverride(opts RunOpts, settings PiSettings) error {
	model := settings.Model
	if opts.Model != "" {
		model = opts.Model
	}
	if provider := strings.TrimSpace(settings.Provider); provider != "" {
		if mp := piModelProvider(model); mp != "" && !strings.EqualFold(mp, provider) {
			return fmt.Errorf("pi: phase model %q uses provider %q but pi.provider is %q; use a model for provider %q or unset pi.provider", model, mp, provider, provider)
		}
		return nil
	}
	if settings.APIKey != "" {
		base := piModelProvider(settings.Model)
		effective := piModelProvider(model)
		if base != "" && effective != "" && !strings.EqualFold(base, effective) {
			return fmt.Errorf("pi: phase model %q changes provider from %q to %q while a configured API key is bound to %q; unset pi.api_key_helper/api_key_env or keep the model in provider %q", model, base, effective, base, base)
		}
	}
	return nil
}

// BuildPiArgs constructs the CLI argument list for a Pi invocation.
//
// systemPromptPath is the file holding the rendered phase system prompt; Pi
// accepts a path for --system-prompt and reads it before the run starts.
func BuildPiArgs(opts RunOpts, settings PiSettings, systemPromptPath string) []string {
	// JSON mode runs the prompt once and exits; no --print needed.
	args := []string{
		"--mode", "json",
		"--no-session",
		// SODA owns the context window: no AGENTS.md discovery, no skills.
		"--no-context-files",
		"--no-skills",
		// Keep machine-installed Pi extensions out of phase runs: an extension
		// can register tools, options, or prompt hooks SODA did not plan for.
		"--no-extensions",
		// SODA does not configure MCP servers for Pi; keep the user's own
		// server tools out of phase runs.
		"--no-mcp",
	}

	if settings.Provider != "" {
		args = append(args, "--provider", settings.Provider)
	}
	// Prefer the per-phase model over the runner-level default.
	effectiveModel := settings.Model
	if opts.Model != "" {
		effectiveModel = opts.Model
	}
	if effectiveModel != "" {
		args = append(args, "--model", effectiveModel)
	}
	if settings.AgentDir != "" {
		args = append(args, "--agent-dir", settings.AgentDir)
	}
	if systemPromptPath != "" {
		args = append(args, "--system-prompt", systemPromptPath)
	}

	tools, dropped := PiTools(opts.AllowedTools)
	if len(tools) > 0 {
		args = append(args, "--tools", strings.Join(tools, ","))
	} else if len(opts.AllowedTools) > 0 {
		// Every declared tool lacked a Pi equivalent. Pass no tools rather
		// than silently falling back to Pi's default set, which would grant
		// more than the phase asked for.
		args = append(args, "--no-tools")
	}
	if len(dropped) > 0 {
		fmt.Fprintf(os.Stderr, "pi runner: warning: no Pi equivalent for tools %v; omitting\n", dropped)
	}
	if widened := PiWidenedTools(opts.AllowedTools); len(widened) > 0 {
		fmt.Fprintf(os.Stderr, "pi runner: warning: Pi cannot enforce argument scopes; mapping %v to unrestricted tools\n", widened)
	}

	// A resolved key goes through Pi's runtime override: it outranks both the
	// stored auth.json credential and provider environment variables, which is
	// what makes soda's credential configuration authoritative.
	if settings.APIKey != "" {
		args = append(args, "--api-key", settings.APIKey)
	}

	// "--" stops option parsing so prompts beginning with "-" stay positional.
	if opts.UserPrompt != "" {
		prompt := opts.UserPrompt
		// Pi treats a positional argument starting with "@" as a file to
		// attach, even after "--". A leading newline keeps ticket text that
		// starts with "@" (mentions, addresses) as prompt content.
		if strings.HasPrefix(prompt, "@") {
			prompt = "\n" + prompt
		}
		args = append(args, "--", prompt)
	}

	return args
}

// piMaxPromptBytes is the Linux MAX_ARG_STRLEN limit (32 pages) minus the
// trailing NUL. Prompts are passed as one positional argument; larger prompts
// must fail before launch with an actionable error, not a raw exec E2BIG.
const piMaxPromptBytes = 128*1024 - 1

// ValidatePiPrompt rejects user prompts that cannot fit in a single argv
// element on this platform family. A leading "@" gains a newline in
// BuildPiArgs, so that byte is reserved here too.
func ValidatePiPrompt(prompt string) error {
	size := len(prompt)
	if strings.HasPrefix(prompt, "@") {
		size++
	}
	if size > piMaxPromptBytes {
		return fmt.Errorf("pi: user prompt is %d bytes, exceeding the %d-byte per-argument OS limit; shorten the prompt or use the claude/opencode runner", size, piMaxPromptBytes)
	}
	return nil
}

// PiWidenedTools returns parameterized tool declarations (e.g. "Bash(git:*)")
// whose scope qualifier Pi cannot enforce: they map to the unrestricted base
// tool. Tools that PiTools later drops are not reported as widened.
func PiWidenedTools(tools []string) []string {
	var widened []string
	for _, tool := range tools {
		if strings.Contains(tool, "(") && piKnownToolNames[MapPiToolName(tool)] {
			widened = append(widened, tool)
		}
	}
	return widened
}

// piKnownToolNames is the set of Pi built-in tool names SODA can map to.
var piKnownToolNames = map[string]bool{
	"read": true, "write": true, "edit": true, "bash": true,
	"grep": true, "find": true, "ls": true,
	"codemode": true, "tool_search": true,
}

// PiTools maps SODA's canonical tool names to Pi's built-in tool names. It
// drops entries Pi cannot express (for example MCP-only tools) and returns
// them so the caller can warn. Order is preserved and duplicates removed.
func PiTools(tools []string) (mapped []string, dropped []string) {
	seen := make(map[string]bool, len(tools))
	for _, tool := range tools {
		name := MapPiToolName(tool)
		if name == "" {
			continue
		}
		if !piKnownToolNames[name] {
			dropped = append(dropped, tool)
			continue
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		mapped = append(mapped, name)
	}
	return mapped, dropped
}

// MapPiToolName maps a runner-level tool name to the Pi-equivalent built-in
// tool name. Parameterized names (e.g. "Bash(git:*)") map to their base tool
// because Pi has no fine-grained command scoping. Unknown tool names are
// returned lowercased (callers filter against Pi's tool list).
func MapPiToolName(tool string) string {
	mapping := map[string]string{
		"Read":   "read",
		"Write":  "write",
		"Edit":   "edit",
		"Glob":   "find",
		"Grep":   "grep",
		"Bash":   "bash",
		"LS":     "ls",
		"Search": "grep",
	}

	baseTool := tool
	if idx := strings.Index(tool, "("); idx >= 0 {
		baseTool = tool[:idx]
	}
	baseTool = strings.TrimSpace(baseTool)

	if mapped, ok := mapping[baseTool]; ok {
		return mapped
	}
	return strings.ToLower(baseTool)
}
