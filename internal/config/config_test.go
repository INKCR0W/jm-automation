package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const enabledAccount = "accounts:\n  - username: tester\n    password: secret-value\n    enabled: true\n"

func TestLoadWarnsAboutLikelyMistakes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		want    []string
	}{
		{name: "valid config", content: enabledAccount + "scheduler:\n  random_delay: 0\n"},
		{name: "empty file", want: []string{"没有启用的账号"}},
		{name: "misspelled accounts", content: strings.Replace(enabledAccount, "accounts", "account", 1), want: []string{"第 1 行的字段 account ", "没有启用的账号"}},
		{name: "misspelled nested field", content: enabledAccount + "scheduler:\n  random-delay: 0\n", want: []string{"第 6 行的字段 random-delay "}},
		{name: "missing space after colon", content: "accounts:\n  - {username: tester, password:secret-value, enabled: true}\n", want: []string{"第 2 行的账号里有无法识别的字段"}},
		{name: "unquoted comma in password", content: "accounts:\n  - {username: tester, password: ab,secret-value, enabled: true}\n", want: []string{"第 2 行的账号里有无法识别的字段"}},
		{name: "missing colon", content: "accounts:\n  - {username: tester, password secret-value, enabled: true}\n", want: []string{"第 2 行的账号里有无法识别的字段"}},
		{name: "disabled account", content: strings.Replace(enabledAccount, "true", "false", 1), want: []string{"没有启用的账号"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, warnings, err := Load(writeConfig(t, tc.content))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Server.Timeout != 30 || cfg.Scheduler.RandomDelay == nil {
				t.Errorf("defaults were not applied: %+v", cfg)
			}
			if len(warnings) != len(tc.want) {
				t.Fatalf("warnings = %q, want %q", warnings, tc.want)
			}
			for i, want := range tc.want {
				if !strings.Contains(warnings[i], want) || strings.Contains(warnings[i], "secret-value") {
					t.Errorf("warning = %q, want it to contain %q and no account data", warnings[i], want)
				}
			}
		})
	}
}

func TestExampleConfigHasNoWarnings(t *testing.T) {
	_, warnings, err := Load(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil || len(warnings) != 0 {
		t.Fatalf("Load(config.example.yaml) = %q, %v, want no warnings", warnings, err)
	}
}

func TestLoadRejectsInvalidConfig(t *testing.T) {
	for name, content := range map[string]string{
		"negative timeout": enabledAccount + "server:\n  timeout: -5\n",
		"wrong type":       "accounts: tester\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := Load(writeConfig(t, content)); err == nil {
				t.Fatal("Load accepted an invalid config")
			}
		})
	}
}

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
