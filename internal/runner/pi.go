package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// PiRunner implements Runner by invoking the Pi coding agent CLI.
type PiRunner struct {
	binary   string // resolved absolute path to pi binary
	settings PiSettings
}

// compile-time interface check
var _ Runner = (*PiRunner)(nil)

// NewPiRunner creates a PiRunner backed by the Pi coding agent CLI.
//
// settings carries the provider, model, agent directory, and credential
// delivery described in soda.yaml. Every invocation receives its working
// directory through RunOpts.
func NewPiRunner(settings PiSettings) (*PiRunner, error) {
	binary := settings.Binary
	if binary == "" {
		binary = "pi"
	}

	resolved, err := exec.LookPath(binary)
	if err != nil {
		return nil, fmt.Errorf("pi binary %q not found: %w", binary, err)
	}

	return &PiRunner{
		binary:   resolved,
		settings: settings,
	}, nil
}

// Run maps runner.RunOpts to Pi CLI arguments, invokes the CLI, and maps the result back.
func (r *PiRunner) Run(ctx context.Context, opts RunOpts) (*RunResult, error) {
	// Validate WorkDir — must be present and absolute.
	if opts.WorkDir == "" {
		return nil, fmt.Errorf("pi runner: WorkDir is required")
	}
	if !filepath.IsAbs(opts.WorkDir) {
		return nil, fmt.Errorf("pi runner: WorkDir must be absolute: %s", opts.WorkDir)
	}

	// Validate output schema.
	if opts.OutputSchema != "" {
		if len(opts.OutputSchema) > 256*1024 {
			return nil, fmt.Errorf("pi runner: output schema exceeds 256KB limit")
		}
		if !json.Valid([]byte(opts.OutputSchema)) {
			return nil, fmt.Errorf("pi runner: output schema is not valid JSON")
		}
	}
	if err := ValidatePiModelOverride(opts, r.settings); err != nil {
		return nil, err
	}
	if err := ValidatePiPrompt(opts.UserPrompt); err != nil {
		return nil, err
	}

	// Pi has no --json-schema flag: write the phase prompt (plus the output
	// schema contract) to a file and hand its path to --system-prompt.
	var systemPromptPath string
	if opts.SystemPrompt != "" || opts.OutputSchema != "" {
		content := opts.SystemPrompt + PiSystemPromptSuffix(opts.OutputSchema)
		// Standalone has no sandbox constraint; keep the temp file out of the
		// git worktree so the agent cannot commit it or dirty status checks.
		path, err := writeSystemPromptFile("", content)
		if err != nil {
			return nil, fmt.Errorf("pi runner: write system prompt: %w", err)
		}
		defer os.Remove(path)
		systemPromptPath = path
	}

	// SODA runs Pi with --no-mcp; warn when a phase declares MCP servers so
	// the operator knows the declaration has no effect.
	if len(opts.MCPServers) > 0 {
		fmt.Fprintf(os.Stderr, "pi runner: warning: MCP servers are declared but SODA runs Pi with --no-mcp; ignoring. Use the opencode or claude runner for MCP.\n")
	}

	args := BuildPiArgs(opts, r.settings, systemPromptPath)

	// Apply per-phase timeout.
	if opts.Timeout > 0 {
		phaseDeadline := time.Now().Add(opts.Timeout)
		if existingDeadline, hasDeadline := ctx.Deadline(); !hasDeadline || phaseDeadline.Before(existingDeadline) {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
			defer cancel()
		}
	}

	// Budget tracking: cancel if cost exceeds budget.
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()
	budgetCtx := runCtx
	var budgetCancel context.CancelFunc
	if opts.MaxBudgetUSD > 0 {
		budgetCtx, budgetCancel = context.WithCancel(runCtx)
		defer budgetCancel()
	}

	cmd := exec.CommandContext(budgetCtx, r.binary, args...)
	cmd.Dir = opts.WorkDir
	cmd.Env = piProcessEnv(r.settings)

	// Process group isolation — kill the entire group on cancel.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
	cmd.WaitDelay = 5 * time.Second

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("pi runner: stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("pi runner: stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return nil, &TransientError{
			Reason: "unknown",
			Err:    fmt.Errorf("pi runner: start: %w", err),
		}
	}

	// Drain stdout and stderr concurrently.
	var outputBuf piLimitedBuffer
	outputBuf.max = 50 * 1024 * 1024 // 50MB
	var stderrBuf piLimitedBuffer
	stderrBuf.max = 1024 * 1024 // 1MB

	var stdoutErr error
	var wg sync.WaitGroup
	wg.Add(2)

	var costAccumulator float64
	budgetExceeded := false

	go func() {
		defer wg.Done()
		scanner := newLineScanner(stdout)
		// Budget accounting: message_end costs are final for a message, while
		// message_update carries the running total for the message in flight.
		// Sampling both bounds overshoot inside long tool-heavy turns.
		var completedCost, inFlightCost float64
		for scanner.Scan() {
			line := scanner.Bytes()
			outputBuf.Write(line)
			outputBuf.Write([]byte("\n"))

			if opts.MaxBudgetUSD > 0 {
				var event PiEvent
				if json.Unmarshal(line, &event) == nil {
					switch event.Type {
					case "message_start":
						if event.Message != nil && event.Message.Role == "assistant" {
							inFlightCost = 0
						}
					case "message_update":
						if event.Usage != nil && event.Usage.Cost != nil {
							inFlightCost = event.Usage.Cost.Total
						}
					case "message_end":
						if event.Message != nil && event.Message.Role == "assistant" &&
							event.Message.Usage != nil && event.Message.Usage.Cost != nil {
							completedCost += event.Message.Usage.Cost.Total
							inFlightCost = 0
						}
					}

					costAccumulator = completedCost + inFlightCost
					if costAccumulator >= opts.MaxBudgetUSD {
						budgetExceeded = true
						if budgetCancel != nil {
							budgetCancel()
						}
					}
				}
			}

			// Forward displayable text to onChunk.
			if opts.OnChunk != nil {
				var event PiEvent
				if json.Unmarshal(line, &event) == nil {
					delta := piTextDelta(event)
					if delta != "" {
						func() {
							defer func() {
								if rec := recover(); rec != nil {
									fmt.Fprintf(os.Stderr, "pi runner: onChunk panic: %v\n", rec)
								}
							}()
							opts.OnChunk(delta)
						}()
					}
				}
			}
		}
		if err := scanner.Err(); err != nil {
			// A scanner failure (e.g. an oversized line) stops reading stdout.
			// Cancel the child and drain the pipe so a blocked writer cannot
			// wedge the stderr drain / wg.Wait, and classify oversized lines
			// as non-retryable rather than a doomed ParseError retry.
			runCancel()
			_, _ = io.Copy(io.Discard, stdout)
			stdoutErr = classifyPiScanError(err)
		}
	}()

	go func() {
		defer wg.Done()
		buf := make([]byte, 32*1024)
		for {
			n, readErr := stderr.Read(buf)
			if n > 0 {
				stderrBuf.Write(buf[:n])
			}
			if readErr != nil {
				break
			}
		}
	}()

	wg.Wait()

	// Budget exceeded takes precedence over stdout drain errors — we must
	// always revert the worktree when the budget is blown, even if the
	// stdout scanner also failed (e.g. line exceeded the buffer limit).
	if budgetExceeded {
		// Let the killed command exit before reverting so it cannot write
		// into the worktree after the revert runs.
		cmd.Wait()
		if revertErr := revertWorktree(opts.WorkDir); revertErr != nil {
			return nil, &TransientError{
				Reason: "budget_exceeded",
				Err:    fmt.Errorf("pi runner: budget exceeded ($%.2f >= $%.2f); %w", costAccumulator, opts.MaxBudgetUSD, revertErr),
			}
		}
		return nil, &TransientError{
			Reason: "budget_exceeded",
			Err:    fmt.Errorf("pi runner: budget exceeded ($%.2f >= $%.2f)", costAccumulator, opts.MaxBudgetUSD),
		}
	}

	// Check stdout drain error.
	if stdoutErr != nil {
		cmd.Wait()
		return nil, stdoutErr
	}

	waitErr := cmd.Wait()

	if waitErr != nil {
		// Context cancellation — not retryable.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if budgetCtx.Err() != nil {
			if revertErr := revertWorktree(opts.WorkDir); revertErr != nil {
				return nil, &TransientError{
					Reason: "budget_exceeded",
					Err:    fmt.Errorf("pi runner: budget exceeded; %w", revertErr),
				}
			}
			return nil, &TransientError{
				Reason: "budget_exceeded",
				Err:    fmt.Errorf("pi runner: budget exceeded"),
			}
		}

		// Non-zero exit: try parsing stdout first.
		if outputBuf.Len() > 0 && !outputBuf.overflow {
			parsed, parseErr := ParsePiStream(outputBuf.Bytes(), nil)
			if parseErr == nil && len(parsed.Output) > 0 {
				return piStreamToResult(parsed), nil
			}
		}

		// Classify the exit error.
		stderrBytes := stderrBuf.Bytes()
		return nil, classifyPiExitError(r.settings, waitErr, stderrBytes)
	}

	// Check buffer overflow.
	if outputBuf.overflow {
		return nil, &ParseError{
			Err: fmt.Errorf("pi runner: stdout exceeded %d byte buffer limit", outputBuf.max),
		}
	}

	parsed, err := ParsePiStream(outputBuf.Bytes(), nil)
	if err != nil {
		return nil, err
	}

	// Validate output against schema.
	if opts.OutputSchema != "" {
		if valErr := ValidatePiOutput(parsed.Output, opts.OutputSchema); valErr != nil {
			return nil, valErr
		}
	}

	return piStreamToResult(parsed), nil
}

