package reconciler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/podcd/podcd/pkg/config"
	"github.com/podcd/podcd/pkg/git"
	"github.com/podcd/podcd/pkg/secrets"
)

// Source fetches and loads the repository; it never touches the runtime.
type Source struct {
	Repos   []*git.Repository
	Host    string
	Secrets *secrets.Resolver
	// GitSecrets resolves references written in Git (SecretStores): never the agent's own, file: only in secretsDir.
	GitSecrets *secrets.Resolver
	Log        *slog.Logger
	// TokenRefs holds each repository's auth.token reference by repo name.
	TokenRefs map[string]string
	// SSHKeyRefs holds each repository's auth.sshKey reference by repo name.
	SSHKeyRefs map[string]string
	// KeyDir holds an SSH key for the length of a fetch when there is no XDG_RUNTIME_DIR; a folder pods cannot mount.
	KeyDir string
	// ValuesFiles are agent.yaml values files, by repo name.
	ValuesFiles map[string][]string
	// LockPath, when set, is held while checkouts are fetched and read, so two processes (the agent and
	// `podcd plan`) never check out a tree the other is reading.
	LockPath string

	// offline holds the repositories whose outage was already warned about.
	offline map[string]bool
}

// checkoutLockWait bounds the wait for the checkout lock: a holder stuck longer (a suspended `podcd plan`)
// fails the reconcile, which is retried, instead of stalling the agent unseen.
var checkoutLockWait = 6 * time.Minute

// LoadIndex fetches and loads every repository, returning the index, the
// agent.yaml values, the commits, and the repositories that were offline.
// On failure the commits and offline repositories found so far are still
// returned, for the failure record.
func (s *Source) LoadIndex(ctx context.Context, only ...string) (*config.Index, config.Values, map[string]string, []string, error) {
	index := config.NewIndex()
	revisions := map[string]string{}
	var offline []string
	values := config.Values{}
	if s.LockPath != "" {
		lock, err := Acquire(s.LockPath)
		if errors.Is(err, ErrLockHeld) {
			// Another podcd is fetching or reading; wait, but not past one git timeout, and say so.
			s.logger().Warn("waiting for another podcd to finish with the checkout", "lock", s.LockPath)
			waitCtx, cancel := context.WithTimeout(ctx, checkoutLockWait)
			lock, err = AcquireWait(waitCtx, s.LockPath)
			cancel()
			if err != nil {
				return nil, nil, revisions, offline, err
			}
		} else if err != nil {
			return nil, nil, revisions, offline, err
		}
		defer func() { _ = lock.Release() }() // closing drops the flock even if unlocking failed
	}

	for _, repo := range s.Repos {
		if len(only) > 0 && !slices.Contains(only, repo.Name) {
			continue
		}
		var sha string
		cleanup, err := s.resolveAuth(ctx, repo)
		switch {
		case err == nil:
			func() {
				defer cleanup() // the key must not outlive the fetch, even on a panic
				sha, err = repo.Sync(ctx)
			}()
		case errors.Is(err, secrets.ErrUnreachable) && repo.Exists():
			// The credential store is down: like an unreachable remote, use the commit already on disk.
			if sha, _ = repo.Head(ctx); sha == "" {
				return nil, nil, revisions, offline, err
			}
			err = fmt.Errorf("git credentials: %w", err)
		default:
			return nil, nil, revisions, offline, err
		}
		switch {
		case err == nil:
			if s.offline[repo.Name] {
				delete(s.offline, repo.Name)
				s.logger().Info("git remote reachable again", "repo", repo.Name, "revision", sha)
			}
		case (errors.Is(err, git.ErrOffline) || errors.Is(err, secrets.ErrUnreachable)) && sha != "":
			offline = append(offline, repo.Name)
			// Warn once per outage; every pass after that is debug.
			msg := "git remote unreachable, using the commit already on disk"
			if errors.Is(err, secrets.ErrUnreachable) {
				msg = "vault unreachable for the git credentials, using the commit already on disk"
			}
			args := []any{"repo", repo.Name, "revision", sha, "error", err}
			if s.offline[repo.Name] {
				s.logger().Debug(msg, args...)
			} else {
				if s.offline == nil {
					s.offline = map[string]bool{}
				}
				s.offline[repo.Name] = true
				s.logger().Warn(msg, args...)
			}
		default:
			return nil, nil, revisions, offline, fmt.Errorf("repository %s: %w", repo.Name, err)
		}
		revisions[repo.Name] = sha

		for _, vf := range s.ValuesFiles[repo.Name] {
			v, err := config.LoadValuesFileIn(repo.Dir, filepath.Join(repo.Subdir, vf))
			if err != nil {
				return nil, nil, revisions, offline, fmt.Errorf("repository %s: %w", repo.Name, err)
			}
			values = config.MergeValues(values, v)
		}
		if err := index.LoadTreeIn(repo.Name, repo.Dir, repo.Subdir); err != nil {
			return nil, nil, revisions, offline, err
		}
	}
	return index, values, revisions, offline, nil
}

