package runtime

import (
	"strings"
	"testing"

	"github.com/podcd/podcd/pkg/model"
)

func TestCheckOwnership(t *testing.T) {
	running := []model.ContainerStatus{{Name: "c", State: "running"}}
	state := model.ActualState{Apps: map[string]model.ActualApp{
		// Evidence that agrees: no conflict.
		"managed":  {Name: "managed", Managed: true, UnitFile: "/units/podcd-managed.kube", Containers: running},
		"byhand":   {Name: "byhand", UnitFile: "/units/podcd-byhand.kube"},
		"labelled": {Name: "labelled", Containers: running},
		// A unit without podcd's header, and containers that carry podcd's labels.
		"headerless": {Name: "headerless", UnitFile: "/units/podcd-headerless.kube", Containers: running},
		// A unit named after file, whose header names header; the containers labelled file have no unit of their own.
		"header": {Name: "header", Managed: true, UnitFile: "/units/podcd-file.kube", Conflict: "two unit files"},
		"file":   {Name: "file", Containers: running},
		// The same, with no container labelled for the file's name: nothing disagrees.
		"renamed": {Name: "renamed", Managed: true, UnitFile: "/units/podcd-oldname.kube"},
		// The same, where the containers labelled for the file's name have a unit of their own.
		"twin": {Name: "twin", Managed: true, UnitFile: "/units/podcd-own.kube"},
		"own":  {Name: "own", Managed: true, UnitFile: "/elsewhere/podcd-own.kube", Containers: running},
	}}
	CheckOwnership(state)

	for _, name := range []string{"managed", "byhand", "labelled", "renamed", "twin", "own"} {
		if c := state.Apps[name].Conflict; c != "" {
			t.Errorf("%s: want no conflict, got %q", name, c)
		}
	}
	if c := state.Apps["headerless"].Conflict; c != "ownership conflict: unit /units/podcd-headerless.kube has no podcd header, but containers labelled headerless are podcd's" {
		t.Errorf("headerless: got %q", c)
	}
	why := "ownership conflict: the header of unit /units/podcd-file.kube mentions header, but its file name and the containers' labels say file"
	if c := state.Apps["file"].Conflict; c != why {
		t.Errorf("file: got %q", c)
	}
	if c := state.Apps["header"].Conflict; c != "two unit files; "+why {
		t.Errorf("header: want the conflict it had kept and this one added, got %q", c)
	}
	if !strings.HasPrefix(why, "ownership conflict") || state.Apps["labelled"].Unverified() != true || state.Apps["file"].Unverified() {
		t.Errorf("only labels: unverified; labels and a unit that disagrees: a conflict")
	}
}
