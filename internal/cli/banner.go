package cli

import (
	"fmt"
	"io"
	"strings"
)

// mark is the podcd mark in ASCII: two rings, each an outer and an inner circle, two links, the block.
var mark = []string{
	`  .---.       .---.      +---------+`,
	` / .-. \     / .-. \     |         |`,
	`| (   ) |---| (   ) |----|         |`,
	` \ '-' /     \ '-' /     |         |`,
	`  '---'       '---'      +---------+`,
}

// printBanner writes the mark and the version when the agent starts; nothing with JSON logs, which stay one document
// per line.
func printBanner(w io.Writer, logFormat string) {
	if logFormat == "json" {
		return
	}
	lines := append([]string(nil), mark...)
	lines[2] += "   " + versionString()
	fmt.Fprintln(w, strings.Join(lines, "\n"))
}
