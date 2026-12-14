package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// PiDefaultAgentDir returns Pi's default per-user agent directory.
func PiDefaultAgentDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".pi", "agent"), nil
}

// PiAuthFilePath returns the path to Pi's credential store for agentDir, or
// for Pi's default agent directory when agentDir is empty.
func PiAuthFilePath(agentDir string) (string, error) {
	if agentDir == "" {
		dir, err := PiDefaultAgentDir()
		if err != nil {
			return "", err
		}
		agentDir = dir
	}
	return filepath.Join(agentDir, "auth.json"), nil
}

// PiStoredCredential reports the credential Pi has saved for provider in
// <agentDir>/auth.json ("api_key" or "oauth"), along with the file path.
// It returns an empty type when no entry exists for the provider.
//
// This is advisory diagnostics for validate/doctor: a missing, unreadable, or
// malformed auth.json is treated as "no saved credential" rather than an error,
// because soda can run without one. Returned credential types are never
// read beyond the entry's "type" field.
func PiStoredCredential(agentDir, provider string) (credType, path string) {
	if provider == "" {
		return "", ""
	}
	path, err := PiAuthFilePath(agentDir)
	if err != nil {
		return "", ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", path
	}
	var store map[string]struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &store); err != nil {
		return "", path
	}
	entry, ok := store[provider]
	if !ok {
		return "", path
	}
	credType = strings.TrimSpace(entry.Type)
	if credType == "" {
		credType = "credential"
	}
	return credType, path
}
