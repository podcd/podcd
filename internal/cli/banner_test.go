package cli

import (
	"strings"
	"testing"
)

func TestTheBannerShowsTheMarkAndTheVersion(t *testing.T) {
	var b strings.Builder
	printBanner(&b, "text")
	out := b.String()
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != len(rings) || !strings.Contains(lines[2], versionString()) || !strings.HasPrefix(lines[0], rings[0]+square[0]) {
		t.Fatalf("banner:\n%s", out)
	}
	if strings.Contains(out, "\x1b") {
		t.Fatalf("colour written to something that is not a terminal:\n%q", out)
	}
}

// JSON logs stay one JSON document per line.
func TestNoBannerWithJSONLogs(t *testing.T) {
	var b strings.Builder
	printBanner(&b, "json")
	if b.Len() != 0 {
		t.Fatalf("banner with json logs:\n%s", b.String())
	}
}
