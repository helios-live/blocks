package server

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// settings is the durable, server-side configuration. It lives in the user
// config dir so it survives app restarts regardless of the random UI port
// (localStorage is origin-scoped and would otherwise be lost every launch).
type settings struct {
	APIKey       string   `json:"api_key,omitempty"`
	ChatModel    string   `json:"chat_model,omitempty"`
	JudgeModel   string   `json:"judge_model,omitempty"`
	Theme        string   `json:"theme,omitempty"`
	Strict       bool     `json:"strict,omitempty"`
	Nitro        bool     `json:"nitro,omitempty"`
	Mode         string   `json:"mode,omitempty"`
	OpenSessions []string `json:"open_sessions,omitempty"`

	Provider         string `json:"provider,omitempty"`
	ClaudeToken      string `json:"claude_token,omitempty"`
	ClaudeChatModel  string `json:"claude_chat_model,omitempty"`
	ClaudeJudgeModel string `json:"claude_judge_model,omitempty"`
}

func settingsPath() (string, error) {
	dir, err := osUserConfigDir()
	if err != nil || dir == "" {
		return "", err
	}
	return filepath.Join(dir, "settings.json"), nil
}

func loadSettings() settings {
	var s settings
	p, err := settingsPath()
	if err != nil {
		return s
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return s
	}
	_ = json.Unmarshal(data, &s)
	return s
}

func saveSettings(s settings) error {
	p, err := settingsPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	// Owner-only: this file holds the API key and the Claude token.
	return os.WriteFile(p, data, 0o600)
}
