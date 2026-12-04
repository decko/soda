package main

import (
	"os"

	"github.com/decko/soda/internal/config"
	"github.com/decko/soda/internal/runner"
)

// buildPiRunnerSettings converts the pi block of soda.yaml into the settings
// the Pi runner and sandbox adapter share, resolving the configured API key
// source (helper or environment variable) exactly once per run.
//
// An empty credential configuration is valid: Pi then resolves credentials
// itself from its agent directory (auth.json), provider environment
// variables, or a previous `pi auth login`.
func buildPiRunnerSettings(cfg *config.Config) (runner.PiSettings, error) {
	return runner.ResolvePiSettings(runner.PiSettingsInput{
		Binary:       cfg.Pi.Binary,
		Provider:     cfg.Pi.Provider,
		Model:        cfg.EffectivePiModel(),
		AgentDir:     cfg.Pi.AgentDir,
		APIKeyHelper: cfg.Pi.APIKeyHelper,
		APIKeyEnv:    cfg.Pi.APIKeyEnv,
		ExtraEnv:     cfg.Pi.Env,
	}, os.Getenv, nil)
}
