package updater

import (
	"runtime"
	"strings"
)

// resolveRestartExecutable resolves the newly installed binary path across platforms.
// After ApplyUpdate renames <exe> -> <exe>.old, OS executable queries (e.g. /proc/self/exe
// on Linux) can report "<exe>.old". We prefer the target path recorded by ApplyUpdate or
// strip the ".old" suffix when the replacement binary is in place.
func resolveRestartExecutable(reportedExe string) string {
	if recorded := getLastUpdatedExePath(); recorded != "" && IsValidBinary(recorded) {
		return recorded
	}
	lower := strings.ToLower(reportedExe)
	if (runtime.GOOS == "windows" && strings.HasSuffix(lower, ".old")) || strings.HasSuffix(reportedExe, ".old") {
		trimmed := reportedExe[:len(reportedExe)-len(".old")]
		if trimmed != "" && IsValidBinary(trimmed) {
			return trimmed
		}
	}
	return reportedExe
}

// buildRestartEnv returns a copy of baseEnv with internal restart helper variables
// stripped and RestartedEnvVar=1 set so the restarted process reclaims its primary port.
func buildRestartEnv(baseEnv []string) []string {
	out := make([]string, 0, len(baseEnv)+1)
	for _, kv := range baseEnv {
		upper := strings.ToUpper(kv)
		if strings.HasPrefix(upper, "TALLY_MCP_RESTART_") || strings.HasPrefix(upper, strings.ToUpper(RestartedEnvVar)+"=") {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, RestartedEnvVar+"=1")
	return out
}

// joinWindowsArgs escapes and joins command-line arguments according to Windows
// CommandLineToArgvW / C runtime parsing rules so paths with spaces, quotes, and
// trailing backslashes survive ProcessStartInfo.Arguments intact.
func joinWindowsArgs(args []string) string {
	if len(args) == 0 {
		return ""
	}
	escaped := make([]string, len(args))
	for i, a := range args {
		escaped[i] = quoteWindowsArg(a)
	}
	return strings.Join(escaped, " ")
}

func quoteWindowsArg(s string) string {
	if len(s) == 0 {
		return `""`
	}
	needsQuote := false
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' || s[i] == '"' {
			needsQuote = true
			break
		}
	}
	if !needsQuote {
		return s
	}

	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	backslashes := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\\' {
			backslashes++
			continue
		}
		if c == '"' {
			// Double all preceding backslashes and escape the quote
			for j := 0; j < backslashes*2; j++ {
				b.WriteByte('\\')
			}
			backslashes = 0
			b.WriteString(`\"`)
			continue
		}
		for j := 0; j < backslashes; j++ {
			b.WriteByte('\\')
		}
		backslashes = 0
		b.WriteByte(c)
	}
	// Double trailing backslashes before the closing quote
	for j := 0; j < backslashes*2; j++ {
		b.WriteByte('\\')
	}
	b.WriteByte('"')
	return b.String()
}
