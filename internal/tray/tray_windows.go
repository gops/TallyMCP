//go:build windows

package tray

import (
	"context"
	_ "embed"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

//go:embed icon.ico
var embeddedIconBytes []byte

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	user32   = syscall.NewLazyDLL("user32.dll")
	shell32  = syscall.NewLazyDLL("shell32.dll")

	procGetModuleHandleW         = kernel32.NewProc("GetModuleHandleW")
	procAttachConsole            = kernel32.NewProc("AttachConsole")
	procRegisterClassExW         = user32.NewProc("RegisterClassExW")
	procCreateWindowExW          = user32.NewProc("CreateWindowExW")
	procDefWindowProcW           = user32.NewProc("DefWindowProcW")
	procDestroyWindow            = user32.NewProc("DestroyWindow")
	procPostQuitMessage          = user32.NewProc("PostQuitMessage")
	procGetMessageW              = user32.NewProc("GetMessageW")
	procTranslateMessage         = user32.NewProc("TranslateMessage")
	procDispatchMessageW         = user32.NewProc("DispatchMessageW")
	procPostMessageW             = user32.NewProc("PostMessageW")
	procLoadIconW                = user32.NewProc("LoadIconW")
	procLoadImageW               = user32.NewProc("LoadImageW")
	procCreateIconFromResourceEx = user32.NewProc("CreateIconFromResourceEx")
	procCreatePopupMenu          = user32.NewProc("CreatePopupMenu")
	procAppendMenuW              = user32.NewProc("AppendMenuW")
	procDestroyMenu              = user32.NewProc("DestroyMenu")
	procTrackPopupMenu           = user32.NewProc("TrackPopupMenu")
	procGetCursorPos             = user32.NewProc("GetCursorPos")
	procSetForegroundWindow      = user32.NewProc("SetForegroundWindow")
	procMessageBoxW              = user32.NewProc("MessageBoxW")
	procShell_NotifyIconW        = shell32.NewProc("Shell_NotifyIconW")
	procShellExecuteW            = shell32.NewProc("ShellExecuteW")
)

const (
	WM_APP          = 0x8000
	WM_TRAYICON     = WM_APP + 1
	WM_COMMAND      = 0x0111
	WM_RBUTTONUP    = 0x0205
	WM_LBUTTONUP    = 0x0202
	WM_CLOSE        = 0x0010
	WM_DESTROY      = 0x0002
	WM_NULL         = 0x0000

	NIM_ADD         = 0x00000000
	NIM_MODIFY      = 0x00000001
	NIM_DELETE      = 0x00000002

	NIF_MESSAGE     = 0x00000001
	NIF_ICON        = 0x00000002
	NIF_TIP         = 0x00000004
	NIF_INFO        = 0x00000010

	NIIF_INFO       = 0x00000001
	NIIF_WARNING    = 0x00000002
	NIIF_ERROR      = 0x00000003

	MF_STRING       = 0x00000000
	MF_SEPARATOR    = 0x00000800
	MF_GRAYED       = 0x00000001
	MF_DISABLED     = 0x00000002
	MF_CHECKED      = 0x00000008
	MF_UNCHECKED    = 0x00000000
	MF_POPUP        = 0x00000010

	TPM_BOTTOMALIGN = 0x0020
	TPM_LEFTALIGN   = 0x0000
	TPM_RIGHTBUTTON = 0x0002

	IDI_APPLICATION = 32512
	IMAGE_ICON      = 1
	LR_DEFAULTSIZE  = 0x00000040
	LR_SHARED       = 0x00008000

	MB_OK           = 0x00000000
	MB_YESNO        = 0x00000004
	MB_ICONINFO     = 0x00000040
	MB_ICONQUESTION = 0x00000020
	MB_ICONERROR    = 0x00000010
	IDYES           = 6
	IDNO            = 7
)

const (
	idHeader          = 2001
	idPortStatus      = 2002
	idTallyStatus     = 2003
	idOpenDash        = 2004
	idOpenConfig      = 2005
	idToggleFirewall  = 2006
	idToggleAutoStart = 2007
	idCheckUpdate     = 2008
	idExit            = 2009
	idStartTally      = 2010
	id1ERPStatus       = 2011
	id1ERPLogin        = 2012
	id1ERPLogout       = 2013
	id1ERPLoginCopy    = 2014
	id1ERPLoginDefault = 2015
	id1ERPCopyActive   = 2016
	id1ERPCancelLogin  = 2017
	idUpdateStatus     = 2018
	idOpenLog          = 2019
	id1ERPBrowserBase  = 2100
	id1ERPBrowserMax   = 2120
)

type wndClassExW struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

type point struct {
	x int32
	y int32
}

type msg struct {
	hWnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      point
}

type notifyIconDataW struct {
	cbSize           uint32
	_                uint32
	hWnd             uintptr
	uID              uint32
	uFlags           uint32
	uCallbackMessage uint32
	_                uint32
	hIcon            uintptr
	szTip            [128]uint16
	dwState          uint32
	dwStateMask      uint32
	szInfo           [256]uint16
	uVersion         uint32
	szInfoTitle      [64]uint16
	dwInfoFlags      uint32
	guidItem         [16]byte
	hBalloonIcon     uintptr
}

var (
	currentAppCfg       Config
	currentHwnd         uintptr
	currentNID          notifyIconDataW
	trayMu              sync.Mutex
	login1ERPInProgress atomic.Bool
	login1ERPMu         sync.Mutex
	login1ERPActiveURL  string
	login1ERPCancel     context.CancelFunc
	login1ERPCancelled  atomic.Bool
	updateInProgress    atomic.Bool
	menuBrowsers        []BrowserOption
	menuLastBrowser     *BrowserOption
)

// AttachParentConsole attaches to the parent console if started from Command Prompt or PowerShell.
func AttachParentConsole() {
	procAttachConsole.Call(^uintptr(0))
}

