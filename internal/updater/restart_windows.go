//go:build windows

package updater

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

const (
	winCreateNoWindow      = 0x08000000
	winCreateNewProcessGrp = 0x00000200
)

// PrepareRestart spawns a hidden detached helper that waits for the current process
// to completely exit (releasing its network port, relay socket, tray icon, and binary
// image lock) and then launches the newly installed binary with the original working
// directory and command-line arguments.
func PrepareRestart(skipSpawn bool) error {
	if skipSpawn {
		return nil
	}
	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolving executable path: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
		exePath = resolved
	}
	exePath = resolveRestartExecutable(exePath)

	workDir, err := os.Getwd()
	if err != nil || workDir == "" {
		workDir = filepath.Dir(exePath)
	}
	return scheduleWindowsRestart(exePath, workDir, os.Args[1:], os.Getpid())
}

// CompleteRestart is a no-op on Windows because PrepareRestart already spawned the
// detached relauncher that starts once this process exits.
func CompleteRestart() error {
	return nil
}

func scheduleWindowsRestart(exePath, workDir string, args []string, pid int) error {
	escapedArgs := joinWindowsArgs(args)

	// PowerShell helper:
	// 1. Waits up to 30s for the old process PID to fully exit (all connections closed).
	// 2. Clears internal TALLY_MCP_RESTART_* vars and sets TALLY_MCP_RESTARTED=1.
	// 3. Launches the updated binary via ProcessStartInfo with verbatim Windows-escaped
	//    arguments (avoiding PowerShell 5.1 Start-Process space-splitting bugs) and
	//    preserves the original working directory.
	script := fmt.Sprintf(
		`$exe = $env:TALLY_MCP_RESTART_EXE; `+
			`$wd = $env:TALLY_MCP_RESTART_DIR; `+
			`$argLine = $env:TALLY_MCP_RESTART_CMDLINE; `+
			`Remove-Item Env:TALLY_MCP_RESTART_EXE,Env:TALLY_MCP_RESTART_DIR,Env:TALLY_MCP_RESTART_CMDLINE -ErrorAction SilentlyContinue; `+
			`try { Wait-Process -Id %d -Timeout 30 -ErrorAction SilentlyContinue } catch {}; `+
			`Start-Sleep -Milliseconds 300; `+
			`$env:%s = '1'; `+
			`$psi = New-Object System.Diagnostics.ProcessStartInfo; `+
			`$psi.FileName = $exe; `+
			`$psi.WorkingDirectory = $wd; `+
			`if ($argLine) { $psi.Arguments = $argLine }; `+
			`$psi.UseShellExecute = $false; `+
			`[void][System.Diagnostics.Process]::Start($psi)`,
		pid,
		RestartedEnvVar,
	)

	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden", "-Command", script)
	cmd.Dir = workDir
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.Env = append(buildRestartEnv(os.Environ()),
		"TALLY_MCP_RESTART_EXE="+exePath,
		"TALLY_MCP_RESTART_DIR="+workDir,
		"TALLY_MCP_RESTART_CMDLINE="+escapedArgs,
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags:    winCreateNoWindow | winCreateNewProcessGrp,
		HideWindow:       true,
		NoInheritHandles: true,
	}

	if err := cmd.Start(); err == nil {
		_ = cmd.Process.Release()
		return nil
	}

	// Fallback to cmd.exe if PowerShell is unavailable: poll tasklist until the old PID
	// exits (up to ~15s), then launch the updated executable in the preserved working directory.
	argSuffix := ""
	if escapedArgs != "" {
		argSuffix = " " + escapedArgs
	}
	cmdLine := fmt.Sprintf(
		`/c for /L %%i in (1,1,15) do @(tasklist /FI "PID eq %d" /NH 2>nul | find "%d" >nul && ping 127.0.0.1 -n 2 >nul) & set %s=1 & start "" /D "%s" "%s"%s`,
		pid, pid, RestartedEnvVar, workDir, exePath, argSuffix,
	)
	fallback := exec.Command("cmd.exe")
	fallback.Dir = workDir
	fallback.Stdin = nil
	fallback.Stdout = nil
	fallback.Stderr = nil
	fallback.Env = buildRestartEnv(os.Environ())
	fallback.SysProcAttr = &syscall.SysProcAttr{
		CmdLine:          "cmd.exe " + cmdLine,
		CreationFlags:    winCreateNoWindow | winCreateNewProcessGrp,
		HideWindow:       true,
		NoInheritHandles: true,
	}
	if err := fallback.Start(); err != nil {
		return fmt.Errorf("scheduling Windows restart: %w", err)
	}
	_ = fallback.Process.Release()
	return nil
}

// configureHiddenCmd hides the console window for background child invocations
// (such as smoke-testing a staged binary) while preserving stdout/stderr pipes.
func configureHiddenCmd(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: winCreateNoWindow,
		HideWindow:    true,
	}
}
