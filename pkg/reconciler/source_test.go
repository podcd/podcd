package reconciler

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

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