func stringToUTF16Array128(s string) [128]uint16 {
	var arr [128]uint16
	u, _ := syscall.UTF16FromString(s)
	copy(arr[:], u)
	return arr
}

func stringToUTF16Array256(s string) [256]uint16 {
	var arr [256]uint16
	u, _ := syscall.UTF16FromString(s)
	copy(arr[:], u)
	return arr
}

func stringToUTF16Array64(s string) [64]uint16 {
	var arr [64]uint16
	u, _ := syscall.UTF16FromString(s)
	copy(arr[:], u)
	return arr
}

func openURL(targetURL string) {
	urlPtr, _ := syscall.UTF16PtrFromString(targetURL)
	openPtr, _ := syscall.UTF16PtrFromString("open")
	procShellExecuteW.Call(0, uintptr(unsafe.Pointer(openPtr)), uintptr(unsafe.Pointer(urlPtr)), 0, 0, 1)
}

func resolveDashboardURL(rawURL string) string {
	target := rawURL
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		target = "http://" + target
	}
	// Windows browsers fail on 0.0.0.0 directly. Map to localhost.
	target = strings.Replace(target, "://0.0.0.0:", "://localhost:", 1)
	target = strings.Replace(target, "://0.0.0.0", "://localhost", 1)
	return target
}

func loadAppIcon(hInstance uintptr) uintptr {
	// 1. Try loading icon resource embedded in the PE header (via rsrc .syso)
	hIcon, _, _ := procLoadImageW.Call(hInstance, 1, IMAGE_ICON, 0, 0, LR_DEFAULTSIZE|LR_SHARED)
	if hIcon != 0 {
		return hIcon
	}

	// 2. Try creating HICON directly from memory embedded icon bytes
	if len(embeddedIconBytes) > 22 {
		count := binary.LittleEndian.Uint16(embeddedIconBytes[4:6])
		if count > 0 {
			var bestOffset, bestSize uint32
			for i := 0; i < int(count); i++ {
				offset := 6 + i*16
				if offset+16 > len(embeddedIconBytes) {
					break
				}
				w := embeddedIconBytes[offset]
				bytesInRes := binary.LittleEndian.Uint32(embeddedIconBytes[offset+8 : offset+12])
				imgOffset := binary.LittleEndian.Uint32(embeddedIconBytes[offset+12 : offset+16])
				if (w == 32 || w == 16 || bestOffset == 0) && int(imgOffset+bytesInRes) <= len(embeddedIconBytes) {
					bestOffset = imgOffset
					bestSize = bytesInRes
					if w == 32 {
						break
					}
				}
			}

			if bestOffset > 0 && bestSize > 0 {
				subData := embeddedIconBytes[bestOffset : bestOffset+bestSize]
				hCreated, _, _ := procCreateIconFromResourceEx.Call(
					uintptr(unsafe.Pointer(&subData[0])),
					uintptr(bestSize),
					1, // TRUE = icon
					0x00030000,
					0, 0,
					0,
				)
				if hCreated != 0 {
					return hCreated
				}
			}
		}
	}

	// 3. Fallback to generic system icon
	fallback, _, _ := procLoadIconW.Call(0, IDI_APPLICATION)
	return fallback
}

func openFile(path string) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		absPath = path
	}
	pathPtr, _ := syscall.UTF16PtrFromString(absPath)
	openPtr, _ := syscall.UTF16PtrFromString("open")
	procShellExecuteW.Call(0, uintptr(unsafe.Pointer(openPtr)), uintptr(unsafe.Pointer(pathPtr)), 0, 0, 1)
}

// Notify displays a system tray balloon notification if the tray window is active.
func Notify(title, message string) {
	showTrayBalloonFlags(title, message, NIIF_INFO)
}

// NotifyError displays an error balloon notification if the tray window is active.
func NotifyError(title, message string) {
	showTrayBalloonFlags(title, message, NIIF_ERROR)
}

// UpdateTooltip updates the system tray icon hover tooltip if the tray window is active.
func UpdateTooltip(tip string) {
	updateTrayTooltip(tip)
}

func showTrayBalloon(title, msg string) {
	showTrayBalloonFlags(title, msg, NIIF_INFO)
}

func showTrayBalloonFlags(title, msg string, flags uint32) {
	trayMu.Lock()
	defer trayMu.Unlock()
	if currentHwnd == 0 {
		return
	}
	currentNID.uFlags = NIF_INFO
	currentNID.szInfoTitle = stringToUTF16Array64(title)
	currentNID.szInfo = stringToUTF16Array256(msg)
	currentNID.dwInfoFlags = flags
	procShell_NotifyIconW.Call(NIM_MODIFY, uintptr(unsafe.Pointer(&currentNID)))
}

func updateTrayTooltip(tip string) {
	trayMu.Lock()
	defer trayMu.Unlock()
	if currentHwnd == 0 {
		return
	}
	currentNID.uFlags = NIF_TIP
	currentNID.szTip = stringToUTF16Array128(tip)
	procShell_NotifyIconW.Call(NIM_MODIFY, uintptr(unsafe.Pointer(&currentNID)))
}

func restartApplication(hwnd uintptr, cfg Config) {
	if cfg.OnRestart != nil {
		if err := cfg.OnRestart(); err != nil {
			titlePtr, _ := syscall.UTF16PtrFromString("Tally MCP - Restart Failed")
			failPtr, _ := syscall.UTF16PtrFromString(fmt.Sprintf("Failed to restart automatically: %v\n\nPlease restart Tally MCP manually.", err))
			procMessageBoxW.Call(hwnd, uintptr(unsafe.Pointer(failPtr)), uintptr(unsafe.Pointer(titlePtr)), MB_OK|MB_ICONERROR)
			return
		}
		procPostMessageW.Call(hwnd, WM_CLOSE, 0, 0)
		return
	}

	// Fallback if no OnRestart callback is wired: trigger clean close
	procPostMessageW.Call(hwnd, WM_CLOSE, 0, 0)
}

