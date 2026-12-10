package reconciler

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/podcd/podcd/pkg/config"
	"github.com/podcd/podcd/pkg/secrets"
)

// fakeVault answers the two calls a SecretStore's vault provider makes: an
// AppRole login and KV v2 reads. It checks credentials so a test can tell
// that the store's auth block was wired through, not just that a request left.
type fakeVault struct {
	token    string // the static token the token store must present
	roleID   string
	secretID string
	data     map[string]map[string]any
	logins   atomic.Int32
	reads    atomic.Int32
	revokes  atomic.Int32
	lastNS   string
	// noDefaultPolicy: tokens may not look themselves up, as with token_no_default_policy.
	noDefaultPolicy bool
	revokeDelay     time.Duration // how long revoke-self takes to answer
	lookupDown      atomic.Bool   // lookup-self answers 503
	revokeDown      atomic.Bool   // revoke-self answers 503
	// revoked are AppRole tokens Vault no longer knows; granted makes secret/demo/denied readable.
	mu      sync.Mutex
	revoked map[string]bool
	granted bool
}

// approleToken is the token the nth login hands out.
func approleToken(n int32) string { return fmt.Sprintf("approle-token-%d", n) }

// valid reports whether Vault knows the token.
func (f *fakeVault) valid(tok string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return tok == f.token || strings.HasPrefix(tok, "approle-token-") && !f.revoked[tok]
}

// revokeAll forgets every AppRole token handed out so far, as an expiry or an operator would.
func (f *fakeVault) revokeAll() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for n := int32(1); n <= f.logins.Load(); n++ {
		f.revoked[approleToken(n)] = true
	}
}

