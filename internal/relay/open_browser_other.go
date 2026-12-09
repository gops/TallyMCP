//go:build !windows

package relay

import (
	"fmt"
	"os/exec"
	"runtime"
	"strings"
)

// DetectLastActiveBrowser returns nil on non-Windows platforms.
func DetectLastActiveBrowser() *BrowserInfo {
	return nil
}

// DetectBrowsers returns nil, nil on non-Windows platforms.
func DetectBrowsers() (*BrowserInfo, []BrowserInfo) {
	return nil, nil
}

// DetectInstalledBrowsers returns nil on non-Windows platforms.
func DetectInstalledBrowsers() []BrowserInfo {
	return nil
}

// OpenURLInBrowser opens targetURL in browserPath (if specified) or the OS default browser.
func OpenURLInBrowser(targetURL, browserPath string) error {
	cleanURL, err := ValidateBrowserURL(targetURL)
	if err != nil {
		return err
	}
	if strings.TrimSpace(browserPath) != "" {
		return exec.Command(strings.TrimSpace(browserPath), cleanURL).Start()
	}
	return OpenURLInDefaultBrowser(cleanURL)
}

// OpenURLInDefaultBrowser opens targetURL using the OS default browser handler.
func OpenURLInDefaultBrowser(targetURL string) error {
	cleanURL, err := ValidateBrowserURL(targetURL)
	if err != nil {
		return err
	}
	if runtime.GOOS == "darwin" {
		return exec.Command("open", cleanURL).Start()
	}
	return exec.Command("xdg-open", cleanURL).Start()
}

func openBrowser(targetURL string) error {
	return OpenURLInDefaultBrowser(targetURL)
}

// CopyToClipboard copies text to the clipboard on macOS/Linux when a clipboard utility is installed.
func CopyToClipboard(text string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("pbcopy")
	default:
		if p, err := exec.LookPath("wl-copy"); err == nil {
			cmd = exec.Command(p)
		} else if p, err := exec.LookPath("xclip"); err == nil {
			cmd = exec.Command(p, "-selection", "clipboard")
		} else if p, err := exec.LookPath("xsel"); err == nil {
			cmd = exec.Command(p, "--clipboard", "--input")
		} else {
			return fmt.Errorf("no clipboard utility found (install wl-copy, xclip, or xsel)")
		}
	}
	cmd.Stdin = strings.NewReader(text)
	return cmd.Run()
}
