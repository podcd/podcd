package cli

import (
	"strings"
	"testing"
)

func TestTheBannerShowsTheMarkAndTheVersion(t *testing.T) {
	var b strings.Builder
	printBanner(&b, "text")
	out := b.String()
	if !strings.Contains(out, versionString()) || !strings.Contains(out, "+-----+") {
		t.Fatalf("banner:\n%s", out)
	}
	for _, l := range strings.Split(out, "\n") {
		for _, r := range l {
			if r > 127 {
				t.Fatalf("non-ASCII %q in %q", r, l)
			}
		}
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