func wndProc(hwnd uintptr, message uint32, wParam, lParam uintptr) uintptr {
	switch message {
	case WM_TRAYICON:
		if lParam == WM_RBUTTONUP || lParam == WM_LBUTTONUP {
			trayMu.Lock()
			cfg := currentAppCfg
			trayMu.Unlock()

			hMenu, _, _ := procCreatePopupMenu.Call()
			if hMenu == 0 {
				return 0
			}
			defer procDestroyMenu.Call(hMenu)

			headerText, _ := syscall.UTF16PtrFromString(fmt.Sprintf("🟢 Tally MCP Server (%s)", cfg.Version))
			procAppendMenuW.Call(hMenu, MF_STRING|MF_DISABLED|MF_GRAYED, idHeader, uintptr(unsafe.Pointer(headerText)))

			var portStatus string
			if cfg.PortChanged && cfg.OriginalPort > 0 {
				portStatus = fmt.Sprintf("📡 Port: %d (port %d was busy)", cfg.Port, cfg.OriginalPort)
			} else if cfg.Port > 0 {
				portStatus = fmt.Sprintf("📡 Port: %d (Active)", cfg.Port)
			} else {
				portStatus = "📡 Port: Active"
			}
			portText, _ := syscall.UTF16PtrFromString(portStatus)
			procAppendMenuW.Call(hMenu, MF_STRING|MF_DISABLED|MF_GRAYED, idPortStatus, uintptr(unsafe.Pointer(portText)))

			tallyText, _ := syscall.UTF16PtrFromString(fmt.Sprintf("🏢 Tally URL: %s", cfg.TallyURL))
			procAppendMenuW.Call(hMenu, MF_STRING|MF_DISABLED|MF_GRAYED, idTallyStatus, uintptr(unsafe.Pointer(tallyText)))

			startTallyText, _ := syscall.UTF16PtrFromString("▶️ Start Tally")
			procAppendMenuW.Call(hMenu, MF_STRING, idStartTally, uintptr(unsafe.Pointer(startTallyText)))

			if cfg.On1ERPLogin != nil || cfg.Get1ERPStatus != nil {
				procAppendMenuW.Call(hMenu, MF_SEPARATOR, 0, 0)

				var relayStatus RelayStatus
				if cfg.Get1ERPStatus != nil {
					relayStatus = cfg.Get1ERPStatus()
				}
				loginBusy := login1ERPInProgress.Load()

				relayStatusText, _ := syscall.UTF16PtrFromString(FormatRelayMenuStatus(relayStatus, loginBusy))
				procAppendMenuW.Call(hMenu, MF_STRING|MF_DISABLED|MF_GRAYED, id1ERPStatus, uintptr(unsafe.Pointer(relayStatusText)))
				runtime.KeepAlive(relayStatusText)

				if loginBusy {
					login1ERPMu.Lock()
					activeURL := login1ERPActiveURL
					login1ERPMu.Unlock()

					if activeURL != "" && cfg.CopyToClipboard != nil {
						copyActiveText, _ := syscall.UTF16PtrFromString("📋 Copy Active 1erp.work Login URL")
						procAppendMenuW.Call(hMenu, MF_STRING, id1ERPCopyActive, uintptr(unsafe.Pointer(copyActiveText)))
						runtime.KeepAlive(copyActiveText)
					} else {
						busyText, _ := syscall.UTF16PtrFromString("⏳ Logging in to 1erp.work...")
						procAppendMenuW.Call(hMenu, MF_STRING|MF_DISABLED|MF_GRAYED, id1ERPLogin, uintptr(unsafe.Pointer(busyText)))
						runtime.KeepAlive(busyText)
					}

					cancelText, _ := syscall.UTF16PtrFromString("✖️ Cancel 1erp.work Login")
					procAppendMenuW.Call(hMenu, MF_STRING, id1ERPCancelLogin, uintptr(unsafe.Pointer(cancelText)))
					runtime.KeepAlive(cancelText)
				} else if relayStatus.LoggedIn {
					if cfg.On1ERPLogout != nil {
						logoutText, _ := syscall.UTF16PtrFromString("🚪 Log out from 1erp.work")
						procAppendMenuW.Call(hMenu, MF_STRING, id1ERPLogout, uintptr(unsafe.Pointer(logoutText)))
						runtime.KeepAlive(logoutText)
					}
				} else if cfg.On1ERPLogin != nil {
					var (
						lastActive *BrowserOption
						installed  []BrowserOption
					)
					if cfg.ListBrowsers != nil {
						lastActive, installed = cfg.ListBrowsers()
					}
					maxBrowsers := id1ERPBrowserMax - id1ERPBrowserBase
					if len(installed) > maxBrowsers {
						installed = installed[:maxBrowsers]
					}
					trayMu.Lock()
					menuLastBrowser = lastActive
					menuBrowsers = append([]BrowserOption(nil), installed...)
					trayMu.Unlock()

					loginText, _ := syscall.UTF16PtrFromString(FormatLoginPrimaryLabel(lastActive))
					procAppendMenuW.Call(hMenu, MF_STRING, id1ERPLogin, uintptr(unsafe.Pointer(loginText)))
					runtime.KeepAlive(loginText)

					if cfg.CopyToClipboard != nil {
						copyURLText, _ := syscall.UTF16PtrFromString("📋 Copy 1erp.work Login URL")
						procAppendMenuW.Call(hMenu, MF_STRING, id1ERPLoginCopy, uintptr(unsafe.Pointer(copyURLText)))
						runtime.KeepAlive(copyURLText)
					}

					// Submenu: choose a specific browser (Chrome, Edge, Firefox, etc.), system default, or copy URL
					hBrowserMenu, _, _ := procCreatePopupMenu.Call()
					if hBrowserMenu != 0 {
						if lastActive != nil && lastActive.Name != "" {
							lastItemText, _ := syscall.UTF16PtrFromString(fmt.Sprintf("⭐ Last Used Browser (%s)", lastActive.Name))
							procAppendMenuW.Call(hBrowserMenu, MF_STRING, id1ERPLogin, uintptr(unsafe.Pointer(lastItemText)))
							runtime.KeepAlive(lastItemText)
							procAppendMenuW.Call(hBrowserMenu, MF_SEPARATOR, 0, 0)
						}
						for i, b := range installed {
							bText, _ := syscall.UTF16PtrFromString(fmt.Sprintf("Open in %s", b.Name))
							procAppendMenuW.Call(hBrowserMenu, MF_STRING, uintptr(id1ERPBrowserBase+i), uintptr(unsafe.Pointer(bText)))
							runtime.KeepAlive(bText)
						}
						if len(installed) > 0 {
							procAppendMenuW.Call(hBrowserMenu, MF_SEPARATOR, 0, 0)
						}
						defText, _ := syscall.UTF16PtrFromString("🖥️ System Default Browser")
						procAppendMenuW.Call(hBrowserMenu, MF_STRING, id1ERPLoginDefault, uintptr(unsafe.Pointer(defText)))
						runtime.KeepAlive(defText)

						if cfg.CopyToClipboard != nil {
							copySubText, _ := syscall.UTF16PtrFromString("📋 Copy Login URL (Manual)")
							procAppendMenuW.Call(hBrowserMenu, MF_STRING, id1ERPLoginCopy, uintptr(unsafe.Pointer(copySubText)))
							runtime.KeepAlive(copySubText)
						}

						subTitle, _ := syscall.UTF16PtrFromString("🌐 Log in via Browser")
						if r, _, _ := procAppendMenuW.Call(hMenu, MF_POPUP, hBrowserMenu, uintptr(unsafe.Pointer(subTitle))); r == 0 {
							procDestroyMenu.Call(hBrowserMenu)
						}
						runtime.KeepAlive(subTitle)
					}
				}
			}

			procAppendMenuW.Call(hMenu, MF_SEPARATOR, 0, 0)

			var dashMenuTitle string
			if cfg.Port > 0 {
				dashMenuTitle = fmt.Sprintf("🌐 Open Web Dashboard (:%d)", cfg.Port)
			} else {
				dashMenuTitle = "🌐 Open Web Dashboard"
			}
			dashText, _ := syscall.UTF16PtrFromString(dashMenuTitle)
			procAppendMenuW.Call(hMenu, MF_STRING, idOpenDash, uintptr(unsafe.Pointer(dashText)))

			cfgText, _ := syscall.UTF16PtrFromString("📄 Open config.yaml")
			procAppendMenuW.Call(hMenu, MF_STRING, idOpenConfig, uintptr(unsafe.Pointer(cfgText)))

			if cfg.LogPath != "" {
				logText, _ := syscall.UTF16PtrFromString("📋 Open Log File")
				procAppendMenuW.Call(hMenu, MF_STRING, idOpenLog, uintptr(unsafe.Pointer(logText)))
				runtime.KeepAlive(logText)
			}

			procAppendMenuW.Call(hMenu, MF_SEPARATOR, 0, 0)

			// Allow through Windows Firewall (use cached state so right-click never blocks on netsh.exe)
			fwFlags := uint32(MF_STRING)
			if IsFirewallRuleConfiguredCached() {
				fwFlags |= MF_CHECKED
			}
			fwText, _ := syscall.UTF16PtrFromString("🛡️ Allow through Windows Firewall")
			procAppendMenuW.Call(hMenu, uintptr(fwFlags), idToggleFirewall, uintptr(unsafe.Pointer(fwText)))

			// Start with Windows
			autoStartFlags := uint32(MF_STRING)
			if IsAutoStartEnabled() {
				autoStartFlags |= MF_CHECKED
			}
			autoStartText, _ := syscall.UTF16PtrFromString("🚀 Start with Windows")
			procAppendMenuW.Call(hMenu, uintptr(autoStartFlags), idToggleAutoStart, uintptr(unsafe.Pointer(autoStartText)))

			if cfg.GetUpdateStatus != nil {
				updStatus := cfg.GetUpdateStatus()
				updStatusText, _ := syscall.UTF16PtrFromString(FormatUpdateMenuStatus(updStatus))
				updFlags := uintptr(MF_STRING | MF_DISABLED | MF_GRAYED)
				if updStatus.State == "error" {
					updFlags = uintptr(MF_STRING)
				}
				procAppendMenuW.Call(hMenu, updFlags, idUpdateStatus, uintptr(unsafe.Pointer(updStatusText)))
				runtime.KeepAlive(updStatusText)
				updateTrayTooltip(FormatTrayTooltip(cfg, &updStatus))
			}

			updText, _ := syscall.UTF16PtrFromString("🔄 Check for Updates...")
			procAppendMenuW.Call(hMenu, MF_STRING, idCheckUpdate, uintptr(unsafe.Pointer(updText)))

			procAppendMenuW.Call(hMenu, MF_SEPARATOR, 0, 0)

			exitText, _ := syscall.UTF16PtrFromString("❌ Exit Tally MCP")
			procAppendMenuW.Call(hMenu, MF_STRING, idExit, uintptr(unsafe.Pointer(exitText)))

			var pt point
			procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
			procSetForegroundWindow.Call(hwnd)
			procTrackPopupMenu.Call(hMenu, TPM_BOTTOMALIGN|TPM_LEFTALIGN|TPM_RIGHTBUTTON, uintptr(pt.x), uintptr(pt.y), 0, hwnd, 0)
			procPostMessageW.Call(hwnd, WM_NULL, 0, 0)
			return 0
		}

	case WM_COMMAND:
		cmdID := int(wParam & 0xffff)
		trayMu.Lock()
		cfg := currentAppCfg
		trayMu.Unlock()

		switch cmdID {
		case idStartTally:
			go func() {
				if cfg.OnStartTally == nil {
					return
				}
				showTrayBalloon("Tally MCP", "Checking Tally and launching if stopped...")
				ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
				defer cancel()

				status, _, err := cfg.OnStartTally(ctx)
				titlePtr, _ := syscall.UTF16PtrFromString("Tally MCP - Start Tally")
				if err != nil {
					failPtr, _ := syscall.UTF16PtrFromString(fmt.Sprintf("Failed to start Tally: %v", err))
					procMessageBoxW.Call(hwnd, uintptr(unsafe.Pointer(failPtr)), uintptr(unsafe.Pointer(titlePtr)), MB_OK|MB_ICONERROR)
					return
				}
				if status == "already_running" {
					showTrayBalloon("Tally MCP", "Tally is already running and connected.")
				} else {
					showTrayBalloon("Tally MCP", "Tally started and connected successfully!")
				}
			}()

		case id1ERPLogin:
			trayMu.Lock()
			var lastBrowser *BrowserOption
			if menuLastBrowser != nil {
				b := *menuLastBrowser
				lastBrowser = &b
			}
			trayMu.Unlock()
			req := LoginRequest{Mode: LoginModeLastBrowser}
			if lastBrowser != nil {
				req.BrowserName = lastBrowser.Name
				req.BrowserPath = lastBrowser.Path
			}
			go start1ERPLogin(hwnd, cfg, req)

		case id1ERPLoginDefault:
			go start1ERPLogin(hwnd, cfg, LoginRequest{Mode: LoginModeDefaultBrowser})

		case id1ERPLoginCopy:
			go start1ERPLogin(hwnd, cfg, LoginRequest{Mode: LoginModeCopyURL})

		case id1ERPCopyActive:
			go func() {
				if cfg.CopyToClipboard == nil {
					return
				}
				login1ERPMu.Lock()
				activeURL := login1ERPActiveURL
				login1ERPMu.Unlock()
				if activeURL == "" {
					showTrayBalloon("1erp.work Login", "No active login URL is available right now.")
					return
				}
				if err := cfg.CopyToClipboard(activeURL); err != nil {
					titlePtr, _ := syscall.UTF16PtrFromString("Tally MCP - 1erp.work Login")
					failPtr, _ := syscall.UTF16PtrFromString(fmt.Sprintf("Failed to copy login URL: %v", err))
					procMessageBoxW.Call(hwnd, uintptr(unsafe.Pointer(failPtr)), uintptr(unsafe.Pointer(titlePtr)), MB_OK|MB_ICONERROR)
					return
				}
				showTrayBalloon("1erp.work Login", "Login URL copied to clipboard! Paste it into any browser to sign in.")
			}()

		case id1ERPCancelLogin:
			login1ERPMu.Lock()
			cancelFn := login1ERPCancel
			login1ERPMu.Unlock()
			if cancelFn != nil {
				login1ERPCancelled.Store(true)
				cancelFn()
				showTrayBalloon("1erp.work Login", "Cancelled pending 1erp.work login.")
			}

		case id1ERPLogout:
			go func() {
				if cfg.On1ERPLogout == nil || login1ERPInProgress.Load() {
					return
				}
				var accountInfo string
				if cfg.Get1ERPStatus != nil {
					if st := cfg.Get1ERPStatus(); st.UserEmail != "" {
						accountInfo = fmt.Sprintf(" (%s)", st.UserEmail)
					}
				}
				titlePtr, _ := syscall.UTF16PtrFromString("Tally MCP - 1erp.work")
				msgPtr, _ := syscall.UTF16PtrFromString(fmt.Sprintf("Disconnect this PC from 1erp.work%s and remove saved credentials?", accountInfo))
				res, _, _ := procMessageBoxW.Call(hwnd, uintptr(unsafe.Pointer(msgPtr)), uintptr(unsafe.Pointer(titlePtr)), MB_YESNO|MB_ICONQUESTION)
				if res != IDYES {
					return
				}

				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				if err := cfg.On1ERPLogout(ctx); err != nil {
					failPtr, _ := syscall.UTF16PtrFromString(fmt.Sprintf("Failed to log out from 1erp.work: %v", err))
					procMessageBoxW.Call(hwnd, uintptr(unsafe.Pointer(failPtr)), uintptr(unsafe.Pointer(titlePtr)), MB_OK|MB_ICONERROR)
					return
				}
				showTrayBalloon("1erp.work", "Logged out from 1erp.work. Cloud relay disconnected.")
			}()

		case idOpenDash:
			openURL(resolveDashboardURL(cfg.ListenURL))

		case idOpenConfig:
			if cfg.ConfigPath != "" {
				openFile(cfg.ConfigPath)
			} else {
				openFile("config.yaml")
			}

		case idOpenLog:
			if cfg.LogPath != "" {
				openFile(cfg.LogPath)
			}

		case idUpdateStatus:
			go func() {
				if cfg.GetUpdateStatus == nil {
					return
				}
				st := cfg.GetUpdateStatus()
				if st.State != "error" {
					return
				}
				titlePtr, _ := syscall.UTF16PtrFromString("Tally MCP - Auto-Update Error")
				detail := fmt.Sprintf("Auto-update to %s failed:\n\n%s", st.LatestVersion, st.LastError)
				if st.LatestVersion == "" {
					detail = fmt.Sprintf("Auto-update check failed:\n\n%s", st.LastError)
				}
				if cfg.LogPath != "" {
					detail += fmt.Sprintf("\n\nLog file: %s\n\nWould you like to open the log file?", cfg.LogPath)
					msgPtr, _ := syscall.UTF16PtrFromString(detail)
					res, _, _ := procMessageBoxW.Call(hwnd, uintptr(unsafe.Pointer(msgPtr)), uintptr(unsafe.Pointer(titlePtr)), MB_YESNO|MB_ICONERROR)
					if res == IDYES {
						openFile(cfg.LogPath)
					}
					return
				}
				msgPtr, _ := syscall.UTF16PtrFromString(detail)
				procMessageBoxW.Call(hwnd, uintptr(unsafe.Pointer(msgPtr)), uintptr(unsafe.Pointer(titlePtr)), MB_OK|MB_ICONERROR)
			}()

		case idToggleFirewall:
			go func() {
				titlePtr, _ := syscall.UTF16PtrFromString("Windows Firewall Configuration")
				if IsFirewallRuleConfigured() {
					msgPtr, _ := syscall.UTF16PtrFromString("Tally MCP is currently allowed through Windows Firewall.\n\nWould you like to remove the inbound firewall rule?")
					res, _, _ := procMessageBoxW.Call(hwnd, uintptr(unsafe.Pointer(msgPtr)), uintptr(unsafe.Pointer(titlePtr)), MB_YESNO|MB_ICONQUESTION)
					if res == IDYES {
						if err := RemoveFirewallRule(hwnd); err != nil {
							failPtr, _ := syscall.UTF16PtrFromString(fmt.Sprintf("Failed to remove firewall rule: %v", err))
							procMessageBoxW.Call(hwnd, uintptr(unsafe.Pointer(failPtr)), uintptr(unsafe.Pointer(titlePtr)), MB_OK|MB_ICONERROR)
						} else {
							showTrayBalloon("Tally MCP Firewall", "Inbound firewall rule for Tally MCP was removed.")
						}
					}
				} else {
					targetPort := cfg.Port
					if targetPort <= 0 {
						targetPort = 8080
					}
					prompt := fmt.Sprintf("Allow Tally MCP through Windows Firewall for TCP port range %d-%d?\n\nThis will open a Windows prompt to allow inbound connections so other devices on your LAN (or AI clients) can connect.", targetPort, targetPort+10)
					msgPtr, _ := syscall.UTF16PtrFromString(prompt)
					res, _, _ := procMessageBoxW.Call(hwnd, uintptr(unsafe.Pointer(msgPtr)), uintptr(unsafe.Pointer(titlePtr)), MB_YESNO|MB_ICONQUESTION)
					if res == IDYES {
						if err := ConfigureFirewallRule(hwnd, targetPort); err != nil {
							failPtr, _ := syscall.UTF16PtrFromString(fmt.Sprintf("Failed to configure firewall: %v", err))
							procMessageBoxW.Call(hwnd, uintptr(unsafe.Pointer(failPtr)), uintptr(unsafe.Pointer(titlePtr)), MB_OK|MB_ICONERROR)
						} else {
							showTrayBalloon("Tally MCP Firewall", fmt.Sprintf("Windows Firewall configured! LAN devices can now connect to Tally MCP on port %d.", targetPort))
						}
					}
				}
			}()

		case idToggleAutoStart:
			enabled := IsAutoStartEnabled()
			newState := !enabled
			if err := SetAutoStart(newState); err != nil {
				titlePtr, _ := syscall.UTF16PtrFromString("Tally MCP Startup Settings")
				msgPtr, _ := syscall.UTF16PtrFromString(fmt.Sprintf("Failed to update Windows startup settings: %v", err))
				procMessageBoxW.Call(hwnd, uintptr(unsafe.Pointer(msgPtr)), uintptr(unsafe.Pointer(titlePtr)), MB_OK|MB_ICONERROR)
			} else {
				if newState {
					showTrayBalloon("Tally MCP Startup", "Tally MCP will automatically start when you log into Windows.")
				} else {
					showTrayBalloon("Tally MCP Startup", "Tally MCP will no longer start with Windows.")
				}
			}

		case idCheckUpdate:
			go func() {
				if cfg.OnCheckUpdate == nil {
					return
				}
				if !updateInProgress.CompareAndSwap(false, true) {
					showTrayBalloon("Tally MCP Update", "An update check or installation is already in progress.")
					return
				}
				defer updateInProgress.Store(false)

				if cfg.OnCheckUpdate != nil {
					ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
					defer cancel()

					hasUpdate, newVer, notes, err := cfg.OnCheckUpdate(ctx)
					titlePtr, _ := syscall.UTF16PtrFromString("Tally MCP Update Check")
					if err != nil {
						msgPtr, _ := syscall.UTF16PtrFromString(fmt.Sprintf("Failed to check for updates: %v", err))
						procMessageBoxW.Call(hwnd, uintptr(unsafe.Pointer(msgPtr)), uintptr(unsafe.Pointer(titlePtr)), MB_OK|MB_ICONERROR)
						return
					}

					if !hasUpdate {
						msgPtr, _ := syscall.UTF16PtrFromString(fmt.Sprintf("You are running the latest version (%s). No updates available.", cfg.Version))
						procMessageBoxW.Call(hwnd, uintptr(unsafe.Pointer(msgPtr)), uintptr(unsafe.Pointer(titlePtr)), MB_OK|MB_ICONINFO)
						return
					}

					// User prompt: ask whether they want to download and install the update
					var prompt string
					cleanNotes := strings.TrimSpace(notes)
					if cleanNotes != "" {
						if len(cleanNotes) > 300 {
							cleanNotes = cleanNotes[:300] + "..."
						}
						prompt = fmt.Sprintf("A new version (%s) is available!\n\nRelease Notes:\n%s\n\nDo you want to download and install the same?", newVer, cleanNotes)
					} else {
						prompt = fmt.Sprintf("A new version (%s) is available!\n\nDo you want to download and install the same?", newVer)
					}

					msgPtr, _ := syscall.UTF16PtrFromString(prompt)
					res, _, _ := procMessageBoxW.Call(hwnd, uintptr(unsafe.Pointer(msgPtr)), uintptr(unsafe.Pointer(titlePtr)), MB_YESNO|MB_ICONQUESTION)
					if res != IDYES {
						return
					}

					if cfg.OnApplyUpdate == nil {
						openURL(fmt.Sprintf("https://github.com/%s/releases", cfg.GitHubRepo))
						return
					}

					// Notify that download is starting
					showTrayBalloon("Tally MCP Update", fmt.Sprintf("Downloading and installing %s in background...", newVer))
					updateTrayTooltip(fmt.Sprintf("Tally MCP (Downloading %s...)", newVer))

					applyCtx, applyCancel := context.WithTimeout(context.Background(), 10*time.Minute)
					defer applyCancel()

					var lastProgress time.Time
					applyErr := cfg.OnApplyUpdate(applyCtx, func(downloaded, total int64) {
						if total > 0 && time.Since(lastProgress) > 1500*time.Millisecond {
							lastProgress = time.Now()
							pct := (downloaded * 100) / total
							updateTrayTooltip(fmt.Sprintf("Tally MCP (Downloading %s: %d%%)", newVer, pct))
						}
					})

					// Restore default tooltip
					updateTrayTooltip(fmt.Sprintf("Tally MCP Server (%s)", cfg.Version))

					if applyErr != nil {
						failMsg := fmt.Sprintf("Failed to download and install update: %v\n\nWould you like to open the GitHub Releases page to download it manually?", applyErr)
						failPtr, _ := syscall.UTF16PtrFromString(failMsg)
						resFail, _, _ := procMessageBoxW.Call(hwnd, uintptr(unsafe.Pointer(failPtr)), uintptr(unsafe.Pointer(titlePtr)), MB_YESNO|MB_ICONERROR)
						if resFail == IDYES {
							openURL(fmt.Sprintf("https://github.com/%s/releases", cfg.GitHubRepo))
						}
						return
					}

					// Successfully installed -> ask to restart
					successMsg := fmt.Sprintf("Update to %s has been downloaded and installed successfully!\n\nDo you want to restart Tally MCP now for changes to take effect?", newVer)
					successPtr, _ := syscall.UTF16PtrFromString(successMsg)
					resRestart, _, _ := procMessageBoxW.Call(hwnd, uintptr(unsafe.Pointer(successPtr)), uintptr(unsafe.Pointer(titlePtr)), MB_YESNO|MB_ICONINFO)
					if resRestart == IDYES {
						restartApplication(hwnd, cfg)
					} else {
						showTrayBalloon("Tally MCP Update", fmt.Sprintf("Update %s installed. It will take effect next time you start Tally MCP.", newVer))
					}
				}
			}()

		case idExit:
			cancelPending1ERPLogin()
			procShell_NotifyIconW.Call(NIM_DELETE, uintptr(unsafe.Pointer(&currentNID)))
			procDestroyWindow.Call(hwnd)
			if cfg.OnQuit != nil {
				cfg.OnQuit()
			}
			return 0

		default:
			if cmdID >= id1ERPBrowserBase && cmdID < id1ERPBrowserMax {
				idx := cmdID - id1ERPBrowserBase
				trayMu.Lock()
				var chosen *BrowserOption
				if idx >= 0 && idx < len(menuBrowsers) {
					b := menuBrowsers[idx]
					chosen = &b
				}
				trayMu.Unlock()
				if chosen != nil {
					go start1ERPLogin(hwnd, cfg, LoginRequest{
						Mode:        LoginModeSpecificBrowser,
						BrowserName: chosen.Name,
						BrowserPath: chosen.Path,
					})
				}
			}
		}

	case WM_CLOSE:
		cancelPending1ERPLogin()
		procShell_NotifyIconW.Call(NIM_DELETE, uintptr(unsafe.Pointer(&currentNID)))
		procDestroyWindow.Call(hwnd)
		return 0

	case WM_DESTROY:
		procPostQuitMessage.Call(0)
		return 0
	}

	ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(message), wParam, lParam)
	return ret
}

