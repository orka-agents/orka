/* Copyright (c) 2026. MIT License - see LICENSE file for details. */

package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

const configTestNamespace = "orka-system"

func TestNewConfigCmd(t *testing.T) {
	cmd := newConfigCmd()

	if cmd.Use != "config" {
		t.Errorf("Use = %q, want %q", cmd.Use, "config")
	}

	subNames := make(map[string]bool)
	for _, sub := range cmd.Commands() {
		subNames[sub.Use] = true
	}
	for _, want := range []string{"set-server <url>", "set-token [token]", "set-namespace <namespace>", "view"} {
		if !subNames[want] {
			t.Errorf("missing subcommand %q", want)
		}
	}
}

func TestConfigSetServerCmd(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	cmd := newConfigSetServerCmd()
	cmd.SetArgs([]string{"http://my-server.local:8080"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error: %v", err)
	}

	cfg := mustLoadConfig(t)
	if cfg.Server != "http://my-server.local:8080" {
		t.Errorf("Server = %q, want %q", cfg.Server, "http://my-server.local:8080")
	}
}

func TestConfigSetServerCmdNoArgs(t *testing.T) {
	cmd := newConfigSetServerCmd()
	cmd.SetArgs([]string{})
	if err := cmd.Execute(); err == nil {
		t.Error("expected error with no args")
	}
}

func TestConfigSetTokenCmd(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	cmd := newConfigSetTokenCmd()
	cmd.SetArgs([]string{"opaque-value-123"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error: %v", err)
	}

	cfg := mustLoadConfig(t)
	if cfg.Token != "opaque-value-123" {
		t.Errorf("Token = %q, want %q", cfg.Token, "opaque-value-123")
	}
}

func TestConfigSetTokenCmdNoArgs(t *testing.T) {
	cmd := newConfigSetTokenCmd()
	cmd.SetArgs([]string{})
	if err := cmd.Execute(); err == nil {
		t.Error("expected error with no args")
	}
}

func TestConfigSetTokenCmdFromFile(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	tokenPath := tmp + "/token.txt"
	if err := os.WriteFile(tokenPath, []byte("file-value-123\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}

	cmd := newConfigSetTokenCmd()
	cmd.SetArgs([]string{"--file", tokenPath})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error: %v", err)
	}

	cfg := mustLoadConfig(t)
	if cfg.Token != "file-value-123" {
		t.Errorf("Token = %q, want %q", cfg.Token, "file-value-123")
	}
}

func TestConfigSetTokenCmdFromStdin(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	cmd := newConfigSetTokenCmd()
	cmd.SetIn(strings.NewReader("stdin-value-123\n"))
	cmd.SetArgs([]string{"--file", "-"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error: %v", err)
	}

	cfg := mustLoadConfig(t)
	if cfg.Token != "stdin-value-123" {
		t.Errorf("Token = %q, want %q", cfg.Token, "stdin-value-123")
	}
}

func TestConfigSetTokenCmdRejectsArgWithFile(t *testing.T) {
	cmd := newConfigSetTokenCmd()
	cmd.SetArgs([]string{"arg-value-123", "--file", "token.txt"})
	if err := cmd.Execute(); err == nil {
		t.Error("expected error when token arg and --file are both provided")
	}
}

func TestConfigSetNamespaceCmd(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	cmd := newConfigSetNamespaceCmd()
	cmd.SetArgs([]string{configTestNamespace})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error: %v", err)
	}

	cfg := mustLoadConfig(t)
	if cfg.Namespace != configTestNamespace {
		t.Errorf("Namespace = %q, want %q", cfg.Namespace, configTestNamespace)
	}
}

func TestConfigViewCmd(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	cfg := orkaConfig{
		Server:    "http://test:8080",
		Token:     "abcdef12345",
		Namespace: "test-ns",
	}
	if err := saveConfig(cfg); err != nil {
		t.Fatalf("saveConfig() error: %v", err)
	}

	cmd := newConfigViewCmd()
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error: %v", err)
	}
}

func TestConfigViewCmdEmptyConfig(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	cmd := newConfigViewCmd()
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error: %v", err)
	}
}

func TestConfigSetServerPreservesToken(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)

	tokenCmd := newConfigSetTokenCmd()
	tokenCmd.SetArgs([]string{"opaque-value-456"})
	if err := tokenCmd.Execute(); err != nil {
		t.Fatalf("set-token error: %v", err)
	}

	serverCmd := newConfigSetServerCmd()
	serverCmd.SetArgs([]string{"http://srv:8080"})
	if err := serverCmd.Execute(); err != nil {
		t.Fatalf("set-server error: %v", err)
	}

	cfg := mustLoadConfig(t)
	if cfg.Token != "opaque-value-456" {
		t.Errorf("Token = %q, want %q (should be preserved)", cfg.Token, "opaque-value-456")
	}
	if cfg.Server != "http://srv:8080" {
		t.Errorf("Server = %q, want %q", cfg.Server, "http://srv:8080")
	}
}

