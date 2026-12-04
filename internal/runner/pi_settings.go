package runner

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// PiSettings carries everything the Pi CLI needs beyond a phase's prompts:
// which provider and model to use, where Pi keeps its configuration and
// credentials, and how an API key should be delivered to the child process.
//
// It is resolved once per run (see ResolvePiSettings) and shared by both the
// standalone PiRunner and the sandbox PiAdapter so both paths build identical
// command lines.
type PiSettings struct {
	Binary       string            // resolved pi executable (or binary name looked up in PATH)
	Provider     string            // pi --provider; restricts --model lookup
	Model        string            // pi --model; may be "provider/id"
	AgentDir     string            // pi --agent-dir; holds auth.json and models.json
	APIKey       string            // resolved key; empty = let Pi resolve it (auth.json / env)
	APIKeyEnvVar string            // env var used to hand APIKey to Pi; empty = pass --api-key
	ExtraEnv     map[string]string // additional environment for the Pi process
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

// piAPIKeyEnvVars maps Pi provider IDs to the environment variable Pi reads
// that provider's API key from. Resolved keys are delivered through the
// environment whenever the provider is known, so the secret never shows up in
// the process table. Providers absent from this table still work — their key
// is passed with --api-key instead.
var piAPIKeyEnvVars = map[string]string{
	"anthropic":         "ANTHROPIC_API_KEY",
	"ant-ling":          "ANT_LING_API_KEY",
	"antling":           "ANT_LING_API_KEY",
	"openai":            "OPENAI_API_KEY",
	"deepseek":          "DEEPSEEK_API_KEY",
	"nvidia":            "NVIDIA_API_KEY",
	"google":            "GEMINI_API_KEY",
	"gemini":            "GEMINI_API_KEY",
	"github-copilot":    "COPILOT_GITHUB_TOKEN",
	"copilot":           "COPILOT_GITHUB_TOKEN",
	"mistral":           "MISTRAL_API_KEY",
	"groq":              "GROQ_API_KEY",
	"cerebras":          "CEREBRAS_API_KEY",
	"xai":               "XAI_API_KEY",
	"openrouter":        "OPENROUTER_API_KEY",
	"vercel":            "AI_GATEWAY_API_KEY",
	"vercel-ai-gateway": "AI_GATEWAY_API_KEY",
	"zai":               "ZAI_API_KEY",
	"zai-cn":            "ZAI_CODING_CN_API_KEY",
	"opencode":          "OPENCODE_API_KEY",
	"opencode-zen":      "OPENCODE_API_KEY",
	"radius":            "RADIUS_API_KEY",
	"typesafe":          "TYPESAFE_API_KEY",
	"huggingface":       "HF_TOKEN",
	"fireworks":         "FIREWORKS_API_KEY",
	"together":          "TOGETHER_API_KEY",
	"baseten":           "BASETEN_API_KEY",
	"kimi":              "KIMI_API_KEY",
	"meta":              "META_API_KEY",
	"minimax":           "MINIMAX_API_KEY",
	"minimax-cn":        "MINIMAX_CN_API_KEY",
	"moonshot":          "MOONSHOT_API_KEY",
	"xiaomi":            "XIAOMI_API_KEY",
	"together-ai":       "TOGETHER_API_KEY",
	"fireworks-ai":      "FIREWORKS_API_KEY",
	"gemini-cli":        "GEMINI_API_KEY",
}

// PiAPIKeyEnvVar returns the environment variable Pi reads an API key from for
// the given provider, or "" when the provider is not in the known table.
func PiAPIKeyEnvVar(provider string) string {
	return piAPIKeyEnvVars[strings.ToLower(strings.TrimSpace(provider))]
}

// ResolvePiSettings validates the Pi configuration and resolves the API key
// (if any) that should be handed to the child process.
//
// Credential precedence:
//  1. api_key_helper — executed once per run; its stdout is the key.
//  2. api_key_env — the named variable in soda's own environment.
//  3. neither — Pi resolves credentials itself (agent_dir auth.json, or its
//     own provider environment variables / OAuth login).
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

	helper := strings.TrimSpace(in.APIKeyHelper)
	envName := strings.TrimSpace(in.APIKeyEnv)
	if helper != "" && envName != "" {
		return PiSettings{}, fmt.Errorf("pi: api_key_helper and api_key_env are mutually exclusive; configure one")
	}

	// pi refuses --provider without --model, so fail here with a clearer
	// message than the CLI's own diagnostic.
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
			return PiSettings{}, fmt.Errorf("pi: api_key_env %q is not set or empty", envName)
		}
		settings.APIKey = key
	}

	if settings.APIKey != "" {
		// Prefer handing the key over through the provider's environment
		// variable: --api-key values are visible in the process table and in
		// crash reports.
		settings.APIKeyEnvVar = PiAPIKeyEnvVar(settings.Provider)
		if settings.APIKeyEnvVar == "" && envName != "" {
			settings.APIKeyEnvVar = envName
		}
		if settings.APIKeyEnvVar == "" && settings.Model == "" {
			return PiSettings{}, fmt.Errorf("pi: a resolved API key needs pi.model (or pi.provider) so it can be delivered")
		}
	}

	return settings, nil
}

// runPiAPIKeyHelper executes the helper script and returns its stdout.
func runPiAPIKeyHelper(helper string) (string, error) {
	out, err := exec.Command(helper).Output()
	if err != nil {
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
		// SODA has no Pi MCP support; keep server tools out of the session.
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

	// The key goes through the environment when we know the provider's
	// variable; otherwise fall back to the documented CLI override.
	if settings.APIKey != "" && settings.APIKeyEnvVar == "" {
		args = append(args, "--api-key", settings.APIKey)
	}

	// "--" stops option parsing so prompts beginning with "-" stay positional.
	if opts.UserPrompt != "" {
		args = append(args, "--", opts.UserPrompt)
	}

	return args
}

// PiTools maps SODA's canonical tool names to Pi's built-in tool names. It
// drops entries Pi cannot express (for example MCP-only tools) and returns
// them so the caller can warn. Order is preserved and duplicates removed.
func PiTools(tools []string) (mapped []string, dropped []string) {
	known := map[string]bool{
		"read": true, "write": true, "edit": true, "bash": true,
		"grep": true, "find": true, "ls": true,
		"codemode": true, "tool_search": true,
	}
	seen := make(map[string]bool, len(tools))
	for _, tool := range tools {
		name := MapPiToolName(tool)
		if name == "" {
			continue
		}
		if !known[name] {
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
// returned unchanged (callers filter against Pi's tool list).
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
