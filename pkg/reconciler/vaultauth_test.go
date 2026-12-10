package reconciler

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	neturl "net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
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
	cfg.Vault = &config.VaultSpec{Server: server, AppRole: config.VaultAppRole{RoleID: "env:PODCD_TEST_ROLE_ID", SecretID: "env:PODCD_TEST_SECRET_ID"}} //nolint:gosec // secret references, not credentials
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
	var logs bytes.Buffer
	e.source.Log = slog.New(slog.NewTextHandler(&logs, nil))
	_, _, after, offline, err := e.source.LoadIndex(ctx)
	if err != nil || !slices.Equal(offline, []string{"infra"}) || after["infra"] != before["infra"] {
		t.Fatalf("want the commit on disk, offline: %v %v %v", err, offline, after)
	}
	if !strings.Contains(logs.String(), `msg="vault unreachable for the git credentials`) || strings.Contains(logs.String(), "git remote unreachable") {
		t.Errorf("a Vault outage must not read as an unreachable git remote:\n%s", logs.String())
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

// Git cannot use the agent's Vault, its AppRole login, nor the reference that holds its SSH key.
// The same IDs under a second name in agent.env are the admin's opt-in to share the AppRole.
func TestGitCannotUseTheAgentsVaultOrSSHKey(t *testing.T) {
	_, url := newFakeVault(t)
	cfg := vaultConfig(t, url)
	cfg.Repository.Auth = &config.RepoAuth{SSHKey: "env:PODCD_TEST_GIT_KEY"}
	t.Setenv("PODCD_TEST_GIT_KEY", "KEY")
	r := gitSecrets(cfg, nil)
	for _, ref := range []string{"env:PODCD_TEST_GIT_KEY", "vault:secret/demo/db/password", "env:PODCD_TEST_ROLE_ID", "env:PODCD_TEST_SECRET_ID"} {
		if v, err := r.Resolve(context.Background(), ref); err == nil {
			t.Errorf("Git resolved %s to %q", ref, v)
		}
	}
	t.Setenv("PODCD_TEST_SHARED_ROLE_ID", "rid")
	if v, err := r.Resolve(context.Background(), "env:PODCD_TEST_SHARED_ROLE_ID"); err != nil || v != "rid" {
		t.Errorf("the admin's second name for the role ID: %q, %v", v, err)
	}
}

// auth.sshKey in agent.yaml reaches the fetch, and the key is gone once LoadIndex returns.
func TestAnSSHKeyFromAgentYAMLLastsOnlyForTheFetch(t *testing.T) {
	cfg := config.DefaultAgentConfig()
	cfg.Host = "h"
	cfg.StateDir = t.TempDir()
	cfg.Repository = config.RepositorySpec{Name: "infra", URL: "git@git.example.com:acme/infra.git", Revision: "main",
		Auth: &config.RepoAuth{SSHKey: "env:PODCD_TEST_GIT_KEY"}}
	wired, err := NewEngine(cfg, nil)
	if err != nil || wired.source.SSHKeyRefs["infra"] != "env:PODCD_TEST_GIT_KEY" {
		t.Fatalf("agent.yaml's sshKey did not reach the source: %v %v", err, wired.source.SSHKeyRefs)
	}

	e, _ := newTestEngine(t, newFakeRuntime(), appWithPullSecrets)
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	t.Setenv("PODCD_TEST_GIT_KEY", "KEY")
	e.source.SSHKeyRefs = map[string]string{"infra": "env:PODCD_TEST_GIT_KEY"}
	if _, _, _, _, err := e.source.LoadIndex(context.Background()); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(runtimeDir); len(left) != 0 || e.source.Repos[0].Auth.SSHKeyPath != "" {
		t.Errorf("the key outlived the fetch: %v %q", left, e.source.Repos[0].Auth.SSHKeyPath)
	}
}

// A Vault answering 5xx sends the repository offline; once it answers again the repository is back.
func TestARepositoryReturnsFromAVaultOutage(t *testing.T) {
	_, upstream := newFakeVault(t)
	var failing atomic.Bool
	target, _ := neturl.Parse(upstream)
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failing.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	defer srv.Close()

	e, _ := newTestEngine(t, newFakeRuntime(), appWithPullSecrets)
	e.source.TokenRefs = map[string]string{"infra": "vault:secret/demo/db/password"}
	ctx := context.Background()
	for i, down := range []bool{false, true, false} {
		failing.Store(down)
		e.source.Secrets, _ = agentSecrets(vaultConfig(t, srv.URL)) // fresh: no cached read hides the outage
		_, _, _, offline, err := e.source.LoadIndex(ctx)
		if err != nil || (len(offline) == 1) != down {
			t.Fatalf("pass %d (vault down %v): offline %v, %v", i, down, offline, err)
		}
	}
}

// Registry credentials from Vault: while Vault is down the agent keeps the login it already made; with
// no earlier login there is nothing to keep, and the pass fails.
func TestRegistryCredentialsFromVaultSurviveAnOutage(t *testing.T) {
	_, url := newFakeVault(t)
	down := httptest.NewServer(nil)
	down.Close()
	ctx := context.Background()

	rt := newFakeRuntime()
	e, _ := newTestEngine(t, rt, appWithPullSecrets)
	e.cfg.Registries = []config.RegistryAuth{{Server: "registry.example.com", Username: "robot", Password: "vault:secret/demo/db/password"}}
	e.source.Secrets, _ = agentSecrets(vaultConfig(t, url))
	if _, err := e.Reconcile(ctx, Options{}); err != nil || strings.Join(rt.logins, ",") != "registry.example.com robot hunter2" {
		t.Fatalf("first login: %v %q", err, rt.logins)
	}
	e.source.Secrets, _ = agentSecrets(vaultConfig(t, down.URL))
	if _, err := e.Reconcile(ctx, Options{}); err != nil || len(rt.logins) != 1 {
		t.Fatalf("Vault down must keep the login: %v %q", err, rt.logins)
	}

	fresh, _ := newTestEngine(t, newFakeRuntime(), appWithPullSecrets)
	fresh.cfg.Registries = e.cfg.Registries
	fresh.source.Secrets = e.source.Secrets
	if _, err := fresh.Reconcile(ctx, Options{}); err == nil || !strings.Contains(err.Error(), "registry registry.example.com password") {
		t.Errorf("no earlier login: want the password error, got %v", err)
	}
}

// agent.yaml's vault namespace goes with every request: the AppRole login and the reads.
func TestTheAgentsVaultNamespaceIsSent(t *testing.T) {
	_, url := newFakeVault(t)
	target, err := neturl.Parse(url)
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	proxy := httputil.NewSingleHostReverseProxy(target)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("X-Vault-Namespace"))
		proxy.ServeHTTP(w, r)
	}))
	defer srv.Close()

	cfg := vaultConfig(t, srv.URL)
	cfg.Vault.Namespace = "team-a"
	resolver, err := agentSecrets(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.Resolve(context.Background(), "vault:secret/demo/db/password"); err != nil {
		t.Fatal(err)
	}
	if len(seen) < 2 || slices.ContainsFunc(seen, func(ns string) bool { return ns != "team-a" }) {
		t.Errorf("namespaces sent = %q; want team-a on the login and the read", seen)
	}
}