func (f *fakeVault) serve(t *testing.T) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/auth/approle/login", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["role_id"] != f.roleID || body["secret_id"] != f.secretID {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		n := f.logins.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{"client_token": approleToken(n), "lease_duration": 3600}})
	})
	mux.HandleFunc("GET /v1/auth/token/lookup-self", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case f.lookupDown.Load():
			w.WriteHeader(http.StatusServiceUnavailable)
		case f.noDefaultPolicy || !f.valid(r.Header.Get("X-Vault-Token")):
			w.WriteHeader(http.StatusForbidden)
		}
	})
	mux.HandleFunc("POST /v1/auth/token/revoke-self", func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(f.revokeDelay)
		if f.revokeDown.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		f.mu.Lock()
		f.revoked[r.Header.Get("X-Vault-Token")] = true
		f.mu.Unlock()
		f.revokes.Add(1)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /v1/", func(w http.ResponseWriter, r *http.Request) {
		f.lastNS = r.Header.Get("X-Vault-Namespace")
		if !f.valid(r.Header.Get("X-Vault-Token")) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		path := strings.Replace(strings.TrimPrefix(r.URL.Path, "/v1/"), "/data/", "/", 1)
		f.mu.Lock()
		granted := f.granted
		f.mu.Unlock()
		if path == "secret/demo/denied" && !granted { // a valid token whose policy does not cover the path
			w.WriteHeader(http.StatusForbidden)
			return
		}
		f.reads.Add(1)
		values, ok := f.data[path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"data": values}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

func newFakeVault(t *testing.T) (*fakeVault, string) {
	f := &fakeVault{token: "root-token", roleID: "rid", secretID: "sid", data: map[string]map[string]any{
		"secret/demo/db":     {"username": "app", "password": "hunter2", "port": 5432},
		"secret/demo/tls":    {"certificate": "CERT", "private_key": "KEY"},
		"secret/demo/denied": {"p": "v"},
	}, revoked: map[string]bool{}}
	return f, f.serve(t)
}

// resolverWith gives the agent an env-file with these values, as agent.env would.
func resolverWith(t *testing.T, env string) *secrets.Resolver {
	t.Helper()
	dir := t.TempDir()
	envFile := filepath.Join(dir, "agent.env")
	if err := os.WriteFile(envFile, []byte(env), 0o600); err != nil {
		t.Fatal(err)
	}
	return secrets.Default(filepath.Join(dir, "secrets"), envFile)
}

const vaultRepoTemplate = `
apiVersion: external-secrets.io/v1beta1
kind: SecretStore
metadata: {name: by-token}
spec:
  provider:
    vault:
      server: SERVER
      namespace: team-a
      auth:
        tokenSecretRef: {name: env:VAULT_TOKEN}
---
apiVersion: external-secrets.io/v1beta1
kind: SecretStore
metadata: {name: by-approle}
spec:
  provider:
    vault:
      server: SERVER
      auth:
        appRole:
          roleId: env:VAULT_ROLE_ID
          secretRef: {name: env:VAULT_SECRET_ID}
---
apiVersion: external-secrets.io/v1beta1
kind: ExternalSecret
metadata: {name: demo-db}
spec:
  secretStoreRef: {name: by-token}
  data:
    - secretKey: DB_PASSWORD
      remoteRef: {key: secret/demo/db, property: password}
    - secretKey: DB_PORT
      remoteRef: {key: secret/demo/db, property: port}
  dataFrom:
    - extract: {key: secret/demo/tls}
---
apiVersion: external-secrets.io/v1beta1
kind: ExternalSecret
metadata: {name: demo-tls}
spec:
  secretStoreRef: {name: by-approle}
  target: {name: demo-tls-material}
  dataFrom:
    - extract: {key: secret/demo/tls}
---
apiVersion: external-secrets.io/v1beta1
kind: ExternalSecret
metadata: {name: no-property}
spec:
  secretStoreRef: {name: by-token}
  data:
    - secretKey: x
      remoteRef: {key: secret/demo/db}
---
apiVersion: external-secrets.io/v1beta1
kind: ExternalSecret
metadata: {name: no-such-store}
spec:
  secretStoreRef: {name: nowhere}
  data:
    - secretKey: x
      remoteRef: {key: secret/demo/db, property: password}
`

func vaultProvisioner(t *testing.T, env string) (*Provisioner, *fakeVault) {
	t.Helper()
	f, url := newFakeVault(t)
	ix := indexFrom(t, strings.ReplaceAll(vaultRepoTemplate, "SERVER", url))
	return NewProvisioner(ix, resolverWith(t, env)), f
}

func TestVaultStoreWithATokenFetchesFieldsAndWholeSecrets(t *testing.T) {
	p, f := vaultProvisioner(t, "VAULT_TOKEN=root-token\n")
	sec, ok, err := p.ProvisionSecret(context.Background(), "demo-db")
	if err != nil || !ok {
		t.Fatalf("got ok=%v err=%v", ok, err)
	}
	want := map[string]string{"DB_PASSWORD": "hunter2", "DB_PORT": "5432", "certificate": "CERT", "private_key": "KEY"}
	for k, v := range want {
		if string(sec.Data[k]) != v {
			t.Errorf("%s = %q, want %q", k, sec.Data[k], v)
		}
	}
	if len(sec.Data) != len(want) {
		t.Errorf("unexpected keys in %v", sec.Data)
	}
	if sec.Name != "demo-db" || sec.Labels[config.LabelManaged] != "true" || sec.Kind != "Secret" {
		t.Errorf("the produced Secret should be named after the target and marked managed: %+v", sec.ObjectMeta)
	}
	if f.logins.Load() != 0 {
		t.Error("a token store must never log in")
	}
	if f.lastNS != "team-a" {
		t.Errorf("the store's namespace should reach Vault, got %q", f.lastNS)
	}
}

func TestVaultKeysThatAreNotFileNamesAreRefused(t *testing.T) {
	p, f := vaultProvisioner(t, "VAULT_TOKEN=root-token\n")
	f.data["secret/demo/tls"]["../../.bashrc"] = "x"
	if _, _, err := p.ProvisionSecret(context.Background(), "demo-db"); err == nil || !strings.Contains(err.Error(), "from the store") {
		t.Fatalf("a dataFrom key escaping the secret's directory must be refused, got %v", err)
	}
}

func TestVaultStoreWithAppRoleLogsInWithTheAgentsCredentials(t *testing.T) {
	p, f := vaultProvisioner(t, "VAULT_ROLE_ID=rid\nVAULT_SECRET_ID=sid\n")
	// The ExternalSecret is demo-tls; the Secret it produces is demo-tls-material.
	sec, ok, err := p.ProvisionSecret(context.Background(), "demo-tls-material")
	if err != nil || !ok {
		t.Fatalf("got ok=%v err=%v", ok, err)
	}
	if string(sec.Data["certificate"]) != "CERT" || string(sec.Data["private_key"]) != "KEY" {
		t.Fatalf("got %v", sec.Data)
	}
	if f.logins.Load() != 1 {
		t.Errorf("want one AppRole login, got %d", f.logins.Load())
	}
	if _, ok, _ := p.ProvisionSecret(context.Background(), "demo-tls"); ok {
		t.Error("the ExternalSecret's own name is not a Secret when target.name differs")
	}
}

// The engine shares its store cache with every reconcile's provisioner: one AppRole login serves them all
// until the store's provider changes in Git, while every reconcile reads the values afresh.
func TestStoreLoginOutlivesOneReconcile(t *testing.T) {
	f, url := newFakeVault(t)
	repo := strings.ReplaceAll(vaultRepoTemplate, "SERVER", url)
	resolver := resolverWith(t, "VAULT_ROLE_ID=rid\nVAULT_SECRET_ID=sid\n")
	stores := newStoreCache()
	reconcile := func(repo string) {
		t.Helper()
		p := NewProvisioner(indexFrom(t, repo), resolver)
		p.stores = stores
		if _, ok, err := p.ProvisionSecret(context.Background(), "demo-tls-material"); err != nil || !ok {
			t.Fatalf("got ok=%v err=%v", ok, err)
		}
	}
	reconcile(repo)
	reconcile(repo)
	if got := f.logins.Load(); got != 1 {
		t.Errorf("two reconciles: want one AppRole login, got %d", got)
	}
	// Reads are not carried over: a value rotated in Vault reaches the next reconcile.
	if got := f.reads.Load(); got != 2 {
		t.Errorf("two reconciles: want one read each, got %d", got)
	}
	reconcile(strings.ReplaceAll(repo, "server: "+url+"\n      auth:\n        appRole", "server: "+url+"/\n      auth:\n        appRole"))
	if got := f.logins.Load(); got != 2 {
		t.Errorf("a changed store logs in again: want 2 logins, got %d", got)
	}
}

// A path the role may not read is refused with 403 like an expired token; the token is checked, kept, and no
// new login is made for it.
func TestAPolicyRefusalKeepsTheLogin(t *testing.T) {
	f, url := newFakeVault(t)
	repo := strings.ReplaceAll(vaultRepoTemplate, "SERVER", url) + `---
apiVersion: external-secrets.io/v1beta1
kind: ExternalSecret
metadata: {name: denied}
spec:
  secretStoreRef: {name: by-approle}
  data:
    - secretKey: x
      remoteRef: {key: secret/demo/denied, property: p}
`
	resolver := resolverWith(t, "VAULT_ROLE_ID=rid\nVAULT_SECRET_ID=sid\n")
	for _, noDefault := range []bool{false, true} {
		f.noDefaultPolicy = noDefault
		f.logins.Store(0)
		stores := newStoreCache()
		for range 3 {
			p := NewProvisioner(indexFrom(t, repo), resolver)
			p.stores = stores
			if _, _, err := p.ProvisionSecret(context.Background(), "denied"); err == nil || !strings.Contains(err.Error(), "403") {
				t.Fatalf("want the refusal, got %v", err)
			}
		}
		// Without lookup-self the first refusal costs one more login, which then remembers the path.
		want := int32(1)
		if noDefault {
			want = 2
		}
		if got := f.logins.Load(); got != want {
			t.Errorf("no default policy %v: three refused reads, want %d logins, got %d", noDefault, want, got)
		}
	}
}

// Stores Git no longer defines leave the cache, with their login and reads.
func TestRemovedStoresLeaveTheCache(t *testing.T) {
	f, url := newFakeVault(t)
	ix := indexFrom(t, strings.ReplaceAll(vaultRepoTemplate, "SERVER", url))
	stores := newStoreCache()
	p := NewProvisioner(ix, resolverWith(t, "VAULT_ROLE_ID=rid\nVAULT_SECRET_ID=sid\n"))
	p.stores = stores
	if _, _, err := p.ProvisionSecret(context.Background(), "demo-tls-material"); err != nil {
		t.Fatal(err)
	}
	stores.retain(map[string]config.Doc[config.SecretStoreSpec]{"by-token": {}})
	if len(stores.entries) != 0 {
		t.Errorf("a removed store is still cached: %v", stores.entries)
	}
	if got := f.revokes.Load(); got != 1 {
		t.Errorf("the removed store's login: want it revoked once, got %d", got)
	}
}

// Closing the store cache revokes every login it holds, all at once: slow revokes do not add up.
func TestClosingTheStoresRevokesTheirLoginsTogether(t *testing.T) {
	f, url := newFakeVault(t)
	f.revokeDelay = 300 * time.Millisecond
	ix := indexFrom(t, strings.ReplaceAll(vaultRepoTemplate, "SERVER", url))
	agent := resolverWith(t, "VAULT_ROLE_ID=rid\nVAULT_SECRET_ID=sid\n")
	stores := newStoreCache()
	for _, name := range []string{"a", "b", "c"} {
		fetcher, err := stores.fetcher(name, ix.SecretStores["by-approle"].Spec.Provider, agent)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fetcher.fetchAll(context.Background(), "secret/demo/tls"); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	stores.close()
	if took := time.Since(start); took >= 2*f.revokeDelay {
		t.Errorf("three revokes took %v: they ran one after another", took)
	}
	if got := f.revokes.Load(); got != 3 {
		t.Errorf("want every login revoked, got %d", got)
	}
	if len(stores.entries) != 0 {
		t.Errorf("closed stores are still cached: %v", stores.entries)
	}
}

// The CA bundle is read when a store's client is built; a fixed bundle builds a new client at the next reconcile.
func TestAChangedCABundleIsReadAgain(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"data": map[string]any{"p": "v"}}})
	}))
	t.Cleanup(srv.Close)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "unrelated"}, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	unrelated, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(t.TempDir(), "ca.pem")
	writeCA := func(der []byte) {
		if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	repo := `apiVersion: external-secrets.io/v1beta1
kind: SecretStore
metadata: {name: tls}
spec:
  provider:
    vault:
      server: ` + srv.URL + `
      caCert: ` + ca + `
      auth: {tokenSecretRef: {name: env:VAULT_TOKEN}}
---
apiVersion: external-secrets.io/v1beta1
kind: ExternalSecret
metadata: {name: s}
spec:
  secretStoreRef: {name: tls}
  data: [{secretKey: p, remoteRef: {key: secret/x, property: p}}]
`
	resolver := resolverWith(t, "VAULT_TOKEN=t\n")
	stores := newStoreCache()
	provision := func() error {
		p := NewProvisioner(indexFrom(t, repo), resolver)
		p.stores = stores
		_, _, err := p.ProvisionSecret(context.Background(), "s")
		return err
	}
	writeCA(unrelated)
	if err := provision(); err == nil {
		t.Fatal("a wrong CA was trusted")
	}
	writeCA(srv.Certificate().Raw)
	if err := provision(); err != nil {
		t.Fatalf("the fixed CA bundle was not read again: %v", err)
	}
}

