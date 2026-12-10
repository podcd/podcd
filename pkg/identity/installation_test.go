package identity

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func TestEnsureCreatesOnceAndKeeps(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state") // not there yet
	a, err := EnsureInstallationID(dir)
	if err != nil || !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(a) {
		t.Fatalf("%q %v", a, err)
	}
	b, _ := EnsureInstallationID(dir)
	if a != b {
		t.Fatalf("changed: %s then %s", a, b)
	}
	if fi, err := os.Stat(filepath.Join(dir, InstallationFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v %v", fi, err)
	}
}

func TestLoadWithoutAFileIsNotExist(t *testing.T) {
	if _, err := LoadInstallationID(t.TempDir()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("want fs.ErrNotExist, got %v", err)
	}
}

func TestResetWritesANewID(t *testing.T) {
	dir := t.TempDir()
	a, _ := EnsureInstallationID(dir)
	b, err := ResetInstallationID(dir)
	if err != nil || a == b {
		t.Fatalf("%s %s %v", a, b, err)
	}
	if c, _ := LoadInstallationID(dir); c != b {
		t.Fatalf("load after reset: %s", c)
	}
}

// A bad file is reported, never replaced: a new ID would be a new host to the hub.
func TestABadFileIsReportedNotReplaced(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, InstallationFile)
	if err := os.WriteFile(path, []byte("not-an-id\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureInstallationID(dir); !errors.Is(err, ErrBadInstallationID) {
		t.Fatalf("want ErrBadInstallationID, got %v", err)
	}
	if b, _ := os.ReadFile(path); string(b) != "not-an-id\n" {
		t.Fatal("the bad file was replaced")
	}
}

func TestAnUnwritableStateDirIsAnError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil { //nolint:gosec // a directory made read-only so the file cannot be created
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // restored for cleanup
	if _, err := EnsureInstallationID(dir); err == nil {
		t.Fatal("want an error")
	}
}