// piProcessEnv returns the environment for the Pi process: the parent
// environment with pi.env overrides applied. Resolved credentials travel on the
// command line (--api-key), not in the environment.
func piProcessEnv(settings PiSettings) []string {
	return mergeEnv(os.Environ(), settings.ExtraEnv)
}

// mergeEnv returns base with the override keys replaced by their new values.
// Later entries win in most libc implementations, but duplicate keys are
// avoided entirely so the child sees exactly one value per variable.
func mergeEnv(base []string, overrides map[string]string) []string {
	if len(overrides) == 0 {
		return base
	}
	merged := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		key := entry
		if idx := strings.IndexByte(entry, '='); idx >= 0 {
			key = entry[:idx]
		}
		if _, skip := overrides[key]; skip {
			continue
		}
		merged = append(merged, entry)
	}
	for key, val := range overrides {
		merged = append(merged, key+"="+val)
	}
	return merged
}

// piTextDelta extracts the displayable text from a Pi streaming event.
func piTextDelta(event PiEvent) string {
	if event.Type != "message_update" || event.AssistantMessageEvent == nil {
		return ""
	}
	if event.AssistantMessageEvent.Type != "text_delta" {
		return ""
	}
	return event.AssistantMessageEvent.Delta
}

// piStreamToResult converts a PiStreamResult to a RunResult.
func piStreamToResult(parsed *PiStreamResult) *RunResult {
	return &RunResult{
		Output:        parsed.Output,
		RawText:       parsed.RawText,
		CostUSD:       parsed.CostUSD,
		TokensIn:      parsed.TokensIn,
		TokensOut:     parsed.TokensOut,
		CacheTokensIn: parsed.CacheTokens,
		Turns:         parsed.Turns,
	}
}