// resolveAuth resolves the token and SSH key references on every load, so rotation needs no restart.
// The returned cleanup removes the key file written for this fetch; call it once the fetch is done.
func (s *Source) resolveAuth(ctx context.Context, repo *git.Repository) (func(), error) {
	noop := func() {}
	tokenRef, keyRef := s.TokenRefs[repo.Name], s.SSHKeyRefs[repo.Name]
	if tokenRef == "" && keyRef == "" {
		return noop, nil
	}
	if s.Secrets == nil {
		return noop, fmt.Errorf("repository %s: auth needs a secret provider", repo.Name)
	}
	if tokenRef != "" {
		token, err := s.Secrets.Resolve(ctx, tokenRef)
		if err != nil {
			return noop, fmt.Errorf("repository %s: auth.token: %w", repo.Name, err)
		}
		repo.Auth.Token = token
	}
	if keyRef == "" {
		return noop, nil
	}
	key, err := s.Secrets.Resolve(ctx, keyRef)
	if err != nil {
		return noop, fmt.Errorf("repository %s: auth.sshKey: %w", repo.Name, err)
	}
	path, remove, err := writeKey(s.KeyDir, key)
	if err != nil {
		return noop, fmt.Errorf("repository %s: auth.sshKey: %w", repo.Name, err)
	}
	repo.Auth.SSHKeyPath = path
	return func() { repo.Auth.SSHKeyPath = ""; remove() }, nil
}

// writeKey writes an SSH private key as a 0600 file in a new 0700 directory, under $XDG_RUNTIME_DIR
// (memory, private to the user) when it is set, else the system temporary directory.
func writeKey(fallbackDir, key string) (string, func(), error) {
	parent := cmp.Or(os.Getenv("XDG_RUNTIME_DIR"), fallbackDir)
	if parent != "" {
		if err := os.MkdirAll(parent, 0o700); err != nil { //nolint:gosec // XDG_RUNTIME_DIR or the agent's stateDir, never a path from Git
			return "", nil, err
		}
	}
	dir, err := os.MkdirTemp(parent, "podcd-ssh-") //nolint:gosec // the agent user's own runtime directory
	if err != nil {
		return "", nil, err
	}
	remove := func() { _ = os.RemoveAll(dir) } //nolint:gosec // our own fresh directory; a leftover would be a key on disk
	path := filepath.Join(dir, "key")
	// ssh refuses a key whose last line has no newline; the store may have trimmed it.
	if err := os.WriteFile(path, []byte(strings.TrimRight(key, "\r\n")+"\n"), 0o600); err != nil { //nolint:gosec // a fresh directory just made under it
		remove()
		return "", nil, err
	}
	return path, remove, nil
}

func (s *Source) logger() *slog.Logger {
	if s.Log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return s.Log
}

// ReposFromConfig returns the repositories, token references and values files, keyed by repo name.
func ReposFromConfig(cfg config.AgentConfig) ([]*git.Repository, map[string]string, map[string][]string) {
	r := cfg.Repository
	tokenRefs := map[string]string{}
	valuesFiles := map[string][]string{}
	if len(r.Values) > 0 {
		valuesFiles[r.Name] = r.Values
	}
	repo := git.New(r.Name, r.URL, r.Revision, r.Path, cfg.ReposDir())
	repo.Insecure = r.Insecure
	if a := r.Auth; a != nil {
		repo.Auth = git.Auth{
			Username:          a.Username,
			SSHKeyPath:        a.SSHKeyPath,
			SSHKnownHostsPath: a.SSHKnownHostsPath,
		}
		if a.Token != "" {
			tokenRefs[r.Name] = a.Token
		}
	}
	return []*git.Repository{repo}, tokenRefs, valuesFiles
}
