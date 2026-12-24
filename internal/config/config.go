package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/decko/soda/internal/pienv"
)

// maxConventionChecklistBytes is the hard limit on the convention_checklist
// field size. Checklists exceeding this limit cause Load to return an error,
// preventing accidentally bloated prompts.
const maxConventionChecklistBytes = 2000

// Config holds all SODA configuration loaded from a YAML file.
type Config struct {
	TicketSource        string              `yaml:"ticket_source"`
	Jira                JiraConfig          `yaml:"jira"`
	GitHub              GitHubTicketConfig  `yaml:"github"`
	GitLab              GitLabTicketConfig  `yaml:"gitlab,omitempty"`
	Mode                string              `yaml:"mode"`
	Model               string              `yaml:"model"`
	Runner              string              `yaml:"runner,omitempty"` // "claude" (default), "pi", or "opencode"
	Auth                AuthConfig          `yaml:"auth"`
	Sandbox             SandboxConfig       `yaml:"sandbox"`
	Pi                  PiConfig            `yaml:"pi,omitempty"`
	Opencode            OpencodeConfig      `yaml:"opencode,omitempty"`
	MCP                 MCPConfig           `yaml:"mcp,omitempty"`
	Limits              LimitsConfig        `yaml:"limits"`
	PhasesPath          string              `yaml:"phases_path"`    // explicit path to pipeline YAML; overrides CWD discovery
	PipelinesPath       string              `yaml:"pipelines_path"` // directory for named pipeline YAML files (e.g. ".pipelines/"); checked before CWD discovery
	PromptsPath         string              `yaml:"prompts_path"`   // base directory for prompt templates; overrides CWD discovery
	WorktreeDir         string              `yaml:"worktree_dir"`
	StateDir            string              `yaml:"state_dir"`
	Context             []string            `yaml:"context"`
	PhaseContext        map[string][]string `yaml:"phase_context"`
	ConventionChecklist string              `yaml:"convention_checklist"` // short checklist of repo-specific conventions injected into implement prompts; max 2000 bytes
	Repos               []RepoConfig        `yaml:"repos"`
	Monitor             MonitorConfig       `yaml:"monitor"`
	Notify              NotifyConfig        `yaml:"notify"`
	Transcript          TranscriptConfig    `yaml:"transcript,omitempty"`
}

// PiConfig holds Pi coding agent settings.
//
// Pi is multi-provider: Provider selects which provider --model is resolved
// against, and credentials come from one of three sources (highest priority
// first): APIKeyHelper, APIKeyEnv, or Pi's own resolution (AgentDir auth.json,
// provider environment variables, or an OAuth login).
type PiConfig struct {
	Binary       string            `yaml:"binary,omitempty"`         // path to pi binary; empty = exec.LookPath("pi")
	Provider     string            `yaml:"provider,omitempty"`       // pi --provider; restricts --model lookup
	Model        string            `yaml:"model,omitempty"`          // model override for Pi; empty = use top-level Model
	AgentDir     string            `yaml:"agent_dir,omitempty"`      // pi --agent-dir; directory holding auth.json and models.json
	APIKeyEnv    string            `yaml:"api_key_env,omitempty"`    // env var in soda's environment holding the provider API key
	APIKeyHelper string            `yaml:"api_key_helper,omitempty"` // executable that prints the API key to stdout
	Env          map[string]string `yaml:"env,omitempty"`            // extra environment variables for the pi process
}

// OpencodeConfig holds Opencode agent settings.
type OpencodeConfig struct {
	Binary string `yaml:"binary,omitempty"` // path to opencode binary; empty = exec.LookPath("opencode")
	Model  string `yaml:"model,omitempty"`  // model override for Opencode; empty = use top-level Model
}

// MCPServerConfig holds the definition of a single MCP server process.
type MCPServerConfig struct {
	Command string            `yaml:"command"`
	Args    []string          `yaml:"args,omitempty"`
	Env     map[string]string `yaml:"env,omitempty"`
}

// MCPConfig holds MCP server declarations available to pipeline phases.
// Phases opt in to specific servers via their mcp_servers field.
type MCPConfig struct {
	Servers map[string]MCPServerConfig `yaml:"servers,omitempty"`
}