// Closing the engine revokes the agent's own AppRole login from agent.yaml, not only the SecretStores'.
func TestClosingTheEngineRevokesTheAgentsOwnLogin(t *testing.T) {
	f, url := newFakeVault(t)
	resolver, err := agentSecrets(vaultConfig(t, url))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.Resolve(context.Background(), "vault:secret/demo/db/password"); err != nil {
		t.Fatal(err)
	}
	ix := indexFrom(t, strings.ReplaceAll(vaultRepoTemplate, "SERVER", url))
	stores := newStoreCache()
	store, err := stores.fetcher("by-approle", ix.SecretStores["by-approle"].Spec.Provider, resolverWith(t, "VAULT_ROLE_ID=rid\nVAULT_SECRET_ID=sid\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.fetchAll(context.Background(), "secret/demo/tls"); err != nil {
		t.Fatal(err)
	}
	if got := f.logins.Load(); got != 2 {
		t.Fatalf("want the agent's and the store's login, got %d logins", got)
	}
	(&Engine{source: &Source{Secrets: resolver}, stores: stores}).Close()
	if got := f.revokes.Load(); got != 2 {
		t.Errorf("want both logins revoked, got %d", got)
	}
}

// A login that cannot be revoked is logged, the agent's own and a SecretStore's.
func TestAFailedRevokeIsLogged(t *testing.T) {
	f, url := newFakeVault(t)
	resolver, err := agentSecrets(vaultConfig(t, url))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.Resolve(context.Background(), "vault:secret/demo/db/password"); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	ix := indexFrom(t, strings.ReplaceAll(vaultRepoTemplate, "SERVER", url))
	stores := newStoreCache()
	stores.log = log
	store, err := stores.fetcher("by-approle", ix.SecretStores["by-approle"].Spec.Provider, resolverWith(t, "VAULT_ROLE_ID=rid\nVAULT_SECRET_ID=sid\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.fetchAll(context.Background(), "secret/demo/tls"); err != nil {
		t.Fatal(err)
	}
	f.revokeDown.Store(true)
	(&Engine{source: &Source{Secrets: resolver}, stores: stores, log: log}).Close()
	for _, whose := range []string{"agent.yaml", "a SecretStore"} {
		if !strings.Contains(logs.String(), "could not revoke the Vault login of "+whose) {
			t.Errorf("want the failed revoke of %s logged:\n%s", whose, logs.String())
		}
	}
}
