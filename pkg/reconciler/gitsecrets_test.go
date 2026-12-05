package reconciler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/podcd/podcd/pkg/config"
)

// A SecretStore in Git names the Vault server and the auth references. The agent's own credentials
// from agent.yaml must never be sent there; other env: values still work, as the docs show.
func TestGitSecretStoreCannotUseTheAgentsOwnCredentials(t *testing.T) {
	var mu sync.Mutex
	var seen strings.Builder
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		mu.Lock()
		seen.WriteString(req.Header.Get("X-Vault-Token"))
		seen.Write(body)
		mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	envFile := filepath.Join(t.TempDir(), "agent.env")
	if err := os.WriteFile(envFile, []byte("GITOPS_TOKEN=git-token-marker\nREGISTRY_PASSWORD=registry-marker\nVAULT_TOKEN=vault-token-ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultAgentConfig()
	cfg.EnvFile = envFile
	cfg.Registries = []config.RegistryAuth{{Server: "registry.example.com", Username: "robot", Password: "env:REGISTRY_PASSWORD"}} //nolint:gosec // a secret reference, not a credential
	resolver := gitSecrets(cfg, map[string]string{"infra": "env:GITOPS_TOKEN"})

	for _, ref := range []string{"env:GITOPS_TOKEN", "env:REGISTRY_PASSWORD", "env:VAULT_TOKEN"} {
		ix := indexFrom(t, `
apiVersion: external-secrets.io/v1beta1
kind: SecretStore
metadata: {name: vault}
spec:
  provider:
    vault:
      server: `+srv.URL+`
      auth:
        tokenSecretRef: {name: "`+ref+`"}
---
apiVersion: external-secrets.io/v1beta1
kind: ExternalSecret
metadata: {name: creds}
spec:
  secretStoreRef: {name: vault}
  data:
    - secretKey: k
      remoteRef: {key: secret/app, property: k}
`)
		_, _, _ = NewProvisioner(ix, resolver).ProvisionSecret(context.Background(), "creds")
	}

	mu.Lock()
	defer mu.Unlock()
	for _, marker := range []string{"git-token-marker", "registry-marker"} {
		if strings.Contains(seen.String(), marker) {
			t.Errorf("the agent sent its own credential %s to a server named in Git", marker)
		}
	}
	if !strings.Contains(seen.String(), "vault-token-ok") {
		t.Error("an ordinary env: reference from Git must still reach the Vault server")
	}
}

// The engine itself hands Git's SecretStores the scoped resolver: a plan with a Vault store from Git
// never sends the agent's repository token, even though the agent's own resolver could read it.
func TestPlanResolvesGitSecretStoresWithTheScopedResolver(t *testing.T) {
	var mu sync.Mutex
	var seen strings.Builder
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		mu.Lock()
		seen.WriteString(req.Header.Get("X-Vault-Token"))
		seen.Write(body)
		mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	e, _ := newTestEngine(t, newFakeRuntime(), `
apiVersion: external-secrets.io/v1beta1
kind: SecretStore
metadata: {name: vault}
spec:
  provider:
    vault:
      server: `+srv.URL+`
      auth:
        tokenSecretRef: {name: "env:PODCD_TEST_AGENT_TOKEN"}
---
apiVersion: external-secrets.io/v1beta1
kind: ExternalSecret
metadata: {name: creds}
spec:
  secretStoreRef: {name: vault}
  data:
    - secretKey: k
      remoteRef: {key: secret/app, property: k}
---
apiVersion: v1
kind: Pod
metadata: {name: web}
spec:
  containers:
    - name: app
      image: example.com/web@sha256:1111111111111111111111111111111111111111111111111111111111111111
      envFrom:
        - secretRef: {name: creds}
---
apiVersion: gitops.podcd.io/v1
kind: Host
metadata: {name: vm-1}
spec: {applications: [web]}
`)
	t.Setenv("PODCD_TEST_AGENT_TOKEN", "agent-token-marker")
	e.source.GitSecrets = gitSecrets(e.cfg, map[string]string{"infra": "env:PODCD_TEST_AGENT_TOKEN"})
	_, _ = e.Plan(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if strings.Contains(seen.String(), "agent-token-marker") {
		t.Fatal("the engine resolved a SecretStore from Git with the agent's own resolver")
	}
}