// TranscriptConfig controls agent transcript persistence.
// When Level is "tools" or "full", the engine writes a JSON transcript
// file alongside the phase result for retrieval quality analysis.
type TranscriptConfig struct {
	Level string `yaml:"level,omitempty"` // "off" (default), "tools", or "full"
}

// AuthConfig holds authentication settings for the Claude Code CLI.
// ApiKeyHelper is the path to a script or binary that prints an API key
// to stdout. When set, SODA writes a Claude Code settings file with
// apiKeyHelper pointing to this path, enabling keychain/vault-based
// credential injection without exporting ANTHROPIC_API_KEY.
type AuthConfig struct {
	ApiKeyHelper string `yaml:"api_key_helper,omitempty"`
}

// MonitorConfig holds monitor phase settings loaded from the config file.
// These values are wired into EngineConfig at startup.
type MonitorConfig struct {
	Profile          string   `yaml:"profile"`            // monitor profile preset: conservative, smart, aggressive
	SelfUser         string   `yaml:"self_user"`          // PR author username for self-comment filtering
	BotUsers         []string `yaml:"bot_users"`          // known bot usernames to filter out
	CODEOWNERS       string   `yaml:"codeowners"`         // path to CODEOWNERS file for authority resolution
	MergeMethod      string   `yaml:"merge_method"`       // merge method: "merge", "squash", "rebase"; defaults to "squash"
	MergeLabels      []string `yaml:"merge_labels"`       // required PR labels before auto-merge proceeds
	AutoMergeTimeout string   `yaml:"auto_merge_timeout"` // max wait after approval before giving up (Go duration string); defaults to "30m"
}

// NotifyConfig holds notification hook settings for pipeline completion.
// Both webhook and script may be configured; they fire independently.
type NotifyConfig struct {
	Webhook   *WebhookNotifyConfig `yaml:"webhook,omitempty"`    // HTTP POST notification (fires on any completion)
	Script    *ScriptNotifyConfig  `yaml:"script,omitempty"`     // script callback (fires on any completion)
	OnFinish  *NotifyHookConfig    `yaml:"on_finish,omitempty"`  // fires on any pipeline completion
	OnFailure *NotifyHookConfig    `yaml:"on_failure,omitempty"` // fires only on failed or timeout
}

// NotifyHookConfig groups a webhook and script for a single trigger condition.
type NotifyHookConfig struct {
	Webhook *WebhookNotifyConfig `yaml:"webhook,omitempty"`
	Script  *ScriptNotifyConfig  `yaml:"script,omitempty"`
}

// WebhookNotifyConfig configures an HTTP POST webhook fired on pipeline completion.
type WebhookNotifyConfig struct {
	URL     string            `yaml:"url"`               // target URL (required)
	Headers map[string]string `yaml:"headers,omitempty"` // extra HTTP headers (e.g., Authorization)
}

// ScriptNotifyConfig configures a script callback fired on pipeline completion.
type ScriptNotifyConfig struct {
	Command string `yaml:"command"` // shell command to execute; receives JSON on stdin
}

// JiraConfig holds Jira ticket source settings.
type JiraConfig struct {
	Command    string               `yaml:"command"`
	Project    string               `yaml:"project"`
	Query      string               `yaml:"query"`
	Extraction JiraExtractionConfig `yaml:"extraction"`
}

// JiraExtractionConfig configures how to extract spec/plan artifacts from
// Jira tickets. Multiple strategies can be configured; they are applied in
// order: description markers, custom fields, subtasks. The first strategy
// that finds content wins (later strategies do not overwrite).
type JiraExtractionConfig struct {
	Spec         ExtractionStrategy `yaml:"spec"`
	Plan         ExtractionStrategy `yaml:"plan"`
	SpecField    string             `yaml:"spec_field"`
	PlanField    string             `yaml:"plan_field"`
	SubtaskField string             `yaml:"subtask_field"`
}

// GitHubTicketConfig holds GitHub Issues ticket source settings.
type GitHubTicketConfig struct {
	Owner         string             `yaml:"owner"`
	Repo          string             `yaml:"repo"`
	FetchComments bool               `yaml:"fetch_comments"`
	Spec          ExtractionStrategy `yaml:"spec"`
	Plan          ExtractionStrategy `yaml:"plan"`
}