func TestVaultStoreFailsLoudlyOnBadCredentials(t *testing.T) {
	p, _ := vaultProvisioner(t, "VAULT_ROLE_ID=rid\nVAULT_SECRET_ID=wrong\n")
	if _, _, err := p.ProvisionSecret(context.Background(), "demo-tls-material"); err == nil {
		t.Fatal("a rejected AppRole login must fail the provision")
	}
	p, _ = vaultProvisioner(t, "VAULT_TOKEN=stale\n")
	if _, _, err := p.ProvisionSecret(context.Background(), "demo-db"); err == nil {
		t.Fatal("a rejected token must fail the provision")
	}
	// No credentials in agent.env at all.
	p, _ = vaultProvisioner(t, "")
	if _, _, err := p.ProvisionSecret(context.Background(), "demo-db"); err == nil || !strings.Contains(err.Error(), "VAULT_TOKEN") {
		t.Fatalf("a missing env var should be named: %v", err)
	}
}

func TestVaultDataEntriesMustNameAProperty(t *testing.T) {
	p, _ := vaultProvisioner(t, "VAULT_TOKEN=root-token\n")
	_, _, err := p.ProvisionSecret(context.Background(), "no-property")
	if err == nil || !strings.Contains(err.Error(), "must set property") {
		t.Fatalf("a KV secret is a map; a data entry without property is ambiguous: %v", err)
	}
}

