package cli

import (
	"fmt"
	"io"
	"os"
)

// rings and square are the podcd mark, drawn from its geometry in braille dots for a terminal cell 2.4 times as tall
// as wide: the two rings and links, then the square with its rounded corners.
var rings = []string{
	"⠀⠀⠀⠀⠀⣀⠀⠀⠀⠀⠀⠀⠀⠀⠀⠀⠀⣀⠀⠀⠀⠀⠀⠀⠀⠀⠀⠀",
	"⠀⣠⣶⣿⣿⣿⣿⣿⣶⣄⠀⠀⠀⣠⣶⣿⣿⣿⣿⣿⣶⣄⠀⠀⠀⠀⠀⠀",
	"⢰⣿⣿⡟⠉⠉⠉⢻⣿⣿⣶⣶⣶⣿⣿⡟⠉⠉⠉⢻⣿⣿⣶⣶⣶⣶⣶⣶",
	"⠸⣿⣿⣧⣀⣀⣀⣼⣿⣿⠿⠿⠿⣿⣿⣧⣀⣀⣀⣼⣿⣿⠿⠿⠿⠿⠿⠿",
	"⠀⠙⠿⣿⣿⣿⣿⣿⠿⠋⠀⠀⠀⠙⠿⣿⣿⣿⣿⣿⠿⠋⠀⠀⠀⠀⠀⠀",
	"⠀⠀⠀⠀⠀⠉⠀⠀⠀⠀⠀⠀⠀⠀⠀⠀⠀⠉⠀⠀⠀⠀⠀⠀⠀⠀⠀⠀",
}

var square = []string{
	"⣰⣾⣿⣿⣿⣿⣿⣿⣿⣿⣿⣿⣷⣆",
	"⣿⣿⣿⣿⣿⣿⣿⣿⣿⣿⣿⣿⣿⣿",
	"⣿⣿⣿⣿⣿⣿⣿⣿⣿⣿⣿⣿⣿⣿",
	"⣿⣿⣿⣿⣿⣿⣿⣿⣿⣿⣿⣿⣿⣿",
	"⣿⣿⣿⣿⣿⣿⣿⣿⣿⣿⣿⣿⣿⣿",
	"⠹⢿⣿⣿⣿⣿⣿⣿⣿⣿⣿⣿⡿⠏",
}

// blue is the mark's #2d81ff as a 24-bit foreground colour.
const blue, reset = "\x1b[38;2;45;129;255m", "\x1b[0m"

// printBanner writes the mark and the version once the agent is set up, before it runs; nothing with JSON logs, which
// stay one document per line. The square is blue on a terminal, unless NO_COLOR is set.
func printBanner(w io.Writer, logFormat string) {
	if logFormat == "json" {
		return
	}
	colour := isTerminal(w) && os.Getenv("NO_COLOR") == ""
	for i, r := range rings {
		line := r + square[i]
		if colour {
			line = r + blue + square[i] + reset
		}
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
