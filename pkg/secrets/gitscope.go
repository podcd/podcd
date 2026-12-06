package secrets

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ForGit returns the resolver for references written in Git (SecretStores and the stores they read).
// None of private, the agent's own references from agent.yaml, resolves, and neither do privateFiles
// (envFile, SSH keys). file: references stay inside secretsDir; with no secretsDir they do not resolve.
func ForGit(secretsDir, envFile string, private []string, privateFiles ...string) *Resolver {
	env := gitEnv{EnvProvider: EnvProvider{File: envFile}, deny: map[string]bool{}}
	file := gitFile{root: secretsDir}
	for _, ref := range private {
		switch scheme, locator, ok := SplitRef(ref); {
		case !ok:
		case scheme == "env":
			env.deny[locator] = true
		case scheme == "file" && filepath.IsAbs(locator):
			file.deny = append(file.deny, locator)
		case scheme == "file" && secretsDir != "":
			file.deny = append(file.deny, filepath.Join(secretsDir, locator))
		}
	}
	if envFile != "" {
		file.deny = append(file.deny, envFile)
	}
	file.deny = append(file.deny, privateFiles...)
	return NewResolver(env, file)
}

// errPrivate is the refusal; it does not say which of the agent's references matched.
var errPrivate = errors.New("is one of the agent's own credentials, which Git cannot reference")

type gitEnv struct {
	EnvProvider
	deny map[string]bool
}

func (p gitEnv) Resolve(ctx context.Context, locator string) (string, error) {
	if p.deny[locator] {
		return "", fmt.Errorf("%s %w", locator, errPrivate)
	}
	return p.EnvProvider.Resolve(ctx, locator)
}

type gitFile struct {
	root string
	deny []string // files Git may not read, compared by identity so a symlink or a second path does not get around it
}

func (gitFile) Scheme() string { return "file" }

func (p gitFile) Resolve(_ context.Context, locator string) (string, error) {
	r, rel, err := p.open(locator)
	if err != nil {
		return "", err
	}
	defer func() { _ = r.Close() }() // read-only; nothing to lose on close
	return p.read(r, rel)
}

// ReadDir returns every regular file directly in dir, by name, read as file: references would read them.
func (p gitFile) ReadDir(dir string) (map[string]string, error) {
	r, rel, err := p.open(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }() // read-only; nothing to lose on close
	entries, err := fs.ReadDir(r.FS(), filepath.ToSlash(rel))
	if err != nil {
		return nil, fmt.Errorf("reading directory %s: %w", dir, err)
	}
	out := map[string]string{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		v, err := p.read(r, filepath.Join(rel, e.Name()))
		if err != nil {
			return nil, err
		}
		out[e.Name()] = v
	}
	return out, nil
}

// open roots secretsDir and makes locator relative to it; an absolute locator must already point inside it.
func (p gitFile) open(locator string) (*os.Root, string, error) {
	if p.root == "" {
		return nil, "", fmt.Errorf("file:%s: file: references from Git need secretsDir in agent.yaml", locator)
	}
	rel := filepath.Clean(locator)
	if filepath.IsAbs(locator) {
		var err error
		rel, err = filepath.Rel(p.root, locator)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, "", fmt.Errorf("file:%s: references from Git must stay inside secretsDir %s", locator, p.root)
		}
	}
	r, err := os.OpenRoot(p.root)
	if err != nil {
		return nil, "", fmt.Errorf("file:%s: %w", locator, err)
	}
	return r, rel, nil
}

func (p gitFile) read(r *os.Root, rel string) (string, error) {
	f, err := r.Open(rel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("%s: %w", filepath.Join(p.root, rel), ErrNotFound)
		}
		return "", fmt.Errorf("file:%s: %w", rel, err)
	}
	defer func() { _ = f.Close() }() // read-only; nothing to lose on close
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	for _, d := range p.deny {
		if di, err := os.Stat(d); err == nil && os.SameFile(info, di) {
			return "", fmt.Errorf("file:%s %w", rel, errPrivate)
		}
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return "", fmt.Errorf("file:%s: %w", rel, err)
	}
	// A trailing newline is an artifact of writing the file, not part of the secret.
	return strings.TrimRight(string(b), "\r\n"), nil
}

// ReadDir reads every file directly in a directory through the file: provider, if it supports that.
func (r *Resolver) ReadDir(dir string) (map[string]string, error) {
	p, ok := r.providers["file"].(interface {
		ReadDir(string) (map[string]string, error)
	})
	if !ok {
		return nil, errors.New("this resolver's file: provider cannot read directories")
	}
	return p.ReadDir(dir)
}
