package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/decko/soda/internal/config"
	"github.com/decko/soda/internal/git"
	"github.com/decko/soda/internal/pienv"
	"github.com/decko/soda/internal/pipeline"
	"github.com/decko/soda/internal/runner"
	"github.com/decko/soda/internal/sandbox"
	"github.com/decko/soda/schemas"
	"github.com/spf13/cobra"
)

func newValidateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "validate",
		Short: "Check config and phases without running",
		Long: `Validate configuration, phases, prompts, schemas, and context files
without executing the pipeline. Exits 0 if everything is valid
(warnings are OK), exits 1 if any validation error is found.

Use --session <ticket> to check schema version compatibility of stored
phase artifacts for a specific session.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadConfig(cmd)
			if err != nil {
				return err
			}
			session, _ := cmd.Flags().GetString("session")
			pipelineName, _ := cmd.Flags().GetString("pipeline")
			configOnly, _ := cmd.Flags().GetBool("config-only")
			if session != "" {
				return runValidateSession(cmd.OutOrStdout(), cfg, session, pipelineName)
			}
			return runValidate(cmd.OutOrStdout(), cmd.ErrOrStderr(), cfg, pipelineName, configOnly)
		},
	}

	cmd.Flags().String("pipeline", "", "pipeline name (default: phases.yaml)")
	cmd.Flags().String("session", "", "ticket key to check schema version compatibility")
	cmd.Flags().Bool("config-only", false, "skip environment presence checks (for secretless CI)")

	return cmd
}

// validationResult accumulates errors and warnings across validation stages.
type validationResult struct {
	errors   []string
	warnings []string
}

func (v *validationResult) addError(format string, args ...any) {
	v.errors = append(v.errors, fmt.Sprintf(format, args...))
}

func (v *validationResult) addWarning(format string, args ...any) {
	v.warnings = append(v.warnings, fmt.Sprintf(format, args...))
}

func (v *validationResult) hasErrors() bool {
	return len(v.errors) > 0
}

// runValidate runs all validation stages in order and prints results.
// Returns nil on success (exit 0), non-nil error on validation failure (exit 1).
func runValidate(w io.Writer, errW io.Writer, cfg *config.Config, pipelineName string, configOnly ...bool) error {
	result := &validationResult{}
	skipEnv := len(configOnly) > 0 && configOnly[0]

	// Stage 1: Config is already loaded (loadConfig succeeded).
	fmt.Fprintln(w, "✓ config: valid")

	// Stage 1.5: Pipelines path
	validatePipelinesPath(w, result, cfg)

	// Stage 2: Phases
	pl := validatePhases(w, result, cfg, pipelineName)

	// Stage 3: Prompts (only if phases loaded)
	if pl != nil {
		validatePrompts(w, result, pl)
	}

	// Stage 4: Schemas (only if phases loaded)
	if pl != nil {
		validateSchemas(w, result, pl)
	}

	// Stage 5: Context files
	validateContextFiles(w, result, cfg)

	// Stage 6: Convention checklist
	validateConventionChecklist(w, result, cfg)

	// Stage 7: Notify hooks
	validateNotify(w, result, cfg)

	// Stage 8: Transcript config
	validateTranscript(w, result, cfg)

	// Stage 9: Runner binary
	validateRunner(w, result, cfg, exec.LookPath)

	// Stage 9.5: Pi provider/credential configuration
	validatePiConfigWithOptions(w, result, cfg, os.Getenv, os.Stat, validateOptions{configOnly: skipEnv})

	// Stage 10: Sandbox wrapper binary
	validateSandboxWrapper(w, result, cfg, sandbox.WrapperBinaryPath)

	// Stage 11: MCP servers
	validateMCP(w, result, cfg, pl, exec.LookPath)

	// Print summary
	fmt.Fprintln(w)
	for _, warn := range result.warnings {
		fmt.Fprintf(errW, "⚠ warning: %s\n", warn)
	}
	for _, e := range result.errors {
		fmt.Fprintf(errW, "✗ error: %s\n", e)
	}

	if result.hasErrors() {
		fmt.Fprintf(w, "Validation failed: %d error(s), %d warning(s)\n", len(result.errors), len(result.warnings))
		return fmt.Errorf("validation failed with %d error(s)", len(result.errors))
	}

	fmt.Fprintf(w, "Validation passed: %d warning(s)\n", len(result.warnings))
	return nil
}

// validatePipelinesPath checks whether the configured pipelines_path directory
// exists on disk. Reports an error when the path is configured but the directory
// is missing, and an OK/not-configured status otherwise.
func validatePipelinesPath(w io.Writer, result *validationResult, cfg *config.Config) {
	if cfg.PipelinesPath == "" {
		fmt.Fprintln(w, "✓ pipelines_path: not configured")
		return
	}
	info, err := os.Stat(cfg.PipelinesPath)
	if err != nil {
		result.addError("pipelines_path: directory %q not found", cfg.PipelinesPath)
		return
	}
	if !info.IsDir() {
		result.addError("pipelines_path: %q is not a directory", cfg.PipelinesPath)
		return
	}
	fmt.Fprintf(w, "✓ pipelines_path: %s\n", cfg.PipelinesPath)
}

// validatePhases loads and validates the pipeline config (cross-references, structure).
func validatePhases(w io.Writer, result *validationResult, cfg *config.Config, pipelineName string) *pipeline.PhasePipeline {
	phasesPath, cleanup, err := resolvePhasesPath(pipelineName, cfg.PhasesPath, cfg.PipelinesPath)
	if err != nil {
		result.addError("phases: %v", err)
		return nil
	}
	if cleanup != nil {
		defer cleanup()
	}

	pl, err := pipeline.LoadPipeline(phasesPath)
	if err != nil {
		result.addError("phases: %v", err)
		return nil
	}

	fmt.Fprintf(w, "✓ phases: %d phases loaded\n", len(pl.Phases))
	return pl
}

// validatePrompts loads and validates each phase prompt and reviewer prompt.
func validatePrompts(w io.Writer, result *validationResult, pl *pipeline.PhasePipeline) {
	promptDir, err := extractEmbeddedPrompts()
	if err != nil {
		result.addError("prompts: extract embedded prompts: %v", err)
		return
	}
	defer os.RemoveAll(promptDir)

	// Build the loader with the same search order as the run command.
	loaderDirs := []string{"."}
	configDir, _ := os.UserConfigDir()
	if configDir != "" {
		loaderDirs = append([]string{filepath.Join(configDir, "soda")}, loaderDirs...)
	}
	loaderDirs = append(loaderDirs, promptDir)
	loader := pipeline.NewPromptLoader(loaderDirs...)

	// Create a reference loader for the embedded prompts only, used by
	// field coverage checks to compare override templates against defaults.
	embeddedLoader := pipeline.NewPromptLoader(promptDir)

	promptErrors := 0
	for _, phase := range pl.Phases {
		// Phase prompt (skip parallel-review phases that have no top-level prompt).
		if phase.Prompt != "" {
			if err := validateSinglePrompt(loader, embeddedLoader, phase.Prompt, result); err != nil {
				result.addError("prompts: phase %q: %v", phase.Name, err)
				promptErrors++
			}
		}

		// Reviewer prompts.
		for _, reviewer := range phase.Reviewers {
			if reviewer.Prompt != "" {
				label := fmt.Sprintf("%s/%s", phase.Name, reviewer.Name)
				if err := validateSinglePrompt(loader, embeddedLoader, reviewer.Prompt, result); err != nil {
					result.addError("prompts: reviewer %q: %v", label, err)
					promptErrors++
				}
			}
		}
	}

	if promptErrors == 0 {
		fmt.Fprintln(w, "✓ prompts: all templates valid")
	}
}

// validateSinglePrompt loads a prompt file and validates it as a Go template.
// If the loader fell back from a broken override to the embedded default,
// it records a warning so the user knows their custom file was rejected.
// Also checks prompt version and field coverage against the embedded defaults.
// embeddedLoader is a single-dir loader pointing at the embedded prompts
// directory, used for field coverage comparison; may be nil.
func validateSinglePrompt(loader *pipeline.PromptLoader, embeddedLoader *pipeline.PromptLoader, name string, result *validationResult) error {
	lr, err := loader.LoadWithSource(name)
	if err != nil {
		return fmt.Errorf("load %s: %w", name, err)
	}

	if lr.Fallback {
		result.addWarning("prompts: %s", lr.FallbackReason)
	}

	if err := pipeline.ValidateTemplate(lr.Content); err != nil {
		return fmt.Errorf("template %s: %w", name, err)
	}

	// Prompt version check: warn when the loaded template's version does not
	// match the expected embedded version (drift from schema changes).
	if warning := pipeline.CheckPromptVersion(name, lr.Content); warning != nil {
		result.addWarning("prompts: %s: %s", name, warning.Reason)
	}

	// Field coverage check: compare the fields referenced in the loaded
	// override template against the fields in the embedded default. Warn
	// when the override is missing fields that the embedded template uses,
	// since this may indicate the override has drifted from the current schema.
	if lr.IsOverride && embeddedLoader != nil {
		validateFieldCoverage(embeddedLoader, name, lr.Content, result)
	}

	return nil
}

// validateFieldCoverage compares the top-level PromptData fields referenced
// in the override template against those in the embedded default. Fields
// present in the embedded template but missing from the override are reported
// as warnings.
func validateFieldCoverage(embeddedLoader *pipeline.PromptLoader, name string, overrideContent string, result *validationResult) {
	// Only check known embedded prompts (custom phases have no reference).
	expectedVersion := pipeline.EmbeddedPromptVersion(name)
	if expectedVersion == 0 {
		return
	}

	overrideFields := pipeline.ScanPromptDataFields(overrideContent)
	if len(overrideFields) == 0 {
		// Override references no PromptData fields — unusual but valid.
		return
	}

	// Build a set of override fields for quick lookup.
	overrideSet := make(map[string]bool, len(overrideFields))
	for _, field := range overrideFields {
		overrideSet[field] = true
	}

	// Load the embedded version from the embedded-only loader.
	embeddedLR, embeddedErr := embeddedLoader.LoadWithSource(name)
	if embeddedErr != nil {
		return
	}

	embeddedFields := pipeline.ScanPromptDataFields(embeddedLR.Content)

	var missingFields []string
	for _, field := range embeddedFields {
		if !overrideSet[field] {
			missingFields = append(missingFields, field)
		}
	}

	if len(missingFields) > 0 {
		result.addWarning("prompts: %s: override is missing fields used by embedded default: %s",
			name, strings.Join(missingFields, ", "))
	}
}

// validateSchemas checks that each phase has a non-empty schema after
// the resolution done in LoadPipeline (inline or generated).
func validateSchemas(w io.Writer, result *validationResult, pl *pipeline.PhasePipeline) {
	missingSchemas := 0
	for _, phase := range pl.Phases {
		if strings.TrimSpace(phase.Schema) == "" {
			// Check if a generated schema exists.
			if schemas.SchemaFor(phase.Name) == "" {
				result.addWarning("schemas: phase %q has no schema", phase.Name)
				missingSchemas++
			}
		}
	}

	if missingSchemas == 0 {
		fmt.Fprintln(w, "✓ schemas: all phases have schemas")
	} else {
		fmt.Fprintf(w, "⚠ schemas: %d phase(s) missing schemas\n", missingSchemas)
	}
}

// validateContextFiles checks that each configured context file exists.
func validateContextFiles(w io.Writer, result *validationResult, cfg *config.Config) {
	if len(cfg.Context) == 0 {
		fmt.Fprintln(w, "✓ context: no context files configured")
		return
	}

	missing := 0
	for _, path := range cfg.Context {
		if _, err := os.Stat(path); err != nil {
			result.addWarning("context: file %q not found", path)
			missing++
		}
	}

	if missing == 0 {
		fmt.Fprintf(w, "✓ context: %d file(s) found\n", len(cfg.Context))
	} else {
		fmt.Fprintf(w, "✓ context: %d of %d file(s) found (%d missing)\n",
			len(cfg.Context)-missing, len(cfg.Context), missing)
	}
}

// validateConventionChecklist checks whether a convention checklist is
// configured. An empty checklist is a warning (conventions won't be injected
// into prompts); a populated checklist is reported as valid.
func validateConventionChecklist(w io.Writer, result *validationResult, cfg *config.Config) {
	if cfg.ConventionChecklist == "" {
		result.addWarning("convention_checklist: not set — prompts will not include repo conventions")
		fmt.Fprintln(w, "⚠ convention_checklist: not set")
		return
	}
	fmt.Fprintf(w, "✓ convention_checklist: %d bytes\n", len(cfg.ConventionChecklist))
}

// validateNotify checks notify hook configuration for obvious errors.
func validateNotify(w io.Writer, result *validationResult, cfg *config.Config) {
	if cfg.Notify.Webhook == nil && cfg.Notify.Script == nil &&
		cfg.Notify.OnFinish == nil && cfg.Notify.OnFailure == nil {
		fmt.Fprintln(w, "✓ notify: no hooks configured")
		return
	}

	hooks := 0
	if cfg.Notify.Webhook != nil {
		hooks++
		validateNotifyWebhook(result, "notify", cfg.Notify.Webhook)
	}

	if cfg.Notify.Script != nil {
		hooks++
		validateNotifyScript(result, "notify", cfg.Notify.Script)
	}

	if cfg.Notify.OnFinish != nil {
		hooks++
		if cfg.Notify.OnFinish.Webhook != nil {
			validateNotifyWebhook(result, "notify.on_finish", cfg.Notify.OnFinish.Webhook)
		}
		if cfg.Notify.OnFinish.Script != nil {
			validateNotifyScript(result, "notify.on_finish", cfg.Notify.OnFinish.Script)
		}
	}

	if cfg.Notify.OnFailure != nil {
		hooks++
		if cfg.Notify.OnFailure.Webhook != nil {
			validateNotifyWebhook(result, "notify.on_failure", cfg.Notify.OnFailure.Webhook)
		}
		if cfg.Notify.OnFailure.Script != nil {
			validateNotifyScript(result, "notify.on_failure", cfg.Notify.OnFailure.Script)
		}
	}

	fmt.Fprintf(w, "✓ notify: %d hook(s) configured\n", hooks)
}

// validateNotifyWebhook checks a webhook config for obvious errors.
func validateNotifyWebhook(result *validationResult, prefix string, wh *config.WebhookNotifyConfig) {
	if wh.URL == "" {
		result.addWarning("%s: webhook configured but URL is empty", prefix)
	} else if !strings.HasPrefix(wh.URL, "http://") && !strings.HasPrefix(wh.URL, "https://") {
		result.addWarning("%s: webhook URL %q does not start with http:// or https://", prefix, wh.URL)
	}
}

// validateNotifyScript checks a script config for obvious errors, including
// whether the binary exists on disk.
func validateNotifyScript(result *validationResult, prefix string, sc *config.ScriptNotifyConfig) {
	if sc.Command == "" {
		result.addWarning("%s: script configured but command is empty", prefix)
		return
	}
	parts := strings.Fields(sc.Command)
	binary := parts[0]
	if _, err := exec.LookPath(binary); err != nil {
		result.addWarning("%s: script binary %q not found in PATH: %v", prefix, binary, err)
	}
}

// runValidateSession checks schema version compatibility for a stored session.
// It loads the pipeline, reads each completed phase's artifact, extracts the
// _schema_version field, and compares it against the current schema hash.
func runValidateSession(w io.Writer, cfg *config.Config, ticketKey string, pipelineName string) error {
	// Load pipeline.
	phasesPath, cleanup, err := resolvePhasesPath(pipelineName, cfg.PhasesPath, cfg.PipelinesPath)
	if err != nil {
		return fmt.Errorf("validate session: %w", err)
	}
	if cleanup != nil {
		defer cleanup()
	}
	pl, err := pipeline.LoadPipeline(phasesPath)
	if err != nil {
		return fmt.Errorf("validate session: %w", err)
	}

	// Resolve state directory relative to repo root, matching runPipeline.
	stateDir := cfg.StateDir
	if !filepath.IsAbs(stateDir) {
		repoRoot, rootErr := git.RepoRoot(context.Background(), ".")
		if rootErr != nil {
			return fmt.Errorf("validate session: resolve repo root: %w", rootErr)
		}
		stateDir = filepath.Join(repoRoot, stateDir)
	}
	sessionDir := filepath.Join(stateDir, ticketKey)
	if _, err := os.Stat(sessionDir); err != nil {
		return fmt.Errorf("validate session: state directory not found for %q: %w", ticketKey, err)
	}

	state, err := pipeline.LoadOrCreate(stateDir, ticketKey)
	if err != nil {
		return fmt.Errorf("validate session: %w", err)
	}

	fmt.Fprintf(w, "Session: %s\n\n", ticketKey)

	hasIssues := false
	for _, phase := range pl.Phases {
		currentVersion := schemas.SchemaVersionFor(phase.Name)

		if !state.IsCompleted(phase.Name) {
			fmt.Fprintf(w, "  %-15s  ⏭  not completed\n", phase.Name)
			continue
		}

		if currentVersion == "" {
			fmt.Fprintf(w, "  %-15s  ⏭  no schema defined\n", phase.Name)
			continue
		}

		storedVersion, err := extractSessionSchemaVersion(state, phase.Name)
		if err != nil {
			fmt.Fprintf(w, "  %-15s  ⚠  cannot read artifact: %v\n", phase.Name, err)
			hasIssues = true
			continue
		}

		if storedVersion == "" {
			fmt.Fprintf(w, "  %-15s  ⚠  no _schema_version (old artifact)\n", phase.Name)
			hasIssues = true
			continue
		}

		if storedVersion == currentVersion {
			fmt.Fprintf(w, "  %-15s  ✓  current (%s)\n", phase.Name, truncateVersion(storedVersion, 8))
		} else {
			fmt.Fprintf(w, "  %-15s  ✗  outdated (stored: %s, current: %s)\n", phase.Name, truncateVersion(storedVersion, 8), truncateVersion(currentVersion, 8))
			hasIssues = true
		}
	}

	fmt.Fprintln(w)
	if hasIssues {
		fmt.Fprintln(w, "Some phases have schema compatibility issues. Use --force on resume to override.")
		return fmt.Errorf("session %s has schema compatibility issues", ticketKey)
	}
	fmt.Fprintln(w, "All phase schemas are current.")
	return nil
}

// extractSessionSchemaVersion reads the _schema_version from a phase result file.
func extractSessionSchemaVersion(state *pipeline.State, phase string) (string, error) {
	data, err := state.ReadResult(phase)
	if err != nil {
		return "", err
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return "", fmt.Errorf("unmarshal: %w", err)
	}

	versionRaw, ok := obj["_schema_version"]
	if !ok {
		return "", nil
	}

	var version string
	if err := json.Unmarshal(versionRaw, &version); err != nil {
		return "", fmt.Errorf("unmarshal _schema_version: %w", err)
	}
	return version, nil
}

// truncateVersion returns the first n characters of version, or the full
// string when it is shorter than n. This guards against panics on corrupted
// or manually edited _schema_version values.
func truncateVersion(version string, maxLen int) string {
	if len(version) <= maxLen {
		return version
	}
	return version[:maxLen]
}

// validateRunner checks that the configured runner binary is available in PATH.
// Reports available alternatives when the configured runner is not found.
// The lookPath parameter follows the injection pattern used by doctorEnv.LookPath
// so tests can fully control binary resolution.
func validateRunner(w io.Writer, result *validationResult, cfg *config.Config, lookPath func(string) (string, error)) {
	runnerName := cfg.Runner
	if runnerName == "" {
		runnerName = "claude" // default runner
	}

	// Resolve the effective binary: runner-specific config overrides the default.
	binaryName := ""
	switch runnerName {
	case "pi":
		binaryName = cfg.Pi.Binary
	case "opencode":
		binaryName = cfg.Opencode.Binary
	}

	info := runner.AgentByName(runnerName)
	if binaryName == "" && info != nil {
		binaryName = info.Binary
	}
	if binaryName == "" {
		binaryName = runnerName
	}

	_, err := lookPath(binaryName)
	if err != nil {
		hint := runner.InstallHint(info)
		errMsg := fmt.Sprintf("runner: %s (%s) not found in PATH", runnerName, binaryName)
		if hint != "" {
			errMsg += fmt.Sprintf("; install: %s", hint)
		}

		// Report available alternatives.
		var alternatives []string
		for _, agent := range runner.KnownAgents {
			if agent.Name == runnerName {
				continue
			}
			if _, lookErr := lookPath(agent.Binary); lookErr == nil {
				alternatives = append(alternatives, agent.Name)
			}
		}
		if len(alternatives) > 0 {
			errMsg += fmt.Sprintf("; available alternatives: %s", strings.Join(alternatives, ", "))
		}

		result.addWarning("%s", errMsg)
		return
	}

	fmt.Fprintf(w, "✓ runner: %s (%s)\n", runnerName, binaryName)
}

// validatePiConfig checks the pi block: provider/model pairing, credential
// source consistency, and reachability of the helper and agent directory. It is
// a no-op unless runner: pi is selected.
//
// getenv and stat are injected for testability, following the same pattern as
// validateRunner's lookPath parameter.
func validatePiConfig(
	w io.Writer,
	result *validationResult,
	cfg *config.Config,
	getenv func(string) string,
	stat func(string) (os.FileInfo, error),
) {
	validatePiConfigWithOptions(w, result, cfg, getenv, stat, validateOptions{})
}

type validateOptions struct {
	configOnly bool
}

func validatePiConfigWithOptions(
	w io.Writer,
	result *validationResult,
	cfg *config.Config,
	getenv func(string) string,
	stat func(string) (os.FileInfo, error),
	opts validateOptions,
) {
	if cfg.Runner != "pi" {
		fmt.Fprintln(w, "✓ pi: not selected")
		return
	}

	validateErr := cfg.ValidatePi()

	model := cfg.EffectivePiModel()
	switch {
	case cfg.Pi.Provider != "" && model != "":
		fmt.Fprintf(w, "✓ pi: provider %s, model %s\n", cfg.Pi.Provider, model)
	case model != "":
		fmt.Fprintf(w, "✓ pi: model %s (provider chosen by pi)\n", model)
	default:
		result.addWarning("pi: no provider or model configured — pi will use its own default model")
	}

	envName := cfg.Pi.EffectiveAPIKeyEnv()
	envNameErr := config.ValidatePiEnvName(cfg.Pi.APIKeyEnv)
	helper := cfg.Pi.EffectiveAPIKeyHelper()
	helperErr := config.ValidatePiHelper(cfg.Pi.APIKeyHelper)
	// ValidatePi already reports the first pi configuration error; dedupe
	// field-level errors locally instead of changing validationResult globally.
	seenErrors := map[string]bool{}
	addPiError := func(err error) {
		if err == nil || seenErrors[err.Error()] {
			return
		}
		seenErrors[err.Error()] = true
		result.addError("%v", err)
	}
	addPiError(validateErr)
	addPiError(envNameErr)
	addPiError(helperErr)

	configuredKey := false
	switch {
	case validateErr != nil:
		fmt.Fprintf(w, "✗ pi auth: %v\n", validateErr)
	case envNameErr != nil:
		fmt.Fprintf(w, "✗ pi auth: %v\n", envNameErr)
	case helperErr != nil:
		fmt.Fprintf(w, "✗ pi auth: %v\n", helperErr)
	case helper != "":
		info, err := stat(helper)
		if err != nil {
			result.addError("pi: api_key_helper %s is not accessible: %v", helper, err)
		} else if info.Mode()&0o111 == 0 || !info.Mode().IsRegular() {
			result.addError("pi: api_key_helper %s is not executable or not a regular file (chmod +x -- %s)", helper, pienv.ShellQuote(helper))
		} else {
			fmt.Fprintf(w, "✓ pi auth: api_key_helper %s\n", helper)
			configuredKey = true
		}
	case envName != "":
		if strings.TrimSpace(getenv(envName)) == "" {
			if opts.configOnly {
				fmt.Fprintf(w, "⚠ pi auth: api_key_env %s is not set in this shell (skipped by --config-only)\n", envName)
				result.addWarning("pi: api_key_env %s is not set in this shell (skipped by --config-only)", envName)
			} else {
				result.addError("pi: api_key_env %s is not set, empty, or whitespace-only in this shell — %s", envName, pienv.EnvHint(envName))
			}
		} else {
			fmt.Fprintf(w, "✓ pi auth: api_key_env %s (set)\n", envName)
			configuredKey = true
		}
	default:
		fmt.Fprintln(w, "✓ pi auth: ambient (pi auth.json, provider env vars, or OAuth login)")
	}

	// A key configured in soda.yaml is passed with --api-key, which outranks a
	// credential saved by `pi auth login`. Say so when both exist so the
	// override is never silent.
	if configuredKey && cfg.Pi.Provider != "" {
		if credType, authPath := runner.PiStoredCredential(cfg.Pi.AgentDir, cfg.Pi.Provider); credType != "" {
			logout := fmt.Sprintf("pi auth logout %s", cfg.Pi.Provider)
			if cfg.Pi.AgentDir != "" {
				logout = fmt.Sprintf("pi --agent-dir %s auth logout %s", cfg.Pi.AgentDir, cfg.Pi.Provider)
			}
			result.addWarning("pi: a saved %s credential for provider %s exists in %s — the key configured in soda.yaml overrides it (unset pi.api_key_env/pi.api_key_helper to use the saved login, or remove it with: %s)", credType, cfg.Pi.Provider, authPath, logout)
		}
	}

	if cfg.Pi.AgentDir != "" {
		info, err := stat(cfg.Pi.AgentDir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				result.addError("pi: agent_dir %s does not exist — create it with: mkdir -p -m 700 %s, then: pi auth login <provider> --agent-dir %s", cfg.Pi.AgentDir, pienv.ShellQuote(cfg.Pi.AgentDir), pienv.ShellQuote(cfg.Pi.AgentDir))
			} else {
				result.addError("pi: agent_dir %s is not accessible: %v", cfg.Pi.AgentDir, err)
			}
		} else if !info.IsDir() {
			result.addError("pi: agent_dir %s is not a directory — point pi.agent_dir at a directory", cfg.Pi.AgentDir)
		} else {
			fmt.Fprintf(w, "✓ pi agent-dir: %s\n", cfg.Pi.AgentDir)
		}
	}
}

// validateSandboxWrapper checks that the arapuca wrapper binary is present
// when sandbox mode is enabled. The wrapper is required for Landlock/seccomp
// enforcement. Skipped cleanly when sandbox is disabled.
func validateSandboxWrapper(w io.Writer, result *validationResult, cfg *config.Config, wrapperPath func() string) {
	if !cfg.Sandbox.Enabled {
		fmt.Fprintln(w, "✓ sandbox-wrapper: not needed (sandbox disabled)")
		return
	}
	path := wrapperPath()
	if path == "" {
		result.addError("sandbox-wrapper: arapuca wrapper binary not found — Landlock/seccomp enforcement will not work; install: sudo dnf install arapuca")
		return
	}
	fmt.Fprintf(w, "✓ sandbox-wrapper: %s\n", path)
	if libVer := sandbox.ArapucaLibraryVersion; libVer != "" {
		if out, cmdErr := exec.Command("arapuca", "--version").CombinedOutput(); cmdErr == nil {
			if wver := extractSemver(string(out)); wver != "" && compareSemver(wver, libVer) < 0 {
				result.addWarning("sandbox-wrapper: wrapper %s older than library %s — upgrade: sudo dnf upgrade arapuca", wver, libVer)
			}
		}
	}
}

// validateTranscript checks that the transcript level is a recognized value.
func validateTranscript(w io.Writer, result *validationResult, cfg *config.Config) {
	level := cfg.Transcript.Level
	switch level {
	case "", "off":
		fmt.Fprintln(w, "✓ transcript: off (default)")
	case "tools":
		fmt.Fprintln(w, "✓ transcript: tools")
	case "full":
		fmt.Fprintln(w, "✓ transcript: full")
	default:
		result.addError("transcript: unknown level %q (expected 'tools', 'full', or 'off')", level)
	}
}

// validateMCP checks that each declared MCP server's command binary exists in
// PATH and warns when a phase references an undeclared MCP server.
// The lookPath parameter is injected for testability, following the same
// pattern as validateRunner.
func validateMCP(w io.Writer, result *validationResult, cfg *config.Config, pl *pipeline.PhasePipeline, lookPath func(string) (string, error)) {
	if len(cfg.MCP.Servers) == 0 {
		fmt.Fprintln(w, "✓ mcp: no servers configured")
		return
	}

	// Check each declared server's binary.
	for name, server := range cfg.MCP.Servers {
		_, err := lookPath(server.Command)
		if err != nil {
			result.addWarning("mcp: server %q: command %q not found in PATH", name, server.Command)
			fmt.Fprintf(w, "  ✗ mcp server %s: %s not found\n", name, server.Command)
		} else {
			fmt.Fprintf(w, "  ✓ mcp server %s: %s\n", name, server.Command)
		}
	}

	// Warn about phases referencing undeclared servers.
	if pl != nil {
		for _, phase := range pl.Phases {
			for _, serverName := range phase.MCPServers {
				if _, declared := cfg.MCP.Servers[serverName]; !declared {
					result.addWarning("mcp: phase %q references undeclared server %q", phase.Name, serverName)
				}
			}
		}
	}
}