func TestUnknownStoreAndMissingKeysAreErrors(t *testing.T) {
	p, _ := vaultProvisioner(t, "VAULT_TOKEN=root-token\n")
	if _, _, err := p.ProvisionSecret(context.Background(), "no-such-store"); err == nil || !strings.Contains(err.Error(), `unknown SecretStore "nowhere"`) {
		t.Fatalf("got %v", err)
	}

	ix := indexFrom(t, `
apiVersion: external-secrets.io/v1beta1
kind: SecretStore
metadata: {name: e}
spec: {provider: {env: {}}}
---
apiVersion: external-secrets.io/v1beta1
kind: ExternalSecret
metadata: {name: s}
spec:
  secretStoreRef: {name: e}
  data:
    - secretKey: token
      remoteRef: {key: PODCD_TEST_DEFINITELY_UNSET}
`)
	_, _, err := NewProvisioner(ix, resolverWith(t, "")).ProvisionSecret(context.Background(), "s")
	if err == nil || !strings.Contains(err.Error(), `key "token"`) {
		t.Fatalf("a missing env var should name the secretKey it was for: %v", err)
	}
}

func TestVaultStoreWithoutAuthIsRejected(t *testing.T) {
	_, err := newSecretFetcher(config.SecretStoreProvider{Vault: &config.VaultStoreProvider{Server: "http://x"}}, nil)
	if err == nil || !strings.Contains(err.Error(), "no auth method") {
		t.Fatalf("got %v", err)
	}
	if _, err := newSecretFetcher(config.SecretStoreProvider{}, nil); err == nil || !strings.Contains(err.Error(), "no recognized provider") {
		t.Fatalf("got %v", err)
	}
}

