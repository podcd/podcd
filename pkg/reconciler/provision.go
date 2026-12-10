package reconciler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/podcd/podcd/pkg/config"
	"github.com/podcd/podcd/pkg/secrets"
)

// Provisioner fetches ExternalSecret targets on demand, cached for one reconcile.
type Provisioner struct {
	index   *config.Index
	agent   *secrets.Resolver
	targets map[string]config.Doc[config.ExternalSecretSpec] // target Secret name -> ExternalSecret
	cache   map[string]corev1.Secret
	// stores keeps each SecretStore's fetcher, and with it a Vault login, beyond one reconcile when the engine shares it.
	stores *storeCache
	// fetchers are the stores this reconcile has used; their reads are cached for this reconcile only.
	fetchers map[string]secretFetcher
}

// storeCache holds one fetcher per SecretStore, replaced when the store's provider changes.
type storeCache struct {
	mu      sync.Mutex
	entries map[string]storeEntry
	log     *slog.Logger // where a failed revoke is reported; nil drops it
}

type storeEntry struct {
	provider []byte // the provider as JSON, to tell a changed store
	fetcher  secretFetcher
}

func newStoreCache() *storeCache { return &storeCache{entries: map[string]storeEntry{}} }

// retain drops the stores Git no longer defines, with their logins and cached reads.
func (c *storeCache) retain(stores map[string]config.Doc[config.SecretStoreSpec]) {
	var dropped []secretFetcher
	c.mu.Lock()
	for name, e := range c.entries {
		if _, ok := stores[name]; !ok {
			dropped = append(dropped, e.fetcher)
			delete(c.entries, name)
		}
	}
	c.mu.Unlock()
	c.revoke(dropped...)
}

// close drops every store, ending their logins.
func (c *storeCache) close() {
	c.mu.Lock()
	dropped := make([]secretFetcher, 0, len(c.entries))
	for _, e := range c.entries {
		dropped = append(dropped, e.fetcher)
	}
	clear(c.entries)
	c.mu.Unlock()
	c.revoke(dropped...)
}

// revokeTimeout bounds how long dropping logins may take, all of them together.
var revokeTimeout = 5 * time.Second

// revoke ends the logins of fetchers being dropped, in parallel and outside the cache's lock, best effort:
// a token left behind expires with its TTL, and the failure is logged.
func (c *storeCache) revoke(fetchers ...secretFetcher) {
	ctx, cancel := context.WithTimeout(context.Background(), revokeTimeout)
	defer cancel()
	var wg sync.WaitGroup
	for _, f := range fetchers {
		if v, ok := f.(*vaultSecretFetcher); ok {
			wg.Go(func() { logRevokeFailure(c.log, "a SecretStore", v.p.Revoke(ctx)) })
		}
	}
	wg.Wait()
}

// logRevokeFailure reports a Vault login that could not be revoked; log may be nil.
func logRevokeFailure(log *slog.Logger, whose string, err error) {
	if err != nil && log != nil {
		log.Warn("could not revoke the Vault login of "+whose+"; it expires with its TTL", "error", err)
	}
}

// fetcher returns the store's fetcher, made anew only when there is none or the provider changed.
func (c *storeCache) fetcher(name string, provider config.SecretStoreProvider, agent *secrets.Resolver) (secretFetcher, error) {
	spec, err := json.Marshal(provider)
	if err != nil {
		return nil, err
	}
	// The bundle is read when the client is built: a changed file needs a new client.
	if provider.Vault != nil {
		spec = append(spec, secrets.CACertFingerprint(provider.Vault.CACert)...)
	}
	c.mu.Lock()
	e, ok := c.entries[name]
	if ok && bytes.Equal(e.provider, spec) {
		c.mu.Unlock()
		return e.fetcher, nil
	}
	f, err := newSecretFetcher(provider, agent)
	if err != nil {
		c.mu.Unlock()
		return nil, err
	}
	c.entries[name] = storeEntry{provider: spec, fetcher: f}
	c.mu.Unlock()
	if ok {
		c.revoke(e.fetcher)
	}
	return f, nil
}