// classifyPiExitError categorizes a Pi process exit failure.
//
// Credential and configuration failures are returned as plain errors (no
// retry): retrying cannot fix a missing API key, and the operator needs the
// message verbatim. Everything else is transient.
func classifyPiExitError(settings PiSettings, waitErr error, stderr []byte) error {
	stderrText := string(stderr)
	stderrLower := strings.ToLower(stderrText)

	// Configuration / credential failures: not retryable. Patterns match the
	// exact strings Pi 1.8.0 writes on failure.
	configPatterns := []struct {
		substrings []string
		message    string
	}{
		{[]string{"no api key found", "no models available", "credentials_not_configured"}, credentialsHint(settings)},
		{[]string{"unknown provider", "provider_not_found"}, fmt.Sprintf("provider %q is not known to Pi; check pi.provider (and pi.agent_dir/models.json for custom providers)", settings.Provider)},
		{[]string{"unknown model", "model not found", "no model"}, fmt.Sprintf("model %q is not available for provider %q; check pi.model", settings.Model, settings.Provider)},
		{[]string{"invalid api key", "invalid_api_key", "401:", "401 unauthorized", "unauthorized"}, "the provider rejected the configured credential; check pi.api_key_helper/api_key_env or run: pi auth login <provider>"},
		{[]string{"auth checks require"}, "pi auth check needs --provider or --model; set pi.provider (or pi.model) in soda.yaml"},
	}
	for _, pattern := range configPatterns {
		for _, sub := range pattern.substrings {
			if strings.Contains(stderrLower, sub) {
				return fmt.Errorf("pi: %s", pattern.message)
			}
		}
	}

	patterns := []struct {
		substrings []string
		reason     string
	}{
		{[]string{"rate limit", " 429", "too many requests"}, "rate_limit"},
		{[]string{"timeout", " 504", " 529"}, "timeout"},
		{[]string{"overloaded", " 500", " 502", " 503", "server error", "internal error"}, "overloaded"},
		{[]string{"connection refused", "econnreset", "connection reset"}, "connection"},
	}

	for _, pattern := range patterns {
		for _, sub := range pattern.substrings {
			if strings.Contains(stderrLower, sub) {
				return &TransientError{
					Reason: pattern.reason,
					Err:    fmt.Errorf("pi exited: %w", waitErr),
				}
			}
		}
	}

	return &TransientError{
		Reason: "unknown",
		Err:    fmt.Errorf("pi exited: %w", waitErr),
	}
}

