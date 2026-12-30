/* Copyright (c) 2026. MIT License - see LICENSE file for details. */

package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

const testCurrentCtxName = "ctx"

func TestNewRootCmd_Subcommands(t *testing.T) {
	cmd := newRootCmd()

	subNames := make(map[string]bool)
	for _, sub := range cmd.Commands() {
		subNames[sub.Name()] = true
	}

	for _, want := range []string{"dashboard", "run", "config", "agent", "task", "audit", "status"} {
		if !subNames[want] {
			t.Errorf("missing subcommand %q", want)
		}
	}
}

func TestUnknownSubcommandFails(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{args: []string{"task", "creat", "write docs"}, want: "unknown command \"creat\" for \"orka task\"\n\nDid you mean this?\n\tcreate"},
		{args: []string{"memory", "proposal", "xyz"}, want: "unknown command \"xyz\" for \"orka memory proposal\""},
		{args: []string{"completion", "zhs"}, want: "unknown command \"zhs\" for \"orka completion\""},
	} {
		root := newRootCmd()
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		root.SetArgs(tc.args)
		if err := root.Execute(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%v: error = %v, want %q", tc.args, err, tc.want)
		}
	}

	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"task"})
	if err := root.Execute(); err != nil {
		t.Fatalf("orka task: %v", err)
	}
	if !strings.Contains(out.String(), "Usage:\n  orka task [command]\n") {
		t.Fatalf("orka task printed %q, want its help", out.String())
	}
}

func TestNewRootCmd_PersistentFlags(t *testing.T) {
	cmd := newRootCmd()

	for _, flag := range []string{"server", "token", "namespace", "kubeconfig"} {
		if cmd.PersistentFlags().Lookup(flag) == nil {
			t.Errorf("missing persistent flag %q", flag)
		}
	}

	if f := cmd.PersistentFlags().Lookup("server"); f != nil && f.Shorthand != "s" {
		t.Errorf("server shorthand = %q, want %q", f.Shorthand, "s")
	}
	if f := cmd.PersistentFlags().Lookup("token"); f != nil && f.Shorthand != "t" {
		t.Errorf("token shorthand = %q, want %q", f.Shorthand, "t")
	}
	if f := cmd.PersistentFlags().Lookup("namespace"); f != nil && f.Shorthand != "n" {
		t.Errorf("namespace shorthand = %q, want %q", f.Shorthand, "n")
	}
}

func writeKubeconfig(t *testing.T, dir string, config *clientcmdapi.Config) string {
	t.Helper()
	path := filepath.Join(dir, "kubeconfig")
	if err := clientcmd.WriteToFile(*config, path); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	return path
}

func kubeconfigNamespace(path string) string { return currentKubeconfigContext(path).namespace }

func extractToken(path string) (string, error) { return currentKubeconfigContext(path).token() }

func kubeconfigIdentity(path string) string { return currentKubeconfigContext(path).identity }

func TestKubeconfigNamespace_WithNamespace(t *testing.T) {
	dir := t.TempDir()

	config := clientcmdapi.NewConfig()
	config.CurrentContext = "test-ctx"
	config.Contexts["test-ctx"] = &clientcmdapi.Context{
		Cluster:   "test-cluster",
		AuthInfo:  "test-user",
		Namespace: "my-ns",
	}
	config.Clusters["test-cluster"] = &clientcmdapi.Cluster{
		Server: "https://k8s.example.com",
	}
	config.AuthInfos["test-user"] = &clientcmdapi.AuthInfo{
		Token: "my-secret-token",
	}

	path := writeKubeconfig(t, dir, config)

	if ns := kubeconfigNamespace(path); ns != "my-ns" {
		t.Errorf("namespace = %q, want %q", ns, "my-ns")
	}
}

func TestKubeconfigNamespace_NoNamespace(t *testing.T) {
	dir := t.TempDir()

	config := clientcmdapi.NewConfig()
	config.CurrentContext = "test-ctx"
	config.Contexts["test-ctx"] = &clientcmdapi.Context{
		Cluster:  "test-cluster",
		AuthInfo: "test-user",
	}
	config.Clusters["test-cluster"] = &clientcmdapi.Cluster{
		Server: "https://k8s.example.com",
	}
	config.AuthInfos["test-user"] = &clientcmdapi.AuthInfo{
		Token: "tok123",
	}

	path := writeKubeconfig(t, dir, config)

	if ns := kubeconfigNamespace(path); ns != "" {
		t.Errorf("namespace = %q, want empty", ns)
	}
}

func TestKubeconfigNamespace_BadPath(t *testing.T) {
	if ns := kubeconfigNamespace("/nonexistent/kubeconfig"); ns != "" {
		t.Errorf("namespace = %q, want empty for bad path", ns)
	}
}