// NewProvisioner indexes ExternalSecrets by target name; agent resolves store credentials.
func NewProvisioner(index *config.Index, agent *secrets.Resolver) *Provisioner {
	p := &Provisioner{index: index, agent: agent, targets: map[string]config.Doc[config.ExternalSecretSpec]{}, cache: map[string]corev1.Secret{}, stores: newStoreCache(), fetchers: map[string]secretFetcher{}}
	p.AddExternalSecrets(index.ExternalSecrets)
	return p
}

// AddExternalSecrets implements config.SecretProvisioner.
func (p *Provisioner) AddExternalSecrets(docs map[string]config.Doc[config.ExternalSecretSpec]) {
	for name, doc := range docs {
		target := doc.Spec.Target.Name
		if target == "" {
			target = name
		}
		p.targets[target] = doc
	}
}

// ProvisionSecret implements config.SecretProvisioner.
func (p *Provisioner) ProvisionSecret(ctx context.Context, name string) (corev1.Secret, bool, error) {
	if sec, ok := p.cache[name]; ok {
		return sec, true, nil
	}
	doc, ok := p.targets[name]
	if !ok {
		return corev1.Secret{}, false, nil
	}
	es := doc.Spec

	storeDoc, ok := p.index.SecretStores[es.SecretStoreRef.Name]
	if !ok {
		return corev1.Secret{}, false, fmt.Errorf("references unknown SecretStore %q", es.SecretStoreRef.Name)
	}
	fetcher, ok := p.fetchers[es.SecretStoreRef.Name]
	if !ok {
		var err error
		if fetcher, err = p.stores.fetcher(es.SecretStoreRef.Name, storeDoc.Spec.Provider, p.agent); err != nil {
			return corev1.Secret{}, false, err
		}
		if f, ok := fetcher.(interface{ forgetReads() }); ok {
			f.forgetReads()
		}
		p.fetchers[es.SecretStoreRef.Name] = fetcher
	}

	data := make(map[string][]byte)
	for _, d := range es.Data {
		val, err := fetcher.fetch(ctx, d.RemoteRef.Key, d.RemoteRef.Property)
		if err != nil {
			return corev1.Secret{}, false, fmt.Errorf("key %q: %w", d.SecretKey, err)
		}
		data[d.SecretKey] = []byte(val)
	}
	for _, df := range es.DataFrom {
		all, err := fetcher.fetchAll(ctx, df.Extract.Key)
		if err != nil {
			return corev1.Secret{}, false, fmt.Errorf("dataFrom %q: %w", df.Extract.Key, err)
		}
		for k, v := range all {
			data[k] = []byte(v)
		}
	}

	// Keys from the backend become file names on the host (docker runtime).
	for k := range data {
		if why := config.CheckKey(k); why != "" {
			return corev1.Secret{}, false, fmt.Errorf("key %q from the store: %s", k, why)
		}
	}

	sec := corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: config.CoreAPIVersion, Kind: config.KindSecret},
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{config.LabelManaged: "true"}},
		Data:       data,
	}
	p.cache[name] = sec
	return sec, true, nil
}

// secretFetcher abstracts one SecretStore backend's read operations.
type secretFetcher interface {
	// fetch returns the value at key (with optional property sub-key for map-valued backends like Vault).
	fetch(ctx context.Context, key, property string) (string, error)
	// fetchAll returns all key/value pairs under key (for dataFrom).
	fetchAll(ctx context.Context, key string) (map[string]string, error)
}

func newSecretFetcher(p config.SecretStoreProvider, resolver *secrets.Resolver) (secretFetcher, error) {
	switch {
	case p.Vault != nil:
		return newVaultSecretFetcher(p.Vault, resolver)
	case p.Env != nil:
		return &envSecretFetcher{resolver: resolver}, nil
	case p.File != nil:
		return &fileSecretFetcher{resolver: resolver, dir: p.File.Dir}, nil
	default:
		return nil, fmt.Errorf("SecretStore has no recognized provider (vault, env, or file)")
	}
}

