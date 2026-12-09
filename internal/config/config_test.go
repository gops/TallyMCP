package config_test

import (
	"path/filepath"
	"testing"

	"tally-mcp/internal/config"
)

func TestDefaultConfig(t *testing.T) {
	cfg := config.DefaultConfig()

	if cfg.Server.ListenAddress != "0.0.0.0:8080" {
		t.Errorf("expected listen address 0.0.0.0:8080, got %s", cfg.Server.ListenAddress)
	}
	if cfg.Server.Transport != "sse" {
		t.Errorf("expected transport sse, got %s", cfg.Server.Transport)
	}
	if cfg.Server.PayloadFormat != "toon" {
		t.Errorf("expected payload format toon, got %s", cfg.Server.PayloadFormat)
	}
	if cfg.Tally.URL != "http://localhost:9000" {
		t.Errorf("expected tally url http://localhost:9000, got %s", cfg.Tally.URL)
	}
	if cfg.Tally.ExePath != "" {
		t.Errorf("expected empty ExePath by default, got %s", cfg.Tally.ExePath)
	}
	if cfg.Tally.AutoStart != false {
		t.Errorf("expected AutoStart false by default, got %v", cfg.Tally.AutoStart)
	}
	if cfg.Auth.Enabled != false {
		t.Errorf("expected auth disabled by default, got %v", cfg.Auth.Enabled)
	}
	if cfg.Updater.CheckOnStartup != true {
		t.Errorf("expected check on startup true, got %v", cfg.Updater.CheckOnStartup)
	}
	if cfg.Updater.CheckIntervalSeconds != 300 {
		t.Errorf("expected check interval 300s, got %d", cfg.Updater.CheckIntervalSeconds)
	}
	if cfg.Updater.AutoApply != true {
		t.Errorf("expected auto_apply true by default, got %v", cfg.Updater.AutoApply)
	}
}

func TestConfigLoadAndEnvOverrides(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")

	err := config.WriteDefaultConfigFile(configPath)
	if err != nil {
		t.Fatalf("failed to write default config: %v", err)
	}

	// Test loading
	cfg, resolved, err := config.Load(configPath)
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}
	if resolved != configPath {
		t.Errorf("expected resolved path %s, got %s", configPath, resolved)
	}

	// Test environment overrides
	tallyExePath := filepath.Join(tmpDir, "tally.exe")
	t.Setenv("TALLY_URL", "http://192.168.1.100:9000")
	t.Setenv("TALLY_MCP_LISTEN", "127.0.0.1:9090")
	t.Setenv("TALLY_MCP_API_KEY", "super-secret-key")
	t.Setenv("TALLY_MCP_PAYLOAD_FORMAT", "toon")
	t.Setenv("TALLY_EXE_PATH", tallyExePath)
	t.Setenv("TALLY_AUTO_START", "true")

	cfgWithEnv, _, err := config.Load(configPath)
	if err != nil {
		t.Fatalf("failed to reload config: %v", err)
	}

	if cfgWithEnv.Tally.URL != "http://192.168.1.100:9000" {
		t.Errorf("env override failed for Tally URL: got %s", cfgWithEnv.Tally.URL)
	}
	if cfgWithEnv.Server.ListenAddress != "127.0.0.1:9090" {
		t.Errorf("env override failed for ListenAddress: got %s", cfgWithEnv.Server.ListenAddress)
	}
	if cfgWithEnv.Auth.APIKey != "super-secret-key" || !cfgWithEnv.Auth.Enabled {
		t.Errorf("env override failed for API Key")
	}
	if cfgWithEnv.Server.PayloadFormat != "toon" {
		t.Errorf("env override failed for PayloadFormat: got %s", cfgWithEnv.Server.PayloadFormat)
	}
	if cfgWithEnv.Tally.ExePath != tallyExePath {
		t.Errorf("env override failed for ExePath: got %s, expected %s", cfgWithEnv.Tally.ExePath, tallyExePath)
	}
	if !cfgWithEnv.Tally.AutoStart {
		t.Errorf("env override failed for AutoStart: expected true")
	}
	_ = cfg
}

func TestConfigZeroValuesAndSecurityFlags(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")
	if err := config.WriteDefaultConfigFile(configPath); err != nil {
		t.Fatalf("failed to write default config: %v", err)
	}

	t.Setenv("TALLY_THROTTLE_MS", "0")
	t.Setenv("TALLY_CACHE_TTL_SECONDS", "0")
	t.Setenv("TALLY_MCP_READ_ONLY", "true")
	t.Setenv("TALLY_MCP_DISABLE_QUERY_TOKEN", "true")
	t.Setenv("TALLY_MCP_DISABLE_MDNS", "true")

	cfg, _, err := config.Load(configPath)
	if err != nil {
		t.Fatalf("failed to load config: %v", err)
	}
	if !cfg.Server.DisableMDNS {
		t.Errorf("expected DisableMDNS=true from TALLY_MCP_DISABLE_MDNS")
	}

	if cfg.Tally.ThrottleMs != 0 || !cfg.Tally.DisableThrottle {
		t.Errorf("expected ThrottleMs=0 and DisableThrottle=true, got %d / %v", cfg.Tally.ThrottleMs, cfg.Tally.DisableThrottle)
	}
	if cfg.Tally.CacheTTLSeconds != 0 || !cfg.Tally.DisableCache {
		t.Errorf("expected CacheTTLSeconds=0 and DisableCache=true, got %d / %v", cfg.Tally.CacheTTLSeconds, cfg.Tally.DisableCache)
	}
	if !cfg.Server.ReadOnly {
		t.Errorf("expected Server.ReadOnly=true")
	}
	if !cfg.Auth.DisableQueryToken {
		t.Errorf("expected Auth.DisableQueryToken=true")
	}
}

