package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadResolvesDataDirFromWorkingDirectory(t *testing.T) {
	tempDir := t.TempDir()
	configDir := filepath.Join(tempDir, "cfg")
	workDir := filepath.Join(tempDir, "bin")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(configDir): %v", err)
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(workDir): %v", err)
	}

	configPath := filepath.Join(configDir, "config.yml")
	configText := []byte("data_dir: ./data\ntelegram:\n  bot_token: token\n  allowed_chat_ids:\n    - 1\nupstreams:\n  - name: Test\n    enabled: true\n    telegram:\n      chat_id: 1\n      notify_new_mail: true\n    imap:\n      enabled: true\n      host: imap.example.com\n      user: user\n      pass: pass\n    smtp:\n      enabled: false\n")
	if err := os.WriteFile(configPath, configText, 0o644); err != nil {
		t.Fatalf("WriteFile(configPath): %v", err)
	}

	originalWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd(): %v", err)
	}
	defer func() {
		if chdirErr := os.Chdir(originalWD); chdirErr != nil {
			t.Fatalf("restore working directory: %v", chdirErr)
		}
	}()
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("Chdir(workDir): %v", err)
	}

	cfg, err := Load(configPath)
	if err != nil {
		t.Fatalf("Load(): %v", err)
	}

	want := filepath.Join(workDir, "data")
	if cfg.DataDir != want {
		t.Fatalf("DataDir = %q, want %q", cfg.DataDir, want)
	}
}