// vaultSecretFetcher wraps VaultProvider for the provision phase.
type vaultSecretFetcher struct {
	p *secrets.VaultProvider
}

func newVaultSecretFetcher(spec *config.VaultStoreProvider, resolver *secrets.Resolver) (*vaultSecretFetcher, error) {
	opts := secrets.VaultOptions{
		Address:   spec.Server,
		Namespace: spec.Namespace,
		CACert:    spec.CACert,
		KVVersion: spec.KVVersion,
	}
	switch {
	case spec.Auth.AppRole != nil:
		ar := spec.Auth.AppRole
		opts.RoleID = func(ctx context.Context) (string, error) { return resolver.Resolve(ctx, ar.RoleID) }
		opts.SecretID = func(ctx context.Context) (string, error) { return resolver.Resolve(ctx, ar.SecretRef.Name) }
	case spec.Auth.TokenSecretRef != nil:
		t := spec.Auth.TokenSecretRef
		opts.Token = func(ctx context.Context) (string, error) { return resolver.Resolve(ctx, t.Name) }
	default:
		return nil, fmt.Errorf("vault: no auth method configured (want appRole or tokenSecretRef)")
	}
	vp, err := secrets.NewVaultProvider(opts)
	if err != nil {
		return nil, err
	}
	return &vaultSecretFetcher{p: vp}, nil
}

// forgetReads starts a reconcile with fresh values: a secret rotated in Vault is seen by the next reconcile.
func (v *vaultSecretFetcher) forgetReads() { v.p.ForgetReads() }

// fetch returns one field (property) of the KV secret at key ("secret/prod/db").
func (v *vaultSecretFetcher) fetch(ctx context.Context, key, property string) (string, error) {
	if property == "" {
		return "", fmt.Errorf("vault: remoteRef for key %q must set property (the field within the KV secret)", key)
	}
	return v.p.Resolve(ctx, key+"/"+property)
}

// fetchAll extracts every field from a Vault KV secret at key (mount/path).
func (v *vaultSecretFetcher) fetchAll(ctx context.Context, key string) (map[string]string, error) {
	return v.p.ReadPath(ctx, key)
}

// envSecretFetcher resolves env: references via the agent resolver.
type envSecretFetcher struct {
	resolver *secrets.Resolver
}

func (e *envSecretFetcher) fetch(ctx context.Context, key, _ string) (string, error) {
	return e.resolver.Resolve(ctx, "env:"+key)
}

// fetchAll for the env store: key is a path to a KEY=VALUE file.
func (e *envSecretFetcher) fetchAll(ctx context.Context, key string) (map[string]string, error) {
	val, err := e.resolver.Resolve(ctx, "file:"+key)
	if err != nil {
		return nil, err
	}
	return parseKVPairs(val), nil
}

// fileSecretFetcher reads secrets from files under an optional root directory.
type fileSecretFetcher struct {
	resolver *secrets.Resolver
	dir      string
}

func (f *fileSecretFetcher) fetch(ctx context.Context, key, _ string) (string, error) {
	locator := key
	if f.dir != "" && !strings.HasPrefix(key, "/") {
		locator = f.dir + "/" + key
	}
	return f.resolver.Resolve(ctx, "file:"+locator)
}

func (f *fileSecretFetcher) fetchAll(_ context.Context, key string) (map[string]string, error) {
	dir := key
	if f.dir != "" && !strings.HasPrefix(key, "/") {
		dir = f.dir + "/" + key
	}
	out, err := f.resolver.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("file: %w", err)
	}
	return out, nil
}

// parseKVPairs splits a KEY=VALUE text into a map, skipping blank lines and comments.
func parseKVPairs(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if ok {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return out
}