func cancelPending1ERPLogin() {
	login1ERPMu.Lock()
	cancelFn := login1ERPCancel
	login1ERPMu.Unlock()
	if cancelFn != nil {
		login1ERPCancelled.Store(true)
		cancelFn()
	}
}

func start1ERPLogin(hwnd uintptr, cfg Config, req LoginRequest) {
	if cfg.On1ERPLogin == nil {
		return
	}
	if !login1ERPInProgress.CompareAndSwap(false, true) {
		if req.Mode == LoginModeCopyURL && cfg.CopyToClipboard != nil {
			login1ERPMu.Lock()
			activeURL := login1ERPActiveURL
			login1ERPMu.Unlock()
			if activeURL != "" {
				if err := cfg.CopyToClipboard(activeURL); err == nil {
					showTrayBalloon("1erp.work Login", "Active login URL copied to clipboard! Paste it into any browser to sign in.")
					return
				}
			}
		}
		showTrayBalloon("1erp.work Login", "A 1erp.work login is already in progress. Complete sign-in in your browser or copy the active URL from the tray menu.")
		return
	}

	login1ERPCancelled.Store(false)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	login1ERPMu.Lock()
	login1ERPCancel = cancel
	login1ERPActiveURL = ""
	login1ERPMu.Unlock()

	defer func() {
		cancel()
		login1ERPMu.Lock()
		login1ERPCancel = nil
		login1ERPActiveURL = ""
		login1ERPMu.Unlock()
		login1ERPInProgress.Store(false)
	}()

	req.OnURLReady = func(authURL string) {
		login1ERPMu.Lock()
		login1ERPActiveURL = authURL
		login1ERPMu.Unlock()
	}
	req.OnDispatched = func() {
		switch req.Mode {
		case LoginModeCopyURL:
			showTrayBalloon("1erp.work Login URL Copied", "Login URL copied to clipboard! Paste it into any browser to sign in to 1erp.work.")
		case LoginModeSpecificBrowser:
			if req.BrowserName != "" {
				showTrayBalloon("1erp.work Login", fmt.Sprintf("Opening %s to sign in to 1erp.work...", req.BrowserName))
			} else {
				showTrayBalloon("1erp.work Login", "Opening your browser to sign in to 1erp.work...")
			}
		case LoginModeDefaultBrowser:
			showTrayBalloon("1erp.work Login", "Opening your default browser to sign in to 1erp.work...")
		default:
			if req.BrowserName != "" {
				showTrayBalloon("1erp.work Login", fmt.Sprintf("Opening %s to sign in to 1erp.work...", req.BrowserName))
			} else {
				showTrayBalloon("1erp.work Login", "Opening your browser to sign in to 1erp.work...")
			}
		}
	}

	userEmail, relayEnabled, err := cfg.On1ERPLogin(ctx, req)
	if err != nil {
		if login1ERPCancelled.Load() {
			return
		}
		titlePtr, _ := syscall.UTF16PtrFromString("Tally MCP - 1erp.work Login")
		failPtr, _ := syscall.UTF16PtrFromString(fmt.Sprintf("Failed to log in to 1erp.work: %v", err))
		procMessageBoxW.Call(hwnd, uintptr(unsafe.Pointer(failPtr)), uintptr(unsafe.Pointer(titlePtr)), MB_OK|MB_ICONERROR)
		return
	}

	if relayEnabled {
		if userEmail != "" {
			showTrayBalloon("1erp.work Connected", fmt.Sprintf("Signed in as %s. Cloud relay is now active.", userEmail))
		} else {
			showTrayBalloon("1erp.work Connected", "Signed in to 1erp.work. Cloud relay is now active.")
		}
	} else {
		if userEmail != "" {
			showTrayBalloon("1erp.work Login", fmt.Sprintf("Signed in as %s. Set relay.enabled: true in config.yaml to connect.", userEmail))
		} else {
			showTrayBalloon("1erp.work Login", "Signed in to 1erp.work. Set relay.enabled: true in config.yaml to connect.")
		}
	}
}