func TestWriteDefaultConfigMatchesDefaultsAndNewEnvOverrides(t *testing.T) {
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "config.yaml")
	if err := config.WriteDefaultConfigFile(configPath); err != nil {
		t.Fatalf("WriteDefaultConfigFile failed: %v", err)
	}

	cfg, _, err := config.Load(configPath)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	def := config.DefaultConfig()
	if cfg.Tally.CacheTTLSeconds != def.Tally.CacheTTLSeconds {
		t.Errorf("WriteDefaultConfigFile cache_ttl_seconds=%d, want DefaultConfig %d", cfg.Tally.CacheTTLSeconds, def.Tally.CacheTTLSeconds)
	}
	if !cfg.Updater.AutoApply || cfg.Updater.CheckIntervalSeconds != 300 {
		t.Errorf("expected auto_apply=true and check_interval_seconds=300, got %+v", cfg.Updater)
	}
	if !cfg.Relay.Enabled || cfg.Relay.AllowWrites {
		t.Errorf("expected relay enabled=true allow_writes=false, got %+v", cfg.Relay)
	}

	t.Setenv("TALLY_LOCKED_BEFORE_DATE", "2026-03-31")
	t.Setenv("TALLY_AUDIT_LOG_FILE", filepath.Join(tmpDir, "audit.jsonl"))
	t.Setenv("TALLY_STRICT_ACCOUNTING_RULES", "true")
	t.Setenv("TALLY_UPDATER_EXPOSE_MCP_TOOLS", "true")
	t.Setenv("TALLY_DIAL_TIMEOUT_SECONDS", "4")
	t.Setenv("TALLY_TIMEOUT_SECONDS", "45")
	t.Setenv("TALLY_SYNC_TIMEOUT_SECONDS", "110")
	t.Setenv("TALLY_SYNC_CACHE_TTL_SECONDS", "240")
	t.Setenv("TALLY_MAX_RPM", "30")
	t.Setenv("TALLY_ADAPTIVE_COOLDOWN_MAX_MS", "2500")
	t.Setenv("TALLY_TIMEOUT_COOLDOWN_MS", "7000")

	cfg2, _, err := config.Load(configPath)
	if err != nil {
		t.Fatalf("Load with env overrides failed: %v", err)
	}
	if cfg2.Tally.LockedBeforeDate != "2026-03-31" {
		t.Errorf("expected LockedBeforeDate=2026-03-31, got %q", cfg2.Tally.LockedBeforeDate)
	}
	if cfg2.Tally.AuditLogFile != filepath.Join(tmpDir, "audit.jsonl") {
		t.Errorf("unexpected AuditLogFile: %q", cfg2.Tally.AuditLogFile)
	}
	if !cfg2.Tally.StrictAccountingRules {
		t.Errorf("expected StrictAccountingRules=true")
	}
	if !cfg2.Updater.ExposeMCPTools {
		t.Errorf("expected ExposeMCPTools=true")
	}
	if cfg2.Tally.DialTimeoutSeconds != 4 {
		t.Errorf("expected DialTimeoutSeconds=4, got %d", cfg2.Tally.DialTimeoutSeconds)
	}
	if cfg2.Tally.TimeoutSeconds != 45 {
		t.Errorf("expected TimeoutSeconds=45, got %d", cfg2.Tally.TimeoutSeconds)
	}
	if cfg2.Tally.SyncTimeoutSeconds != 110 {
		t.Errorf("expected SyncTimeoutSeconds=110, got %d", cfg2.Tally.SyncTimeoutSeconds)
	}
	if cfg2.Tally.SyncCacheTTLSeconds != 240 {
		t.Errorf("expected SyncCacheTTLSeconds=240, got %d", cfg2.Tally.SyncCacheTTLSeconds)
	}
	if cfg2.Tally.MaxRequestsPerMinute != 30 {
		t.Errorf("expected MaxRequestsPerMinute=30, got %d", cfg2.Tally.MaxRequestsPerMinute)
	}
	if cfg2.Tally.AdaptiveCooldownMaxMs != 2500 {
		t.Errorf("expected AdaptiveCooldownMaxMs=2500, got %d", cfg2.Tally.AdaptiveCooldownMaxMs)
	}
	if cfg2.Tally.TimeoutCooldownMs != 7000 {
		t.Errorf("expected TimeoutCooldownMs=7000, got %d", cfg2.Tally.TimeoutCooldownMs)
	}
}