func TestEnvStoreReadsTheAgentEnvAndKVFilesForDataFrom(t *testing.T) {
	r := resolverWith(t, "API_KEY=k-1\n")
	kv := filepath.Join(t.TempDir(), "extra.env")
	if err := os.WriteFile(kv, []byte("# comment\n\nA = 1\nB=two=parts\nnot-a-pair\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &envSecretFetcher{resolver: r}
	if v, err := f.fetch(context.Background(), "API_KEY", ""); err != nil || v != "k-1" {
		t.Fatalf("got %q %v", v, err)
	}
	all, err := f.fetchAll(context.Background(), kv)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all["A"] != "1" || all["B"] != "two=parts" {
		t.Fatalf("got %v", all)
	}
	if _, err := f.fetchAll(context.Background(), "/nonexistent/x.env"); err == nil {
		t.Fatal("a missing file must be an error, not an empty secret")
	}
}

func TestFileStoreReadsUnderItsDirAndWholeDirectoriesForDataFrom(t *testing.T) {
	root := t.TempDir()
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(root, "tls", "sub"), 0o755))
	must(os.WriteFile(filepath.Join(root, "password"), []byte("pw\n"), 0o600))
	must(os.WriteFile(filepath.Join(root, "tls", "cert.pem"), []byte("CERT\r\n"), 0o600))
	must(os.WriteFile(filepath.Join(root, "tls", "key.pem"), []byte("KEY"), 0o600))
	must(os.WriteFile(filepath.Join(root, "tls", "sub", "ignored"), []byte("x"), 0o600))

	f := &fileSecretFetcher{resolver: secrets.ForGit(root, "", nil), dir: root}
	if v, err := f.fetch(context.Background(), "password", ""); err != nil || v != "pw" {
		t.Fatalf("relative key under dir: got %q %v", v, err)
	}
	all, err := f.fetchAll(context.Background(), "tls")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 || all["cert.pem"] != "CERT" || all["key.pem"] != "KEY" {
		t.Fatalf("one key per file, trailing newlines trimmed, subdirectories skipped: %v", all)
	}
	// An absolute key ignores dir, but must stay inside secretsDir.
	if all, err := f.fetchAll(context.Background(), filepath.Join(root, "tls")); err != nil || all["key.pem"] != "KEY" {
		t.Fatalf("absolute key inside secretsDir: got %v %v", all, err)
	}
	abs := filepath.Join(t.TempDir(), "elsewhere")
	must(os.MkdirAll(abs, 0o750))
	must(os.WriteFile(filepath.Join(abs, "k"), []byte("v"), 0o600))
	if all, err := f.fetchAll(context.Background(), abs); err == nil {
		t.Fatalf("absolute key outside secretsDir was read: %v", all)
	}
	if _, err := f.fetchAll(context.Background(), "missing"); err == nil {
		t.Fatal("a missing directory must be an error")
	}
}

