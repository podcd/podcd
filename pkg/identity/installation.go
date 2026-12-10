package identity

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/podcd/podcd/internal/atomicfile"
)

// InstallationFile holds this installation's ID in the state directory. It is not in state.json, which is safe to
// delete: the ID is what a fleet hub keys a host's record on.
const InstallationFile = "installation-id"

// ErrBadInstallationID: the installation-id file holds something other than an ID.
var ErrBadInstallationID = errors.New("installation-id holds no valid ID (32 lowercase hex characters); run `podcd identity reset`")

var installationID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// LoadInstallationID reads the installation ID: fs.ErrNotExist when there is none yet.
func LoadInstallationID(stateDir string) (string, error) {
	path := filepath.Join(stateDir, InstallationFile)
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(b))
	if !installationID.MatchString(id) {
		return "", fmt.Errorf("%s: %w", path, ErrBadInstallationID)
	}
	return id, nil
}

// EnsureInstallationID reads the installation ID, creating one when there is none. A bad file is reported, never
// replaced: a new ID makes the host a new one to the hub.
func EnsureInstallationID(stateDir string) (string, error) {
	id, err := LoadInstallationID(stateDir)
	if errors.Is(err, fs.ErrNotExist) {
		return ResetInstallationID(stateDir)
	}
	return id, err
}

// ResetInstallationID writes a new random 128-bit installation ID, replacing any.
func ResetInstallationID(stateDir string) (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	id := hex.EncodeToString(b)
	if err := atomicfile.Write(filepath.Join(stateDir, InstallationFile), []byte(id+"\n"), 0o600); err != nil {
		return "", err
	}
	return id, nil
}
