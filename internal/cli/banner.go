package cli

import (
	"fmt"
	"io"
	"os"
	"strings"
)

// rings is the left of the podcd mark, its two rings and two links, drawn from the mark's geometry in braille dots
// for a terminal cell 2.4 times as tall as wide; block is the mark's square.
var rings = []string{
	"⠀⠀⠀⠀⠀⣀⠀⠀⠀⠀⠀⠀⠀⠀⠀⠀⠀⣀⠀⠀⠀⠀⠀⠀⠀⠀⠀⠀",
	"⠀⣠⣶⣿⣿⣿⣿⣿⣶⣄⠀⠀⠀⣠⣶⣿⣿⣿⣿⣿⣶⣄⠀⠀⠀⠀⠀⠀",
	"⢰⣿⣿⡟⠉⠉⠉⢻⣿⣿⣶⣶⣶⣿⣿⡟⠉⠉⠉⢻⣿⣿⣶⣶⣶⣶⣶⣶",
	"⠸⣿⣿⣧⣀⣀⣀⣼⣿⣿⠿⠿⠿⣿⣿⣧⣀⣀⣀⣼⣿⣿⠿⠿⠿⠿⠿⠿",
	"⠀⠙⠿⣿⣿⣿⣿⣿⠿⠋⠀⠀⠀⠙⠿⣿⣿⣿⣿⣿⠿⠋⠀⠀⠀⠀⠀⠀",
	"⠀⠀⠀⠀⠀⠉⠀⠀⠀⠀⠀⠀⠀⠀⠀⠀⠀⠉⠀⠀⠀⠀⠀⠀⠀⠀⠀⠀",
}

var block = strings.Repeat("\u2588", 14)

// blue is the mark's #2d81ff as a 24-bit foreground colour.
const blue, reset = "\x1b[38;2;45;129;255m", "\x1b[0m"

// printBanner writes the mark and the version when the agent starts; nothing with JSON logs, which stay one document
// per line. The square is blue on a terminal, unless NO_COLOR is set.
func printBanner(w io.Writer, logFormat string) {
	if logFormat == "json" {
		return
	}
	sq := block
	if isTerminal(w) && os.Getenv("NO_COLOR") == "" {
		sq = blue + block + reset
	}
	for i, r := range rings {
		line := r + sq
		if i == 2 {
			line += "   " + versionString()
		}
		fmt.Fprintln(w, line)
	}
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}
