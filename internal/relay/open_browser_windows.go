//go:build windows

package relay

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var (
	shell32DLL         = syscall.NewLazyDLL("shell32.dll")
	user32BrowserDLL   = syscall.NewLazyDLL("user32.dll")
	advapi32BrowserDLL = syscall.NewLazyDLL("advapi32.dll")

	procShellExecuteW              = shell32DLL.NewProc("ShellExecuteW")
	procEnumWindows                = user32BrowserDLL.NewProc("EnumWindows")
	procIsWindowVisible            = user32BrowserDLL.NewProc("IsWindowVisible")
	procGetWindowTextLengthW       = user32BrowserDLL.NewProc("GetWindowTextLengthW")
	procGetWindowThreadProcessId   = user32BrowserDLL.NewProc("GetWindowThreadProcessId")
	procOpenClipboard              = user32BrowserDLL.NewProc("OpenClipboard")
	procEmptyClipboard             = user32BrowserDLL.NewProc("EmptyClipboard")
	procSetClipboardData           = user32BrowserDLL.NewProc("SetClipboardData")
	procCloseClipboard             = user32BrowserDLL.NewProc("CloseClipboard")
	procOpenProcess                = kernel32DLL.NewProc("OpenProcess")
	procQueryFullProcessImageNameW = kernel32DLL.NewProc("QueryFullProcessImageNameW")
	procCloseHandle                = kernel32DLL.NewProc("CloseHandle")
	procGlobalAlloc                = kernel32DLL.NewProc("GlobalAlloc")
	procGlobalLock                 = kernel32DLL.NewProc("GlobalLock")
	procGlobalUnlock               = kernel32DLL.NewProc("GlobalUnlock")
	procGlobalFree                 = kernel32DLL.NewProc("GlobalFree")
	procRtlMoveMemory              = kernel32DLL.NewProc("RtlMoveMemory")
	procBrowserRegQueryValueExW    = advapi32BrowserDLL.NewProc("RegQueryValueExW")
)

const (
	swShowNormal                   = 1
	processQueryLimitedInformation = 0x1000
	cfUnicodeText                  = 13
	gmemMoveable                   = 0x0002
)

var (
	enumBrowserMu     sync.Mutex
	enumBrowserOnce   sync.Once
	enumBrowserCB     uintptr
	enumBrowserResult *BrowserInfo
)

func initEnumBrowserCallback() {
	enumBrowserOnce.Do(func() {
		enumBrowserCB = syscall.NewCallback(func(hwnd uintptr, _ uintptr) uintptr {
			vis, _, _ := procIsWindowVisible.Call(hwnd)
			if vis == 0 {
				return 1 // continue
			}
			titleLen, _, _ := procGetWindowTextLengthW.Call(hwnd)
			if titleLen == 0 {
				return 1 // skip untitled helper windows
			}

			var pid uint32
			procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
			if pid == 0 {
				return 1
			}

			exePath, ok := queryProcessImagePath(pid)
			if !ok {
				return 1
			}

			if browser, matched := MatchKnownBrowserExe(exePath); matched {
				b := browser
				enumBrowserResult = &b
				return 0 // stop at first (top-most Z-order / most recently used) browser
			}
			return 1
		})
	})
}

func queryProcessImagePath(pid uint32) (string, bool) {
	hProc, _, _ := procOpenProcess.Call(processQueryLimitedInformation, 0, uintptr(pid))
	if hProc == 0 {
		return "", false
	}
	defer procCloseHandle.Call(hProc)

	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	ret, _, _ := procQueryFullProcessImageNameW.Call(
		hProc,
		0,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&size)),
	)
	if ret == 0 || size == 0 {
		return "", false
	}
	return syscall.UTF16ToString(buf[:size]), true
}

// DetectLastActiveBrowser returns the most recently used (highest Z-order) visible browser window.
func DetectLastActiveBrowser() *BrowserInfo {
	initEnumBrowserCallback()

	enumBrowserMu.Lock()
	defer enumBrowserMu.Unlock()

	enumBrowserResult = nil
	procEnumWindows.Call(enumBrowserCB, 0)
	if enumBrowserResult == nil {
		return nil
	}
	res := *enumBrowserResult
	return &res
}

const installedBrowsersCacheTTL = 60 * time.Second

var (
	installedBrowsersMu    sync.RWMutex
	installedBrowsersCache []BrowserInfo
	installedBrowsersAt    time.Time
)

