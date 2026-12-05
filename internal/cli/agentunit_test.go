package cli

import (
	"strings"
	"testing"
)

// The config and envFile paths go into the agent unit; a newline in either is refused.
func TestAgentServiceRefusesNewlinesInPaths(t *testing.T) {
	for name, paths := range map[string][2]string{
		"config path": {"/etc/podcd/agent.yaml\nInjected=1", "/etc/podcd/agent.env"},
		"env file":    {"/etc/podcd/agent.yaml", "/etc/podcd/agent.env\nInjected=1"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := renderAgentService(paths[0], paths[1])
			if err == nil || !strings.Contains(err.Error(), "newline") {
				t.Fatalf("want a newline error for the %s, got %v", name, err)
			}
		})
	}
}
