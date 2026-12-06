package secrets

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSecret(t *testing.T, path, value string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
}

// What Git may reference: env: values except the agent's own, file: values only inside secretsDir.
func TestForGitScopesReferencesWrittenInGit(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "secrets")
	envFile := filepath.Join(dir, "agent.env") // inside secretsDir on purpose: still refused
	writeSecret(t, envFile, "GITOPS_TOKEN=git-token\nVAULT_TOKEN=vault-token\n")
	writeSecret(t, filepath.Join(dir, "db", "password"), "pw\n")
	writeSecret(t, filepath.Join(dir, "registry"), "registry-pw")
	writeSecret(t, filepath.Join(base, "outside"), "outside")
	sshKey := filepath.Join(dir, "id_ed25519")
	writeSecret(t, sshKey, "KEY")
	if err := os.Symlink(envFile, filepath.Join(dir, "innocent")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	if err := os.Symlink(filepath.Join(base, "outside"), filepath.Join(dir, "escape")); err != nil {
		t.Fatal(err)
	}

	r := ForGit(dir, envFile, []string{"env:GITOPS_TOKEN", "file:registry", "robot-literal"}, sshKey)
	ctx := context.Background()
	for ref, want := range map[string]string{
		"env:VAULT_TOKEN":  "vault-token",
		"file:db/password": "pw",
		"file:" + filepath.Join(dir, "db", "password"): "pw", // absolute inside secretsDir: still works
	} {
		if got, err := r.Resolve(ctx, ref); err != nil || got != want {
			t.Errorf("%s: got %q, %v; want %q", ref, got, err, want)
		}
	}
	for ref, why := range map[string]string{
		"env:GITOPS_TOKEN":                       "the agent's own reference",
		"file:registry":                          "the agent's own reference",
		"file:agent.env":                         "envFile",
		"file:innocent":                          "a symlink to envFile",
		"file:id_ed25519":                        "a private file",
		"file:escape":                            "a symlink out of secretsDir",
		"file:../outside":                        "a path out of secretsDir",
		"file:" + filepath.Join(base, "outside"): "an absolute path outside secretsDir",
	} {
		if got, err := r.Resolve(ctx, ref); err == nil {
			t.Errorf("%s (%s) resolved to %q", ref, why, got)
		} else if strings.Contains(err.Error(), "git-token") || strings.Contains(err.Error(), "KEY") {
			t.Errorf("%s: the error leaks the value: %v", ref, err)
		}
	}

	if _, err := ForGit("", envFile, nil).Resolve(ctx, "file:"+filepath.Join(dir, "db", "password")); err == nil {
		t.Error("with no secretsDir, Git's file: references must not resolve")
	}
}

// Whole-directory reads for dataFrom follow the same rules.
func TestForGitReadDirStaysInsideSecretsDir(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "secrets")
	writeSecret(t, filepath.Join(dir, "tls", "cert.pem"), "CERT\n")
	writeSecret(t, filepath.Join(dir, "tls", "key.pem"), "KEY")
	writeSecret(t, filepath.Join(base, "elsewhere", "k"), "v")
	r := ForGit(dir, "", nil)
	if all, err := r.ReadDir("tls"); err != nil || len(all) != 2 || all["cert.pem"] != "CERT" {
		t.Fatalf("tls: got %v, %v", all, err)
	}
	for _, d := range []string{filepath.Join(base, "elsewhere"), "../elsewhere"} {
		if all, err := r.ReadDir(d); err == nil {
			t.Errorf("%s is outside secretsDir and was read: %v", d, all)
		}
	}
}
