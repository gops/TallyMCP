//go:build !windows

package relay

import (
	"os/exec"
	"runtime"
)

func openBrowser(targetURL string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", targetURL).Start()
	}
	return exec.Command("xdg-open", targetURL).Start()
}
