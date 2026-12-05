//go:build windows

package relay

import (
	"os/exec"
	"syscall"
	"unsafe"
)

var (
	shell32DLL        = syscall.NewLazyDLL("shell32.dll")
	procShellExecuteW = shell32DLL.NewProc("ShellExecuteW")
)

const swShowNormal = 1

func openBrowser(targetURL string) error {
	openPtr, err := syscall.UTF16PtrFromString("open")
	if err == nil {
		urlPtr, urlErr := syscall.UTF16PtrFromString(targetURL)
		if urlErr == nil {
			ret, _, _ := procShellExecuteW.Call(
				0,
				uintptr(unsafe.Pointer(openPtr)),
				uintptr(unsafe.Pointer(urlPtr)),
				0,
				0,
				swShowNormal,
			)
			// ShellExecuteW returns > 32 on success.
			if ret > 32 {
				return nil
			}
		}
	}
	return exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL).Start()
}
