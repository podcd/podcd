//go:build !unix

package subprocess

import "os/exec"

func killGroup(*exec.Cmd) {}
