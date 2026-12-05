package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const symlinkedConfigMap = "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: linked}\ndata: {k: v}\n"

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
}

// A symlink in a checkout must not pull a file from outside it into the index.
func TestLoadTreeRefusesSymlinksOutOfTheRepository(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside.yaml")
	if err := os.WriteFile(outside, []byte(symlinkedConfigMap), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{"doc.yaml", "doc.yaml.tpl"} {
		t.Run(link, func(t *testing.T) {
			repo := t.TempDir()
			symlink(t, outside, filepath.Join(repo, link))
			ix := NewIndex()
			err := ix.LoadTree("infra", repo)
			if err == nil {
				t.Fatalf("a symlink out of the repository was loaded: %d ConfigMap(s), %d template(s)", len(ix.ConfigMaps), len(ix.Templates()))
			}
			if !strings.Contains(err.Error(), link) {
				t.Fatalf("the error should name %s: %v", link, err)
			}
		})
	}
}

// A symlink that stays inside the checkout still loads.
func TestLoadTreeFollowsSymlinksInsideTheRepository(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "shared", "cm.yml"), []byte(symlinkedConfigMap), 0o600); err != nil {
		t.Fatal(err)
	}
	symlink(t, filepath.Join("shared", "cm.yml"), filepath.Join(repo, "cm.yaml"))
	ix := NewIndex()
	err := ix.LoadTree("infra", repo)
	// The target and the link are both documents, so the ConfigMap is defined twice: proof the link was read.
	if err == nil || !strings.Contains(err.Error(), "defined twice") {
		t.Fatalf("want the in-repository link read (and so a duplicate), got %v", err)
	}
}

// agent.yaml values files are relative to the repository tree and must stay in it.
func TestLoadValuesFileInStaysInsideTheTree(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside.yaml")
	if err := os.WriteFile(outside, []byte("leaked: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "values.yaml"), []byte("ok: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlink(t, outside, filepath.Join(repo, "linked.yaml"))

	if v, err := LoadValuesFileIn(repo, "values.yaml"); err != nil || v["ok"] != true {
		t.Fatalf("a values file inside the tree must load: %v %v", v, err)
	}
	for _, rel := range []string{"linked.yaml", filepath.Join("..", filepath.Base(filepath.Dir(outside)), "outside.yaml"), outside} {
		if v, err := LoadValuesFileIn(repo, rel); err == nil {
			t.Fatalf("%s leads out of the tree and was read: %v", rel, v)
		}
	}
}