// credentialsHint builds an actionable message for a missing Pi credential.
func credentialsHint(settings PiSettings) string {
	provider := settings.Provider
	if provider == "" {
		provider = "<provider>"
	}
	return fmt.Sprintf("no API key available for provider %q; set pi.api_key_helper or pi.api_key_env in soda.yaml, export the provider's API key, or run: pi auth login %s", provider, provider)
}

// ErrRevertFailed marks a budget-abort error whose worktree revert did not
// complete cleanly. Callers can test errors.Is(err, ErrRevertFailed) to tell it
// apart from a clean budget abort.
var ErrRevertFailed = errors.New("worktree revert failed")

// revertWorktree discards agent changes in a worktree after a budget overrun.
// Tracked and staged changes are reset to HEAD in place; in a linked
// (soda-managed) worktree, untracked files/directories are then removed with
// git clean -fd. Ignored files and the worktree root's .soda and .worktrees
// directories are preserved; nested git repositories are left in place by git
// git clean. Untracked cleanup runs only in a soda-managed linked worktree
// (marked by git.CreateWorktree); in a main checkout or unmanaged worktree only
// tracked changes are reset, so pre-existing untracked files are never
// deleted there. workDir must be a committed repository root. Every failure
// wraps ErrRevertFailed; clean is skipped when an earlier reset fails.
func revertWorktree(workDir string) error {
	if workDir == "" {
		return fmt.Errorf("%w: workDir is empty", ErrRevertFailed)
	}
	env := gitRevertEnv()
	top, err := gitRevertOutput(workDir, env, "rev-parse", "--show-toplevel")
	if err != nil {
		return fmt.Errorf("%w: git rev-parse --show-toplevel: %v", ErrRevertFailed, err)
	}
	if !sameWorktreeRoot(workDir, top) {
		return fmt.Errorf("%w: worktree %q is not the repository root %q", ErrRevertFailed, workDir, top)
	}
	gitDir, err := gitRevertOutput(workDir, env, "rev-parse", "--git-dir")
	if err != nil {
		return fmt.Errorf("%w: git rev-parse --git-dir: %v", ErrRevertFailed, err)
	}
	commonDir, err := gitRevertOutput(workDir, env, "rev-parse", "--git-common-dir")
	if err != nil {
		return fmt.Errorf("%w: git rev-parse --git-common-dir: %v", ErrRevertFailed, err)
	}
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(workDir, gitDir)
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(workDir, commonDir)
	}
	linked := !sameWorktreeRoot(gitDir, commonDir)
	managed := false
	if linked {
		if _, statErr := os.Stat(filepath.Join(gitDir, "soda-managed")); statErr == nil {
			managed = true
		}
	}

	// Unstage first: a hard reset deletes staged-new files outright, including
	// protected paths such as a staged .soda/state.json. After this mixed
	// reset the index matches HEAD, so the hard reset only restores tracked
	// files and leaves untracked protected paths to the clean exclusions.
	unstage := gitRevertCommand(workDir, env, "reset", "-q", "HEAD", "--", ".")
	if out, err := unstage.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: git reset HEAD -- .: %v: %s", ErrRevertFailed, err, strings.TrimSpace(string(out)))
	}
	// Checkout filters from agent-writable repo config/.gitattributes must not
	// execute on the host during reset; disable every configured driver.
	overrides := filterOverrideArgs(workDir, env)
	reset := gitRevertCommand(workDir, env, append(overrides, "reset", "--hard", "HEAD")...)
	if out, err := reset.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: git reset --hard HEAD: %v: %s", ErrRevertFailed, err, strings.TrimSpace(string(out)))
	}
	if !managed {
		fmt.Fprintf(os.Stderr, "soda: skipping untracked cleanup: %s is not a soda-managed worktree\n", workDir)
		return nil
	}
	clean := gitRevertCommand(workDir, env, append(overrides, "clean", "-fd", "-q", "-e", "/.soda", "-e", "/.worktrees", "--", ".")...)
	out, err := clean.CombinedOutput()
	message := strings.TrimSpace(string(out))
	if err != nil {
		return fmt.Errorf("%w: git clean -fd: %v: %s", ErrRevertFailed, err, message)
	}
	if message != "" {
		fmt.Fprintf(os.Stderr, "soda: revert cleanup: %s\n", message)
	}
	return nil
}

