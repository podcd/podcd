package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// status lists, beside a network, the containers on it that are not podcd's: they hold it.
func TestStatusListsTheContainersOnANetworkThatAreNotPodcds(t *testing.T) {
	h := newFakeHost(t, hostWith("api"))
	h.reply("podman.ps", `[{"Id":"1","Names":["stray"],"State":"running","Networks":["front"],"Labels":{}}]`)
	if err := os.MkdirAll(h.unitDir(), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.unitDir(), "podcd-front.network"), []byte("[Network]\nNetworkName=front\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, _ := run(t, "status"); !strings.Contains(out, "(attached, not podcd's: stray)") {
		t.Errorf("want the container beside front, got:\n%s", out)
	}
}

// status prints each network the last pass left as it is, with why, as podcd plan does.
func TestStatusPrintsTheNetworksAPassLeft(t *testing.T) {
	var b strings.Builder
	printRetained(&b, map[string]string{"front": "kept: no longer needed by anything in Git, but application api on this host still uses it", "back": "held: why"})
	if want := "  = network back - held: why\n  = network front - kept: no longer needed by anything in Git, but application api on this host still uses it\n"; b.String() != want {
		t.Errorf("want\n%s\ngot\n%s", want, b.String())
	}
}
