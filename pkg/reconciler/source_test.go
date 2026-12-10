package reconciler

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/podcd/podcd/pkg/git"
	"github.com/podcd/podcd/pkg/secrets"
)

// The agent reads path: and its values files through the whole checkout: links from the
// subdirectory to shared files elsewhere in the checkout load.
func TestLoadIndexFollowsLinksFromPathToTheRestOfTheCheckout(t *testing.T) {
	repoDir := t.TempDir()
	for name, content := range map[string]string{
		"shared/cm.txt":     "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: linked}\ndata: {k: v}\n",
		"shared/values.txt": "linked: true\n",
	} {
		full := filepath.Join(repoDir, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	prod := filepath.Join(repoDir, "hosts", "prod")
	if err := os.MkdirAll(prod, 0o750); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"cm.yaml": "cm.txt", "values.yaml": "values.txt"} {
		if err := os.Symlink(filepath.Join("..", "..", "shared", target), filepath.Join(prod, link)); err != nil {
			t.Skip("symlinks unavailable:", err)
		}
	}
	runGit(t, repoDir, "init", "--quiet", "--initial-branch=main")
	runGit(t, repoDir, "config", "user.email", "t@e.x")
	runGit(t, repoDir, "config", "user.name", "t")
	runGit(t, repoDir, "add", "--all")
	runGit(t, repoDir, "commit", "--quiet", "-m", "initial")

	src := &Source{
		Repos:       []*git.Repository{git.New("infra", repoDir, "main", filepath.Join("hosts", "prod"), t.TempDir())},
		ValuesFiles: map[string][]string{"infra": {"values.yaml"}},
		Host:        "vm-1",
		Secrets:     secrets.Default("", ""),
		Log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	index, values, _, _, err := src.LoadIndex(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := index.ConfigMaps["linked"]; !ok {
		t.Fatalf("the shared ConfigMap was not loaded: %v", index.ConfigMaps)
	}
	if values["linked"] != true {
		t.Fatalf("the shared values file was not loaded: %v", values)
	}
}

// Loading waits for whoever holds the checkout lock (the agent, or `podcd plan` in another process) and gives
// up when its context ends, rather than checking out a tree the other is reading.
func TestLoadIndexWaitsForTheCheckoutLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "repos", ".lock")
	held, err := AcquireWait(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	s := &Source{LockPath: path}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, _, _, _, err := s.LoadIndex(ctx); err == nil || !strings.Contains(err.Error(), "waiting for lock") {
		t.Fatalf("loaded while the lock was held: %v", err)
	}
	// The agent's context never ends; the wait still does.
	saved := checkoutLockWait
	checkoutLockWait = 100 * time.Millisecond
	_, _, _, _, err = s.LoadIndex(context.Background())
	checkoutLockWait = saved
	if err == nil || !strings.Contains(err.Error(), "waiting for lock") {
		t.Fatalf("waited past checkoutLockWait: %v", err)
	}
	go func() { time.Sleep(100 * time.Millisecond); _ = held.Release() }()
	if _, _, _, _, err := s.LoadIndex(context.Background()); err != nil {
		t.Fatalf("after release: %v", err)
	}
}

// A lock that cannot be taken at all (not held by anyone) is reported at once, not waited for.
func TestLoadIndexReportsALockItCannotTake(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil { //nolint:gosec // a directory made read-only so the lock cannot be created
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // restored for cleanup
	s := &Source{LockPath: filepath.Join(dir, "repos", ".lock")}
	started := time.Now()
	_, _, _, _, err := s.LoadIndex(context.Background())
	if err == nil {
		t.Skip("the directory is writable anyway (running as root?)")
	}
	if strings.Contains(err.Error(), "waiting for lock") || time.Since(started) > time.Second {
		t.Fatalf("waited for a lock nobody holds: %v", err)
	}
}