// GitLabTicketConfig holds GitLab Issues ticket source settings.
type GitLabTicketConfig struct {
	Project       string             `yaml:"project"`
	FetchComments bool               `yaml:"fetch_comments"`
	Spec          ExtractionStrategy `yaml:"spec"`
	Plan          ExtractionStrategy `yaml:"plan"`
}

// ExtractionStrategy configures how to extract a named artifact from ticket
// comments. The extractor scans comments for lines matching StartMarker /
// EndMarker and captures the text between them.
type ExtractionStrategy struct {
	StartMarker string `yaml:"start_marker"`
	EndMarker   string `yaml:"end_marker"`
}

// SandboxConfig holds sandbox execution settings.
type SandboxConfig struct {
	Enabled bool               `yaml:"enabled"`
	Binary  string             `yaml:"binary"`
	Limits  SandboxLimits      `yaml:"limits"`
	Proxy   SandboxProxyConfig `yaml:"proxy"`
}

// SandboxProxyConfig holds LLM proxy settings for sandboxed execution.
// When enabled, API calls are routed through a host-side proxy for
// credential isolation, token metering, and budget enforcement.
type SandboxProxyConfig struct {
	Enabled         bool   `yaml:"enabled"`
	UpstreamURL     string `yaml:"upstream_url,omitempty"`      // defaults to ANTHROPIC_BASE_URL or https://api.anthropic.com
	MaxInputTokens  int64  `yaml:"max_input_tokens,omitempty"`  // per-session budget; 0 = unlimited
	MaxOutputTokens int64  `yaml:"max_output_tokens,omitempty"` // per-session budget; 0 = unlimited
	LogDir          string `yaml:"log_dir,omitempty"`           // request/response log directory; empty = no logging
}

// SandboxLimits holds resource limits for sandboxed execution.
type SandboxLimits struct {
	MemoryMB   int `yaml:"memory_mb"`
	CPUPercent int `yaml:"cpu_percent"`
	MaxPIDs    int `yaml:"max_pids"`
}

// LimitsConfig holds budget and duration limits.
type LimitsConfig struct {
	MaxCostPerTicket       float64           `yaml:"max_cost_per_ticket"`
	MaxCostPerPhase        float64           `yaml:"max_cost_per_phase"`
	MaxCostPerGeneration   float64           `yaml:"max_cost_per_generation,omitempty"`   // per-attempt cost cap; 0 means disabled
	MaxPipelineDuration    string            `yaml:"max_pipeline_duration,omitempty"`     // Go duration string (e.g., "2h", "90m"); 0 or empty means no limit
	MaxDiffBytes           int               `yaml:"max_diff_bytes,omitempty"`            // max bytes of git diff injected into rework prompts; 0 means use default (50000)
	MaxAPIConcurrency      int               `yaml:"max_api_concurrency,omitempty"`       // max concurrent API calls (runner.Run); 0 means unlimited
	MaxSiblingContextBytes int               `yaml:"max_sibling_context_bytes,omitempty"` // max bytes of sibling-function context injected into implement prompts; 0 means use default (20000)
	TokenBudget            TokenBudgetConfig `yaml:"token_budget,omitempty"`              // prompt token budget estimation; zero value disables checks
	ContextBudget          int               `yaml:"context_budget,omitempty"`            // global default context budget in tokens for adaptive fitting; 0 disables
}

// TokenBudgetConfig configures the prompt-size estimation check that runs
// before each CLI invocation. When WarnTokens > 0, the engine estimates
// the rendered prompt's token count (bytes / BytesPerToken) and emits a
// warning event if the estimate exceeds the threshold. This is a warn-only
// check; it never blocks execution.
type TokenBudgetConfig struct {
	WarnTokens    int     `yaml:"warn_tokens,omitempty"`     // emit warning when estimated prompt tokens exceed this; 0 disables
	BytesPerToken float64 `yaml:"bytes_per_token,omitempty"` // bytes-per-token ratio for estimation; 0 defaults to 3.3
}

// RepoConfig holds per-repo configuration.
// Mirrors pipeline.RepoConfig — kept separate to avoid config importing pipeline.
type RepoConfig struct {
	Name        string   `yaml:"name"`
	Forge       string   `yaml:"forge"`
	PushTo      string   `yaml:"push_to"`
	Target      string   `yaml:"target"`
	Description string   `yaml:"description"`
	Formatter   string   `yaml:"formatter"`
	TestCommand string   `yaml:"test_command"`
	Labels      []string `yaml:"labels"`
	Trailers    []string `yaml:"trailers"`
}

