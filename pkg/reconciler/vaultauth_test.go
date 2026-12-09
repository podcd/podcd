package reconciler

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/podcd/podcd/pkg/config"
	"github.com/podcd/podcd/pkg/git"
	"github.com/podcd/podcd/pkg/secrets"
)

// vaultConfig is agent.yaml with a vault block logging in through env: references.
func vaultConfig(t *testing.T, server string) config.AgentConfig {
	t.Setenv("PODCD_TEST_ROLE_ID", "rid")
	t.Setenv("PODCD_TEST_SECRET_ID", "sid")
	cfg := config.DefaultAgentConfig()
	cfg.Vault = &config.VaultSpec{Server: server, AppRole: config.VaultAppRole{RoleID: "env:PODCD_TEST_ROLE_ID", SecretID: "env:PODCD_TEST_SECRET_ID"}}
	return cfg
}

// Issue #44: the repository token and SSH key come from the agent's own Vault login. The key is written
// to a private file for the fetch and removed after it.
func TestRepositoryCredentialsComeFromTheAgentsVault(t *testing.T) {
	_, url := newFakeVault(t)
	resolver, err := agentSecrets(vaultConfig(t, url))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	src := &Source{
		Secrets:    resolver,
		TokenRefs:  map[string]string{"infra": "vault:secret/demo/db/password"},
		SSHKeyRefs: map[string]string{"infra": "vault:secret/demo/tls/private_key"},
	}
	repo := git.New("infra", "https://git.example.com/infra.git", "main", "", t.TempDir())

	cleanup, err := src.resolveAuth(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if repo.Auth.Token != "hunter2" {
		t.Errorf("token = %q", repo.Auth.Token)
	}
	key := repo.Auth.SSHKeyPath
	if b, err := os.ReadFile(key); err != nil || string(b) != "KEY\n" {
		t.Errorf("key file: %q, %v", b, err)
	}
	for path, want := range map[string]os.FileMode{key: 0o600, filepath.Dir(key): 0o700} {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: %v; want mode %v", path, err, want)
		}
	}
	cleanup()
	if _, err := os.Stat(filepath.Dir(key)); !os.IsNotExist(err) || repo.Auth.SSHKeyPath != "" {
		t.Errorf("the key outlived the fetch: %v, path %q", err, repo.Auth.SSHKeyPath)
	}
}

// Vault down is like the remote down: keep the commit on disk and report the repository offline.
// Vault refusing, or no checkout to fall back on, still fails.
func TestAnUnreachableVaultKeepsTheCommitOnDisk(t *testing.T) {
	e, _ := newTestEngine(t, newFakeRuntime(), appWithPullSecrets)
	ctx := context.Background()
	_, _, before, _, err := e.source.LoadIndex(ctx)
	if err != nil {
		t.Fatal(err)
	}

	down := httptest.NewServer(nil)
	down.Close()
	e.source.Secrets, err = agentSecrets(vaultConfig(t, down.URL))
	if err != nil {
		t.Fatal(err)
	}
	e.source.TokenRefs = map[string]string{"infra": "vault:secret/demo/db/password"}
	_, _, after, offline, err := e.source.LoadIndex(ctx)
	if err != nil || !slices.Equal(offline, []string{"infra"}) || after["infra"] != before["infra"] {
		t.Fatalf("want the commit on disk, offline: %v %v %v", err, offline, after)
	}

	_, refusing := newFakeVault(t)
	refusingCfg := vaultConfig(t, refusing)
	refusingCfg.Vault.AppRole.SecretID = "env:PODCD_TEST_ROLE_ID" // the wrong secret ID
	e.source.Secrets, _ = agentSecrets(refusingCfg)
	if _, _, _, _, err := e.source.LoadIndex(ctx); err == nil || errors.Is(err, secrets.ErrUnreachable) {
		t.Errorf("a refused login must fail, not fall back: %v", err)
	}

	e.source.Secrets, _ = agentSecrets(vaultConfig(t, down.URL))
	if err := os.RemoveAll(e.source.Repos[0].Dir); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := e.source.LoadIndex(ctx); err == nil || !strings.Contains(err.Error(), "vault unreachable") {
		t.Errorf("with nothing on disk, want the Vault error, got %v", err)
	}
}

// Git cannot use the agent's Vault, nor the reference that holds its SSH key.
func TestGitCannotUseTheAgentsVaultOrSSHKey(t *testing.T) {
	_, url := newFakeVault(t)
	cfg := vaultConfig(t, url)
	cfg.Repository.Auth = &config.RepoAuth{SSHKey: "env:PODCD_TEST_GIT_KEY"}
	t.Setenv("PODCD_TEST_GIT_KEY", "KEY")
	r := gitSecrets(cfg, nil)
	for _, ref := range []string{"env:PODCD_TEST_GIT_KEY", "vault:secret/demo/db/password"} {
		if v, err := r.Resolve(context.Background(), ref); err == nil {
			t.Errorf("Git resolved %s to %q", ref, v)
		}
	}
}