func TestParseKVPairs(t *testing.T) {
	got := parseKVPairs("  # c\nK=V\n\n X = spaced \nnovalue\nE=\n")
	want := map[string]string{"K": "V", "X": "spaced", "E": ""}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

// A path refused once is checked again: a token revoked underneath is replaced even while the path is still
// refused, and a path that became readable leaves the refused set, so a later refusal is checked too.
// A lookup-self that gets no answer keeps the token: logging in again would abandon a live one.
func TestALookupWithoutAnswerKeepsTheToken(t *testing.T) {
	f, url := newFakeVault(t)
	ix := indexFrom(t, strings.ReplaceAll(vaultRepoTemplate, "SERVER", url))
	fetcher, err := newStoreCache().fetcher("by-approle", ix.SecretStores["by-approle"].Spec.Provider, resolverWith(t, "VAULT_ROLE_ID=rid\nVAULT_SECRET_ID=sid\n"))
	if err != nil {
		t.Fatal(err)
	}
	read := func() error {
		fetcher.(*vaultSecretFetcher).forgetReads()
		_, err := fetcher.fetch(context.Background(), "secret/demo/denied", "p")
		return err
	}
	_ = read() // refused; lookup-self answers, so the token may look itself up
	f.lookupDown.Store(true)
	if err := read(); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("want the refusal, got %v", err)
	}
	if got := f.logins.Load(); got != 1 {
		t.Errorf("lookup-self without an answer: want the one login kept, got %d logins", got)
	}
}

func TestARefusedPathDoesNotHideARevokedToken(t *testing.T) {
	f, url := newFakeVault(t)
	ix := indexFrom(t, strings.ReplaceAll(vaultRepoTemplate, "SERVER", url))
	stores := newStoreCache()
	fetcher, err := stores.fetcher("by-approle", ix.SecretStores["by-approle"].Spec.Provider, resolverWith(t, "VAULT_ROLE_ID=rid\nVAULT_SECRET_ID=sid\n"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	read := func() error {
		fetcher.(*vaultSecretFetcher).forgetReads()
		_, err := fetcher.fetch(ctx, "secret/demo/denied", "p")
		return err
	}
	if err := read(); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("want the refusal, got %v", err)
	}
	f.revokeAll()
	if err := read(); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("want the refusal again, got %v", err)
	}
	if got := f.logins.Load(); got != 2 {
		t.Errorf("a token revoked while its path stayed refused: want a new login, got %d logins", got)
	}

	f.mu.Lock()
	f.granted = true
	f.mu.Unlock()
	if err := read(); err != nil {
		t.Fatalf("a granted path: %v", err)
	}
	f.mu.Lock()
	f.granted = false
	f.mu.Unlock()
	f.revokeAll()
	if err := read(); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("want the refusal, got %v", err)
	}
	if got := f.logins.Load(); got != 3 {
		t.Errorf("a path refused, granted, then refused under a revoked token: want a new login, got %d logins", got)
	}
}

// A token that may not look itself up remembers a refused path; once the path is readable it is forgotten,
// so a refusal after a revocation leads to a new login again.
func TestAGrantedPathLeavesTheRefusedSet(t *testing.T) {
	f, url := newFakeVault(t)
	f.noDefaultPolicy = true
	ix := indexFrom(t, strings.ReplaceAll(vaultRepoTemplate, "SERVER", url))
	stores := newStoreCache()
	fetcher, err := stores.fetcher("by-approle", ix.SecretStores["by-approle"].Spec.Provider, resolverWith(t, "VAULT_ROLE_ID=rid\nVAULT_SECRET_ID=sid\n"))
	if err != nil {
		t.Fatal(err)
	}
	read := func() error {
		fetcher.(*vaultSecretFetcher).forgetReads()
		_, err := fetcher.fetch(context.Background(), "secret/demo/denied", "p")
		return err
	}
	setGranted := func(g bool) {
		f.mu.Lock()
		f.granted = g
		f.mu.Unlock()
	}
	_ = read() // refused; without lookup-self it costs one more login, then the path is remembered
	setGranted(true)
	if err := read(); err != nil {
		t.Fatalf("a granted path: %v", err)
	}
	setGranted(false)
	f.revokeAll()
	before := f.logins.Load()
	_ = read()
	if got := f.logins.Load(); got != before+1 {
		t.Errorf("a refusal after the path was readable: want a new login, got %d more", got-before)
	}
}
