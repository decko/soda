package runner

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"
)

// TestPiRunnerIntegration exercises the real Pi CLI end to end: argument
// construction, provider/model selection, credential delivery, JSON streaming,
// structured-output extraction, and schema validation.
//
// It is opt-in because it needs a working Pi installation and provider
// credentials. Run it with:
//
//	SODA_PI_BIN=pi \
//	SODA_PI_PROVIDER=anthropic \
//	SODA_PI_MODEL=claude-sonnet-4-6 \
//	SODA_PI_API_KEY_ENV=ANTHROPIC_API_KEY \
//	go test ./internal/runner -run TestPiRunnerIntegration -v
//
// Optional: SODA_PI_AGENT_DIR points Pi at a non-default agent directory, and
// SODA_PI_WORKDIR reuses a fixed working directory instead of a temp dir.
func TestPiRunnerIntegration(t *testing.T) {
	bin := os.Getenv("SODA_PI_BIN")
	if bin == "" {
		t.Skip("set SODA_PI_BIN to run the Pi integration test")
	}
	provider := os.Getenv("SODA_PI_PROVIDER")
	model := os.Getenv("SODA_PI_MODEL")
	if model == "" {
		t.Skip("set SODA_PI_MODEL to run the Pi integration test")
	}

	workDir := os.Getenv("SODA_PI_WORKDIR")
	if workDir == "" {
		workDir = t.TempDir()
	}

	settings, err := ResolvePiSettings(PiSettingsInput{
		Binary:       bin,
		Provider:     provider,
		Model:        model,
		AgentDir:     os.Getenv("SODA_PI_AGENT_DIR"),
		APIKeyEnv:    os.Getenv("SODA_PI_API_KEY_ENV"),
		APIKeyHelper: os.Getenv("SODA_PI_API_KEY_HELPER"),
	}, os.Getenv, nil)
	if err != nil {
		t.Fatalf("ResolvePiSettings: %v", err)
	}

	piRunner, err := NewPiRunner(settings)
	if err != nil {
		t.Fatalf("NewPiRunner: %v", err)
	}

	schema := `{"type":"object","required":["answer"]}`
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	var streamed int
	result, err := piRunner.Run(ctx, RunOpts{
		Phase:        "integration",
		SystemPrompt: "You are a test harness. Reply with a single JSON object and nothing else.",
		UserPrompt:   `Reply with exactly {"answer":"42"}.`,
		OutputSchema: schema,
		AllowedTools: []string{"Read"},
		WorkDir:      workDir,
		Model:        model,
		Timeout:      2 * time.Minute,
		OnChunk: func(string) {
			streamed++
		},
	})
	if err != nil {
		t.Fatalf("Pi run failed: %v", err)
	}

	var output struct {
		Answer string `json:"answer"`
	}
	if err := json.Unmarshal(result.Output, &output); err != nil {
		t.Fatalf("structured output is not the expected JSON: %v (raw=%q)", err, string(result.Output))
	}
	if output.Answer != "42" {
		t.Errorf("answer = %q, want 42", output.Answer)
	}
	t.Logf("cost=$%.6f tokens_in=%d tokens_out=%d turns=%d chunks=%d", result.CostUSD, result.TokensIn, result.TokensOut, result.Turns, streamed)
}