// Run creates the hidden window and notification area tray icon and runs the message loop.
func Run(ctx context.Context, cfg Config) error {
	if ctx.Err() != nil {
		return nil
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	trayMu.Lock()
	currentAppCfg = cfg
	trayMu.Unlock()

	// Warm Windows Firewall status asynchronously so the first right-click is instant
	RefreshFirewallStatusAsync()

	hInstance, _, _ := procGetModuleHandleW.Call(0)
	className, _ := syscall.UTF16PtrFromString("TallyMCPServerTrayClass")
	windowTitle, _ := syscall.UTF16PtrFromString("Tally MCP Server")

	hIcon := loadAppIcon(hInstance)

	var wc wndClassExW
	wc.cbSize = uint32(unsafe.Sizeof(wc))
	wc.lpfnWndProc = syscall.NewCallback(wndProc)
	wc.hInstance = hInstance
	wc.hIcon = hIcon
	wc.lpszClassName = className

	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	hwnd, _, _ := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(windowTitle)),
		0,
		0, 0, 0, 0,
		0,
		0,
		hInstance,
		0,
	)

	if hwnd == 0 {
		return fmt.Errorf("failed to create tray window")
	}

	// Re-check context cancellation before registering the tray icon or entering GetMessageW
	// so an immediate shutdown/restart never races window creation.
	if ctx.Err() != nil {
		procDestroyWindow.Call(hwnd)
		return nil
	}

	trayMu.Lock()
	currentHwnd = hwnd
	trayMu.Unlock()

	defer func() {
		trayMu.Lock()
		if currentHwnd == hwnd {
			currentHwnd = 0
		}
		trayMu.Unlock()
	}()

	// Add icon to system tray
	var nid notifyIconDataW
	nid.cbSize = uint32(unsafe.Sizeof(nid))
	nid.hWnd = hwnd
	nid.uID = 1
	nid.uFlags = NIF_MESSAGE | NIF_ICON | NIF_TIP | NIF_INFO
	nid.uCallbackMessage = WM_TRAYICON
	nid.hIcon = hIcon
	nid.szTip = stringToUTF16Array128(FormatTrayTooltip(cfg, nil))

	if cfg.PortChanged && cfg.OriginalPort > 0 {
		nid.szInfoTitle = stringToUTF16Array64("Tally MCP Server (Port Switched)")
		nid.szInfo = stringToUTF16Array256(fmt.Sprintf("Port %d was busy! Running on port %d.\nDashboard: %s", cfg.OriginalPort, cfg.Port, resolveDashboardURL(cfg.ListenURL)))
		nid.dwInfoFlags = NIIF_WARNING
	} else {
		nid.szInfoTitle = stringToUTF16Array64("Tally MCP Server")
		nid.szInfo = stringToUTF16Array256(fmt.Sprintf("Server running on port %d.\nDashboard: %s", cfg.Port, resolveDashboardURL(cfg.ListenURL)))
		nid.dwInfoFlags = NIIF_INFO
	}

	trayMu.Lock()
	currentNID = nid
	trayMu.Unlock()
	procShell_NotifyIconW.Call(NIM_ADD, uintptr(unsafe.Pointer(&nid)))

	// Close tray window if context is canceled externally
	targetHwnd := hwnd
	loopDone := make(chan struct{})
	defer close(loopDone)
	go func() {
		select {
		case <-ctx.Done():
			if targetHwnd != 0 {
				procPostMessageW.Call(targetHwnd, WM_CLOSE, 0, 0)
			}
		case <-loopDone:
		}
	}()

	// Windows Message Loop
	var m msg
	for ctx.Err() == nil {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}

	procShell_NotifyIconW.Call(NIM_DELETE, uintptr(unsafe.Pointer(&nid)))
	procDestroyWindow.Call(hwnd)

	if cfg.OnQuit != nil {
		cfg.OnQuit()
	}

	return nil
}
