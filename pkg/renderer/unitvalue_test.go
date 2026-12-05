package renderer

import (
	"strings"
	"testing"

	"github.com/podcd/podcd/pkg/model"
)

// A Network's dns entries and options come from Git; a newline in any of them is refused.
func TestRenderNetworkRefusesNewlinesInDNSAndOptions(t *testing.T) {
	r := &Renderer{UnitDir: "/units"}
	for name, net := range map[string]model.Network{
		"option value": {Name: "backend", Options: map[string]string{"mtu": "1400\nInjected=1"}},
		"option key":   {Name: "backend", Options: map[string]string{"mtu\nInjected": "1"}},
		"dns entry":    {Name: "backend", DNS: []string{"10.0.0.53\nInjected=1"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := r.RenderNetwork(net)
			if err == nil || !strings.Contains(err.Error(), "newline") {
				t.Fatalf("want a newline error for the %s, got %v", name, err)
			}
		})
	}
}