// detectInstalledBrowsersCached caches the registry/filesystem browser scan for 60s
// so repeated tray right-clicks do not re-stat dozens of paths on the UI thread.
func detectInstalledBrowsersCached() []BrowserInfo {
	installedBrowsersMu.RLock()
	if !installedBrowsersAt.IsZero() && time.Since(installedBrowsersAt) < installedBrowsersCacheTTL {
		cached := append([]BrowserInfo(nil), installedBrowsersCache...)
		installedBrowsersMu.RUnlock()
		return cached
	}
	installedBrowsersMu.RUnlock()

	found := scanInstalledBrowsers()

	installedBrowsersMu.Lock()
	installedBrowsersCache = append([]BrowserInfo(nil), found...)
	installedBrowsersAt = time.Now()
	installedBrowsersMu.Unlock()
	return found
}

// DetectBrowsers returns both the most recently active browser (live via EnumWindows)
// and the merged list of installed browsers (using the 60s cached registry/disk scan)
// with only a single EnumWindows walk.
func DetectBrowsers() (*BrowserInfo, []BrowserInfo) {
	last := DetectLastActiveBrowser()
	return last, MergeBrowsers(last, detectInstalledBrowsersCached())
}

// DetectInstalledBrowsers returns installed Windows browsers (plus any currently running browser).
func DetectInstalledBrowsers() []BrowserInfo {
	_, merged := DetectBrowsers()
	return merged
}

func scanInstalledBrowsers() []BrowserInfo {
	programFiles := os.Getenv("ProgramFiles")
	programFilesX86 := os.Getenv("ProgramFiles(x86)")
	localAppData := os.Getenv("LOCALAPPDATA")

	candidatePaths := map[string][]string{
		"chrome": {
			filepath.Join(programFiles, "Google", "Chrome", "Application", "chrome.exe"),
			filepath.Join(programFilesX86, "Google", "Chrome", "Application", "chrome.exe"),
			filepath.Join(localAppData, "Google", "Chrome", "Application", "chrome.exe"),
		},
		"edge": {
			filepath.Join(programFilesX86, "Microsoft", "Edge", "Application", "msedge.exe"),
			filepath.Join(programFiles, "Microsoft", "Edge", "Application", "msedge.exe"),
			filepath.Join(localAppData, "Microsoft", "Edge", "Application", "msedge.exe"),
		},
		"firefox": {
			filepath.Join(programFiles, "Mozilla Firefox", "firefox.exe"),
			filepath.Join(programFilesX86, "Mozilla Firefox", "firefox.exe"),
			filepath.Join(localAppData, "Mozilla Firefox", "firefox.exe"),
		},
		"brave": {
			filepath.Join(programFiles, "BraveSoftware", "Brave-Browser", "Application", "brave.exe"),
			filepath.Join(programFilesX86, "BraveSoftware", "Brave-Browser", "Application", "brave.exe"),
			filepath.Join(localAppData, "BraveSoftware", "Brave-Browser", "Application", "brave.exe"),
		},
		"opera": {
			filepath.Join(localAppData, "Programs", "Opera", "opera.exe"),
			filepath.Join(programFiles, "Opera", "opera.exe"),
		},
		"vivaldi": {
			filepath.Join(localAppData, "Vivaldi", "Application", "vivaldi.exe"),
			filepath.Join(programFiles, "Vivaldi", "Application", "vivaldi.exe"),
		},
		"arc": {
			filepath.Join(localAppData, "Arc", "Application", "arc.exe"),
		},
		"zen": {
			filepath.Join(programFiles, "Zen Browser", "zen.exe"),
			filepath.Join(localAppData, "Zen Browser", "zen.exe"),
		},
	}

	var found []BrowserInfo
	for _, def := range knownBrowsers {
		var resolvedPath string
		for _, exe := range def.ExeNames {
			if regPath := lookupAppPathRegistry(exe); isRegularFile(regPath) {
				resolvedPath = regPath
				break
			}
		}
		if resolvedPath == "" {
			for _, p := range candidatePaths[def.ID] {
				if isRegularFile(p) {
					resolvedPath = p
					break
				}
			}
		}
		if resolvedPath != "" {
			found = append(found, BrowserInfo{
				ID:   def.ID,
				Name: def.Name,
				Path: resolvedPath,
			})
		}
	}

	return found
}