func TestKubeconfigNamespace_MissingContext(t *testing.T) {
	dir := t.TempDir()

	config := clientcmdapi.NewConfig()
	config.CurrentContext = "missing-context"

	path := writeKubeconfig(t, dir, config)

	if ns := kubeconfigNamespace(path); ns != "" {
		t.Errorf("namespace = %q, want empty for missing context", ns)
	}
}

func TestExtractToken_WithDirectToken(t *testing.T) {
	dir := t.TempDir()

	config := clientcmdapi.NewConfig()
	config.CurrentContext = testCurrentCtxName
	config.Contexts["ctx"] = &clientcmdapi.Context{
		Cluster:  "c",
		AuthInfo: "u",
	}
	config.Clusters["c"] = &clientcmdapi.Cluster{Server: "https://localhost"}
	config.AuthInfos["u"] = &clientcmdapi.AuthInfo{Token: "direct-token"}

	path := writeKubeconfig(t, dir, config)

	tok, err := extractToken(path)
	if err != nil {
		t.Fatalf("extractToken error: %v", err)
	}
	if tok != "direct-token" {
		t.Errorf("token = %q, want %q", tok, "direct-token")
	}
}

func TestExtractToken_WithTokenFile(t *testing.T) {
	dir := t.TempDir()

	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("file-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	config := clientcmdapi.NewConfig()
	config.CurrentContext = testCurrentCtxName
	config.Contexts["ctx"] = &clientcmdapi.Context{
		Cluster:  "c",
		AuthInfo: "u",
	}
	config.Clusters["c"] = &clientcmdapi.Cluster{Server: "https://localhost"}
	config.AuthInfos["u"] = &clientcmdapi.AuthInfo{TokenFile: tokenFile}

	path := writeKubeconfig(t, dir, config)

	tok, err := extractToken(path)
	if err != nil {
		t.Fatalf("extractToken error: %v", err)
	}
	if tok != "file-token" {
		t.Errorf("token = %q, want %q", tok, "file-token")
	}
}

func TestExtractToken_NoToken(t *testing.T) {
	dir := t.TempDir()

	config := clientcmdapi.NewConfig()
	config.CurrentContext = testCurrentCtxName
	config.Contexts["ctx"] = &clientcmdapi.Context{
		Cluster:  "c",
		AuthInfo: "u",
	}
	config.Clusters["c"] = &clientcmdapi.Cluster{Server: "https://localhost"}
	config.AuthInfos["u"] = &clientcmdapi.AuthInfo{}

	path := writeKubeconfig(t, dir, config)

	_, err := extractToken(path)
	if err == nil {
		t.Error("expected error when no token source is available")
	}
}

func TestExtractToken_NoCurrentContext(t *testing.T) {
	dir := t.TempDir()

	config := clientcmdapi.NewConfig()

	path := writeKubeconfig(t, dir, config)

	_, err := extractToken(path)
	if err == nil {
		t.Error("expected error for no current context")
	}
}

func TestExtractToken_MissingUser(t *testing.T) {
	dir := t.TempDir()

	config := clientcmdapi.NewConfig()
	config.CurrentContext = testCurrentCtxName
	config.Contexts["ctx"] = &clientcmdapi.Context{
		Cluster:  "c",
		AuthInfo: "nonexistent-user",
	}
	config.Clusters["c"] = &clientcmdapi.Cluster{Server: "https://localhost"}

	path := writeKubeconfig(t, dir, config)

	_, err := extractToken(path)
	if err == nil {
		t.Error("expected error for missing user")
	}
}

func TestExtractToken_BadTokenFile(t *testing.T) {
	dir := t.TempDir()

	config := clientcmdapi.NewConfig()
	config.CurrentContext = testCurrentCtxName
	config.Contexts["ctx"] = &clientcmdapi.Context{
		Cluster:  "c",
		AuthInfo: "u",
	}
	config.Clusters["c"] = &clientcmdapi.Cluster{Server: "https://localhost"}
	config.AuthInfos["u"] = &clientcmdapi.AuthInfo{TokenFile: "/nonexistent/token"}

	path := writeKubeconfig(t, dir, config)

	_, err := extractToken(path)
	if err == nil {
		t.Error("expected error for bad token file")
	}
}

func TestExtractToken_MissingContext(t *testing.T) {
	dir := t.TempDir()

	config := clientcmdapi.NewConfig()
	config.CurrentContext = "missing"

	path := writeKubeconfig(t, dir, config)

	_, err := extractToken(path)
	if err == nil {
		t.Error("expected error for missing context")
	}
}

func TestDefaultServer(t *testing.T) {
	if defaultServer != "http://localhost:8080" {
		t.Errorf("defaultServer = %q, want %q", defaultServer, "http://localhost:8080")
	}
}