func writeTestConfig(t *testing.T, content string) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	path := configPath()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func TestInvalidConfigStopsCommandsAndKeepsTheFile(t *testing.T) {
	const savedToken = "saved-value-123"
	contents := map[string]struct {
		content string
		line    string
	}{
		"syntax error": {
			content: "server: https://orka.example\ntoken: " + savedToken + "\nnamespace team-a\noidcRefreshToken: " + savedToken + "\n",
			line:    "near line",
		},
		"wrong type":     {content: "server: https://orka.example\ntoken: [" + savedToken + "]\n", line: "near line 2"},
		"invalid time":   {content: "server: https://orka.example\ntokenExpiresAt: " + savedToken + "\n"},
		"unknown anchor": {content: "server: https://orka.example\ntoken: *" + savedToken + "\n"},
	}
	commands := map[string][]string{
		"set-server":    {"config", "set-server", "https://other.example"},
		"set-namespace": {"config", "set-namespace", "team-b"},
		"set-token":     {"config", "set-token", "new-value"},
		"view":          {"config", "view"},
		"login":         {"login", "--server", "https://other.example"},
		"auth login":    {"auth", "login", "--server", "https://other.example"},
		"auth token":    {"auth", "token", "--server", "https://other.example"},
		"logout":        {"logout"},
		"dashboard":     {"dashboard", "--no-open"},
		"teammate":      {"teammate", "status", "helper"},
	}
	for contentName, tc := range contents {
		for commandName, args := range commands {
			t.Run(contentName+"/"+commandName, func(t *testing.T) {
				path := writeTestConfig(t, tc.content)
				cmd := newRootCmd()
				cmd.SetArgs(args)
				output, err := captureOutput(t, cmd.Execute)
				require.ErrorContains(t, err, path)
				require.ErrorContains(t, err, tc.line)
				require.ErrorContains(t, err, "rename it to start with an empty config")
				require.NotContains(t, err.Error()+output, savedToken[:8])
				kept, readErr := os.ReadFile(path)
				require.NoError(t, readErr)
				require.Equal(t, tc.content, string(kept))
			})
		}
	}
}

func TestConfigCommandsWorkAfterRenamingAnInvalidConfig(t *testing.T) {
	path := writeTestConfig(t, "server https://orka.example\ntoken: a\n")
	require.NoError(t, os.Rename(path, path+".old"))
	cmd := newConfigSetServerCmd()
	cmd.SetArgs([]string{"https://other.example"})
	_, err := captureOutput(t, cmd.Execute)
	require.NoError(t, err)
	require.Equal(t, orkaConfig{Server: "https://other.example"}, mustLoadConfig(t))
}

func TestUnreadableConfigIsNotReplaced(t *testing.T) {
	path := configPathAsDirectory(t)
	require.Error(t, updateConfig(func(cfg *orkaConfig) error {
		cfg.Namespace = "team-b"
		return nil
	}))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, info.IsDir())
	_, err = loadConfig()
	require.ErrorContains(t, err, "read the Orka config")
}

func configPathAsDirectory(t *testing.T) string {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	path := configPath()
	require.NoError(t, os.MkdirAll(path, 0o700))
	return path
}

func TestConfiguredServerDropsTrailingSlashes(t *testing.T) {
	for name, tc := range map[string]struct{ flag, env, config string }{
		"flag":   {flag: "https://orka.example/ ", env: "https://env.example", config: "https://config.example"},
		"env":    {env: "https://orka.example//", config: "https://config.example"},
		"config": {config: " https://orka.example/"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(envServer, tc.env)
			cmd := newRootCmd()
			require.NoError(t, cmd.ParseFlags([]string{"--server", tc.flag}))
			require.Equal(t, "https://orka.example", configuredServer(cmd, orkaConfig{Server: tc.config}))
		})
	}
}

func TestSlashOnlyServerIsRefused(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer server.Close()
	for name, tc := range map[string]struct{ flag, env string }{
		"flag": {flag: "/", env: server.URL},
		"env":  {env: "//"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			require.NoError(t, saveConfig(orkaConfig{Server: server.URL}))
			t.Setenv(envServer, tc.env)
			cmd := newRootCmd()
			cmd.SetArgs([]string{"agent", "list", "--token", "example", "--server", tc.flag})
			_, err := captureOutput(t, cmd.Execute)
			require.Error(t, err)
			require.Zero(t, requests.Load())
		})
	}
}

func TestTrailingSlashServerSendsCleanRequestPaths(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	paths := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths <- r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer server.Close()
	for _, args := range [][]string{
		{"config", "set-server", server.URL + "/"},
		{"agent", "list", "--token", "example"},
	} {
		cmd := newRootCmd()
		cmd.SetArgs(args)
		_, err := captureOutput(t, cmd.Execute)
		require.NoError(t, err)
	}
	require.Equal(t, "/api/v1/agents", <-paths)
}