// DefaultConfig returns a Config populated with sensible starter defaults.
// The caller can modify the returned value before marshalling it to disk.
func DefaultConfig() *Config {
	return &Config{
		TicketSource: "github",
		GitHub: GitHubTicketConfig{
			Owner:         "your-org",
			Repo:          "your-repo",
			FetchComments: true,
			Spec: ExtractionStrategy{
				StartMarker: "<!-- spec:start -->",
				EndMarker:   "<!-- spec:end -->",
			},
			Plan: ExtractionStrategy{
				StartMarker: "<!-- plan:start -->",
				EndMarker:   "<!-- plan:end -->",
			},
		},
		Mode:        "autonomous",
		Model:       "claude-sonnet-4-20250514",
		WorktreeDir: ".worktrees",
		StateDir:    ".soda",
		Limits: LimitsConfig{
			MaxCostPerTicket: 30.00,
			MaxCostPerPhase:  15.00,
		},
		Context: []string{"AGENTS.md"},
		Repos: []RepoConfig{
			{
				Name:        "your-repo",
				Forge:       "github",
				PushTo:      "your-user/your-repo",
				Target:      "your-org/your-repo",
				Description: "Main repository",
				Formatter:   "gofmt -w .",
				TestCommand: "go test ./...",
				Labels:      []string{"ai-assisted"},
			},
		},
		// Monitor.SelfUser left empty so that the empty-string guard in
		// runMonitor triggers a warning and stub fallback. Users must set
		// self_user explicitly in their config for comment classification.
		Monitor: MonitorConfig{},
	}
}

// Marshal serialises a Config to YAML bytes.
// When SelfUser is empty the serialised output includes an inline comment
// reminding users that the field is required for comment classification.
func Marshal(cfg *Config) ([]byte, error) {
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("config: marshal: %w", err)
	}

	// When self_user is empty, replace the bare `self_user: ""` line with
	// a commented-out example so the requirement is obvious in the generated file.
	if cfg.Monitor.SelfUser == "" {
		data = bytes.Replace(
			data,
			[]byte("  self_user: \"\""),
			[]byte("  self_user: \"\" # REQUIRED — set to your bot's GitHub username for comment classification"),
			1,
		)
	}

	return data, nil
}

// Load reads and parses a YAML config file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: read %s: %w", path, err)
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("config: parse %s: %w", path, err)
	}

	// Expand ~ prefix in paths that users commonly set to home-relative values.
	cfg.Auth.ApiKeyHelper = expandHome(cfg.Auth.ApiKeyHelper)
	cfg.Pi.Binary = expandHome(cfg.Pi.Binary)
	cfg.Pi.APIKeyHelper = expandHome(cfg.Pi.APIKeyHelper)
	agentDir, err := resolveRelativePath(cfg.Pi.AgentDir, filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("config: pi.agent_dir: %w", err)
	}
	cfg.Pi.AgentDir = agentDir

	// Enforce hard limit on convention_checklist to prevent prompt bloat.
	if len(cfg.ConventionChecklist) > maxConventionChecklistBytes {
		return nil, fmt.Errorf("config: convention_checklist exceeds %d-byte limit (%d bytes)",
			maxConventionChecklistBytes, len(cfg.ConventionChecklist))
	}

	return &cfg, nil
}

// resolveRelativePath expands a leading "~/" and makes a non-empty relative
// path absolute against baseDir (normally the directory containing the config
// file). An empty path stays empty so unset pi.agent_dir keeps Pi's default.
// This gives every consumer the same path regardless of the process working
// directory used at run time.
func resolveRelativePath(path, baseDir string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", nil
	}
	path = expandHome(path)
	if strings.HasPrefix(path, "~") {
		return "", fmt.Errorf("cannot expand %q: only ~/ is supported", path)
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path), nil
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", fmt.Errorf("resolve relative path %q against %q: %w", path, baseDir, err)
	}
	return filepath.Join(absBase, path), nil
}