// filterOverrideArgs returns -c overrides that neutralize every checkout
// filter driver declared in repo config, so git reset --hard cannot execute
// agent-configured commands on the host during the revert.
func filterOverrideArgs(workDir string, env []string) []string {
	cmd := gitRevertCommand(workDir, env, "config", "--get-regexp", `^filter\..*\.(smudge|clean|process|required)$`)
	out, _ := cmd.Output()
	drivers := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		parts := strings.Split(fields[0], ".")
		if len(parts) >= 3 {
			drivers[strings.Join(parts[1:len(parts)-1], ".")] = true
		}
	}
	var args []string
	for driver := range drivers {
		args = append(args,
			"-c", "filter."+driver+".smudge=cat",
			"-c", "filter."+driver+".clean=cat",
			"-c", "filter."+driver+".process=",
			"-c", "filter."+driver+".required=false",
		)
	}
	return args
}

// gitRevertOutput runs a git query and returns stdout with its trailing
// newline removed, including stderr in the error when git fails.
func gitRevertOutput(dir string, env []string, args ...string) (string, error) {
	cmd := gitRevertCommand(dir, env, args...)
	out, err := cmd.Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && len(exitErr.Stderr) > 0 {
			return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return "", err
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

// gitRevertCommand builds a git command for the revert path with hardening
// flags so agent-writable repo config cannot run hooks or fsmonitor during
// cleanup.
func gitRevertCommand(dir string, env []string, args ...string) *exec.Cmd {
	base := []string{
		"--no-optional-locks",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
	}
	cmd := exec.Command("git", append(base, args...)...)
	cmd.Dir = dir
	cmd.Env = env
	return cmd
}

// gitRevertEnv returns the environment without GIT_* variables so an inherited
// GIT_DIR or GIT_WORK_TREE cannot retarget the revert commands at another
// repository.
func gitRevertEnv() []string {
	env := os.Environ()
	out := make([]string, 0, len(env))
	for _, entry := range env {
		if strings.HasPrefix(entry, "GIT_") {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// sameWorktreeRoot reports whether workDir and topLevel name the same
// directory after making both absolute and resolving symlinks.
func sameWorktreeRoot(workDir, topLevel string) bool {
	if wdInfo, err := os.Stat(workDir); err == nil {
		if topInfo, err := os.Stat(topLevel); err == nil && os.SameFile(wdInfo, topInfo) {
			return true
		}
	}
	canon := func(p string) string {
		abs, err := filepath.Abs(p)
		if err != nil {
			return filepath.Clean(p)
		}
		if resolved, err := filepath.EvalSymlinks(abs); err == nil {
			return resolved
		}
		return abs
	}
	return canon(workDir) == canon(topLevel)
}

// piLimitedBuffer accumulates bytes up to a maximum, then silently discards excess.
// Write always reports success so pipe draining is never blocked.
type piLimitedBuffer struct {
	buf      []byte
	max      int
	overflow bool
}

func (lb *piLimitedBuffer) Write(p []byte) (int, error) {
	if lb.overflow {
		return len(p), nil
	}
	remaining := lb.max - len(lb.buf)
	if len(p) > remaining {
		if remaining > 0 {
			lb.buf = append(lb.buf, p[:remaining]...)
		}
		lb.overflow = true
		return len(p), nil
	}
	lb.buf = append(lb.buf, p...)
	return len(p), nil
}

func (lb *piLimitedBuffer) Bytes() []byte { return lb.buf }
func (lb *piLimitedBuffer) Len() int      { return len(lb.buf) }

// classifyPiScanError maps a stdout scanner failure to a runner error.
// Oversized lines are deterministic and must not be retried; other read errors
// stay parse failures.
func classifyPiScanError(err error) error {
	if errors.Is(err, bufio.ErrTooLong) {
		return fmt.Errorf("pi runner: stdout line exceeds scanner buffer: %w", err)
	}
	return &ParseError{Err: fmt.Errorf("pi runner: scan stdout: %w", err)}
}

// newLineScanner creates a bufio.Scanner configured for JSONL parsing.
//
// The token limit is generous on purpose: Pi's agent_end record embeds the full
// message array and a write tool call embeds entire file contents, so a single
// line can reach tens of megabytes on a real coding session. The limit is
// bounded by the 50 MB stdout cap enforced by piLimitedBuffer.
func newLineScanner(r interface{ Read([]byte) (int, error) }) *bufio.Scanner {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 64*1024*1024)
	return scanner
}