func lookupAppPathRegistry(exeName string) string {
	subKey := `SOFTWARE\Microsoft\Windows\CurrentVersion\App Paths\` + exeName
	subKeyPtr, err := syscall.UTF16PtrFromString(subKey)
	if err != nil {
		return ""
	}
	roots := []syscall.Handle{syscall.HKEY_CURRENT_USER, syscall.HKEY_LOCAL_MACHINE}
	for _, root := range roots {
		var hKey syscall.Handle
		if err := syscall.RegOpenKeyEx(root, subKeyPtr, 0, syscall.KEY_QUERY_VALUE, &hKey); err != nil {
			continue
		}
		var valType uint32
		var dataLen uint32
		ret, _, _ := procBrowserRegQueryValueExW.Call(
			uintptr(hKey),
			0, // default value
			0,
			uintptr(unsafe.Pointer(&valType)),
			0,
			uintptr(unsafe.Pointer(&dataLen)),
		)
		if ret != 0 || dataLen < 2 || dataLen > 4096 {
			_ = syscall.RegCloseKey(hKey)
			continue
		}
		buf := make([]uint16, dataLen/2+1)
		ret, _, _ = procBrowserRegQueryValueExW.Call(
			uintptr(hKey),
			0,
			0,
			uintptr(unsafe.Pointer(&valType)),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(unsafe.Pointer(&dataLen)),
		)
		_ = syscall.RegCloseKey(hKey)
		if ret == 0 {
			val := strings.Trim(strings.TrimSpace(syscall.UTF16ToString(buf)), `"`)
			if val != "" {
				return val
			}
		}
	}
	return ""
}

func isRegularFile(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}

// OpenURLInBrowser opens targetURL in browserPath when provided; when browserPath is empty,
// it opens in the most recently active browser window and falls back to the OS default browser.
func OpenURLInBrowser(targetURL, browserPath string) error {
	cleanURL, err := ValidateBrowserURL(targetURL)
	if err != nil {
		return err
	}

	exePath := strings.TrimSpace(browserPath)
	if exePath == "" {
		if last := DetectLastActiveBrowser(); last != nil && isRegularFile(last.Path) {
			exePath = last.Path
		}
	}

	if exePath != "" {
		if !isRegularFile(exePath) {
			return fmt.Errorf("browser executable not found: %s", exePath)
		}
		cmd := exec.Command(exePath, cleanURL)
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("launching browser %s: %w", filepath.Base(exePath), err)
		}
		_ = cmd.Process.Release()
		return nil
	}

	return OpenURLInDefaultBrowser(cleanURL)
}

// OpenURLInDefaultBrowser opens targetURL using the system default Windows handler.
func OpenURLInDefaultBrowser(targetURL string) error {
	cleanURL, err := ValidateBrowserURL(targetURL)
	if err != nil {
		return err
	}
	openPtr, err := syscall.UTF16PtrFromString("open")
	if err == nil {
		urlPtr, urlErr := syscall.UTF16PtrFromString(cleanURL)
		if urlErr == nil {
			ret, _, _ := procShellExecuteW.Call(
				0,
				uintptr(unsafe.Pointer(openPtr)),
				uintptr(unsafe.Pointer(urlPtr)),
				0,
				0,
				swShowNormal,
			)
			runtime.KeepAlive(openPtr)
			runtime.KeepAlive(urlPtr)
			// ShellExecuteW returns > 32 on success.
			if ret > 32 {
				return nil
			}
		}
	}
	return exec.Command("rundll32", "url.dll,FileProtocolHandler", cleanURL).Start()
}

func openBrowser(targetURL string) error {
	return OpenURLInBrowser(targetURL, "")
}

// CopyToClipboard copies UTF-8 text to the Windows system clipboard using CF_UNICODETEXT.
func CopyToClipboard(text string) error {
	u16, err := syscall.UTF16FromString(text)
	if err != nil {
		return fmt.Errorf("encoding clipboard text: %w", err)
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	var opened bool
	for i := 0; i < 10; i++ {
		ret, _, _ := procOpenClipboard.Call(0)
		if ret != 0 {
			opened = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !opened {
		return fmt.Errorf("could not open Windows clipboard (in use by another application)")
	}
	defer procCloseClipboard.Call()

	if ret, _, _ := procEmptyClipboard.Call(); ret == 0 {
		return fmt.Errorf("failed to clear Windows clipboard")
	}

	byteLen := uintptr(len(u16) * 2)
	hMem, _, _ := procGlobalAlloc.Call(gmemMoveable, byteLen)
	if hMem == 0 {
		return fmt.Errorf("failed to allocate clipboard memory")
	}

	ptr, _, _ := procGlobalLock.Call(hMem)
	if ptr == 0 {
		procGlobalFree.Call(hMem)
		return fmt.Errorf("failed to lock clipboard memory")
	}

	procRtlMoveMemory.Call(ptr, uintptr(unsafe.Pointer(&u16[0])), byteLen)
	runtime.KeepAlive(u16)
	procGlobalUnlock.Call(hMem)

	if ret, _, _ := procSetClipboardData.Call(cfUnicodeText, hMem); ret == 0 {
		procGlobalFree.Call(hMem)
		return fmt.Errorf("failed to write text to Windows clipboard")
	}
	// Ownership of hMem transfers to Windows on SetClipboardData success; do not free.
	return nil
}
