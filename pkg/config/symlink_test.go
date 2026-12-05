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
	if err := os.MkdirAll(filepath.Join(repo, "shared"), 0o750); err != nil {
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

// With path: set, a link from the subdirectory to a shared file elsewhere in the checkout still loads.
func TestLoadTreeInFollowsLinksToTheRestOfTheCheckout(t *testing.T) {
	checkout := t.TempDir()
	for _, d := range []string{"shared", filepath.Join("hosts", "prod")} {
		if err := os.MkdirAll(filepath.Join(checkout, d), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(checkout, "shared", "cm.txt"), []byte(symlinkedConfigMap), 0o600); err != nil {
		t.Fatal(err)
	}
	symlink(t, filepath.Join("..", "..", "shared", "cm.txt"), filepath.Join(checkout, "hosts", "prod", "cm.yaml"))
	ix := NewIndex()
	if err := ix.LoadTreeIn("infra", checkout, filepath.Join("hosts", "prod")); err != nil {
		t.Fatal(err)
	}
	if _, ok := ix.ConfigMaps["linked"]; !ok {
		t.Fatalf("the shared ConfigMap was not loaded: %v", ix.ConfigMaps)
	}
}

// A path: component that Git turned into a symlink must not lead out of the checkout.
func TestLoadTreeInRefusesASymlinkedSubdirectory(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "cm.yaml"), []byte(symlinkedConfigMap), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "values.yaml"), []byte("leaked: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	checkout := t.TempDir()
	symlink(t, outside, filepath.Join(checkout, "deploy"))

	ix := NewIndex()
	if err := ix.LoadTreeIn("infra", checkout, "deploy"); err == nil {
		t.Fatalf("a symlinked path: directory was walked: %d ConfigMap(s)", len(ix.ConfigMaps))
	}
	if v, err := LoadValuesFileIn(checkout, filepath.Join("deploy", "values.yaml")); err == nil {
		t.Fatalf("a values file behind a symlinked directory was read: %v", v)
	}
}