// expandHome expands a leading "~/" in path to the current user's home
// directory. Go does not perform shell-style tilde expansion, so paths
// like "~/bin/get-key" would fail at runtime without this helper. If the
// home directory cannot be determined, the path is returned unchanged.
func expandHome(path string) string {
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

// EffectivePiModel returns the model Pi should run with: pi.model when set,
// otherwise the top-level model.
func (c *Config) EffectivePiModel() string {
	if c.Pi.Model != "" {
		return c.Pi.Model
	}
	return c.Model
}

// EffectiveAPIKeyEnv returns pi.api_key_env with surrounding whitespace
// removed. An empty raw value means no environment credential source is
// configured; a non-empty value that trims to empty is invalid and must be
// rejected with ValidatePiEnvName before use.
func (p PiConfig) EffectiveAPIKeyEnv() string {
	return pienv.EffectiveName(p.APIKeyEnv)
}

// EffectiveAPIKeyHelper returns pi.api_key_helper with surrounding whitespace
// removed. An empty raw value means no helper; a non-empty value that trims to
// empty is invalid and must be rejected with ValidatePiHelper.
func (p PiConfig) EffectiveAPIKeyHelper() string {
	return pienv.EffectiveHelper(p.APIKeyHelper)
}

// ValidatePiEnvName validates a configured pi.api_key_env value. An omitted
// (empty) value is valid and means ambient Pi auth; a present but blank or
// syntactically invalid name is an error.
func ValidatePiEnvName(raw string) error {
	return pienv.ValidateName(raw)
}

// ValidatePiHelper validates a configured pi.api_key_helper value. An omitted
// (empty) value is valid; a present but blank path is an error.
func ValidatePiHelper(raw string) error {
	return pienv.ValidateHelper(raw)
}

func validatePiEnv(env map[string]string) error {
	for key, value := range env {
		if key == "" || strings.ContainsAny(key, "=\x00") {
			return fmt.Errorf("pi: env key %q is invalid; use a name without '=' or NUL", key)
		}
		if strings.ContainsRune(value, '\x00') {
			return fmt.Errorf("pi: env value for %s contains a NUL byte", key)
		}
	}
	return nil
}

// ValidatePi checks the pi block for internal consistency. It returns nil
// unless runner is "pi", so a leftover pi block cannot break other runners.
//
// Structural rules enforced here; reachability of binaries and credentials is
// checked by `soda validate` and `soda doctor`.
func (c *Config) ValidatePi() error {
	if c.Runner != "pi" {
		return nil
	}

	if err := validatePiEnv(c.Pi.Env); err != nil {
		return err
	}
	if err := ValidatePiEnvName(c.Pi.APIKeyEnv); err != nil {
		return err
	}
	if err := ValidatePiHelper(c.Pi.APIKeyHelper); err != nil {
		return err
	}
	envName := c.Pi.EffectiveAPIKeyEnv()
	helper := c.Pi.EffectiveAPIKeyHelper()
	if helper != "" && envName != "" {
		return fmt.Errorf("pi: api_key_helper and api_key_env are mutually exclusive; configure one")
	}
	if c.Pi.Provider != "" && c.EffectivePiModel() == "" {
		return fmt.Errorf("pi: provider %q requires a model; set pi.model or the top-level model", c.Pi.Provider)
	}
	if (helper != "" || envName != "") && c.EffectivePiModel() == "" {
		return fmt.Errorf("pi: api_key_helper/api_key_env requires a model; set pi.model or the top-level model")
	}
	// Pi has no base-URL override for built-in providers (only models.json),
	// so the sandbox proxy cannot intercept its traffic. Fail closed instead
	// of letting requests bypass the proxy's budget and logging controls.
	if c.Sandbox.Enabled && c.Sandbox.Proxy.Enabled {
		return fmt.Errorf("pi: sandbox.proxy is not supported with runner: pi (Pi ignores base-URL environment overrides); disable sandbox.proxy, point the provider at your proxy in agent_dir/models.json, or use the claude/opencode runner")
	}
	return nil
}

// DefaultPath returns the default config file path: ~/.config/soda/soda.yaml.
func DefaultPath() (string, error) {
	configDir, err := os.UserConfigDir()
	if err != nil {
		home, homeErr := os.UserHomeDir()
		if homeErr != nil {
			return "", fmt.Errorf("config: cannot determine config directory: %w", err)
		}
		configDir = filepath.Join(home, ".config")
	}
	return filepath.Join(configDir, "soda", "soda.yaml"), nil
}
