package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config represents the application configuration.
type Config struct {
	Server  ServerConfig  `yaml:"server"`
	Tally   TallyConfig   `yaml:"tally"`
	Auth    AuthConfig    `yaml:"auth"`
	Relay   RelayConfig   `yaml:"relay"`
	Updater UpdaterConfig `yaml:"updater"`
	Log     LogConfig     `yaml:"log"`
}

// RelayConfig defines outbound relay settings for connecting to 1erp.work.
type RelayConfig struct {
	// Enabled controls whether TallyMCP connects to the 1erp.work relay when logged in.
	Enabled bool `yaml:"enabled"`
	// ServerURL is the base URL of the 1erp.work server (must be https:// for non-localhost).
	ServerURL string `yaml:"server_url"`
	// CredentialsFile optionally overrides the path where 1erp.work OAuth credentials are stored.
	CredentialsFile string `yaml:"credentials_file"`
	// AllowWrites allows mutating MCP operations (e.g. tally_create_ledger) over the 1erp.work relay.
	// Defaults to false for safety: relayed requests run in read-only mode unless explicitly enabled.
	AllowWrites bool `yaml:"allow_writes"`
}

// ServerConfig defines the MCP server settings.
type ServerConfig struct {
	// ListenAddress is the network address and port for SSE transport (e.g., "0.0.0.0:8080").
	ListenAddress string `yaml:"listen_address"`
	// Transport can be "sse" (default, over HTTP for local network) or "stdio" (stdin/stdout).
	Transport string `yaml:"transport"`
	// PayloadFormat sets the serialization format for tool responses ("toon" by default).
	PayloadFormat string `yaml:"payload_format"`
	// ReadOnly blocks mutating MCP operations (e.g. tally_create_ledger, tally_create_voucher).
	ReadOnly bool `yaml:"read_only"`
	// DisableMDNS disables ZeroConf / mDNS (_tally-mcp._tcp) LAN discovery advertisement.
	DisableMDNS bool `yaml:"disable_mdns"`
}

// TallyConfig defines connection details to Tally ERP 9 / TallyPrime.
type TallyConfig struct {
	// URL is the HTTP endpoint of Tally (default "http://localhost:9000").
	URL string `yaml:"url"`
	// DialTimeoutSeconds is the TCP dial timeout for connecting to Tally (default: 5).
	DialTimeoutSeconds int `yaml:"dial_timeout_seconds"`
	// TimeoutSeconds is the HTTP timeout for standard Tally requests (default: 30).
	TimeoutSeconds int `yaml:"timeout_seconds"`
	// SyncTimeoutSeconds is the HTTP timeout for heavy sync queries like tally_sync_delta (default: 120, below 1ERP's 180s relay cap).
	SyncTimeoutSeconds int `yaml:"sync_timeout_seconds"`
	// SyncCacheTTLSeconds is the TTL in seconds for paginated sync_delta snapshot caching (default: 180).
	SyncCacheTTLSeconds int `yaml:"sync_cache_ttl_seconds"`
	// DefaultCompany optionally targets a specific company name if multiple companies are loaded.
	DefaultCompany string `yaml:"default_company"`
	// MaxQueueSize buffers incoming queries to prevent overloading Tally (default: 100).
	MaxQueueSize int `yaml:"max_queue_size"`
	// ThrottleMs is the minimum cooldown period between consecutive Tally queries in milliseconds (default: 200).
	// Keeps TallyPrime's single-threaded Windows UI responsive during bursts.
	ThrottleMs int `yaml:"throttle_ms"`
	// DisableThrottle explicitly disables inter-query throttling and adaptive pacing (e.g. when throttle_ms is 0).
	DisableThrottle bool `yaml:"disable_throttle"`
	// MaxRequestsPerMinute caps sustained outbound requests to Tally per 60s window (default: 60; 0 disables).
	MaxRequestsPerMinute int `yaml:"max_requests_per_minute"`
	// DisableRateLimit explicitly disables the per-minute rate limiter (e.g. when max_requests_per_minute is 0).
	DisableRateLimit bool `yaml:"disable_rate_limit"`
	// AdaptiveCooldownMaxMs caps the proportional UI-breathing pause added after slow Tally queries (default: 3000ms).
	AdaptiveCooldownMaxMs int `yaml:"adaptive_cooldown_max_ms"`
	// TimeoutCooldownMs is the recovery pause applied after a TALLY_QUERY_TIMEOUT so Tally finishes unwinding the aborted query (default: 5000ms).
	TimeoutCooldownMs int `yaml:"timeout_cooldown_ms"`
	// CacheTTLSeconds is the TTL for master data in-memory cache in seconds (default: 120).
	CacheTTLSeconds int `yaml:"cache_ttl_seconds"`
	// DisableCache explicitly disables the in-memory master data cache (e.g. when cache_ttl_seconds is 0).
	DisableCache bool `yaml:"disable_cache"`
	// ExePath is the optional file path to tally.exe / TallyPrime executable.
	ExePath string `yaml:"exe_path"`
	// AutoStart automatically attempts to start Tally if it is not running when needed.
	AutoStart bool `yaml:"auto_start"`
	// LockedBeforeDate rejects any voucher create/update/alter/cancel/delete on or before this date (YYYYMMDD or YYYY-MM-DD).
	LockedBeforeDate string `yaml:"locked_before_date"`
	// AuditLogFile optionally specifies a file path to append structured JSONL audit logs for every mutation.
	AuditLogFile string `yaml:"audit_log_file"`
	// StrictAccountingRules enforces voucher-type/ledger-nature rules (e.g. Contra Cash/Bank only) as hard errors instead of warnings.
	StrictAccountingRules bool `yaml:"strict_accounting_rules"`
}

// AuthConfig defines API key / Bearer token security for local network access.
type AuthConfig struct {
	// Enabled determines if incoming MCP requests require an API key / Bearer token.
	Enabled bool `yaml:"enabled"`
	// APIKey is the secret token required when Enabled is true.
	APIKey string `yaml:"api_key"`
	// DisableQueryToken disables ?token= / ?api_key= URL query parameter auth so tokens are only accepted via headers.
	DisableQueryToken bool `yaml:"disable_query_token"`
}

// UpdaterConfig defines self-update parameters.
type UpdaterConfig struct {
	// GitHubRepo in "owner/repo" format (e.g. "myorg/tally-mcp").
	GitHubRepo string `yaml:"github_repo"`
	// CheckOnStartup checks GitHub Releases for newer versions on server start.
	CheckOnStartup bool `yaml:"check_on_startup"`
	// CheckIntervalSeconds is how often (in seconds) to poll GitHub Releases for updates (default: 300, 0 disables periodic polling).
	CheckIntervalSeconds int `yaml:"check_interval_seconds"`
	// AutoApply automatically downloads, installs updates, and restarts the server when a new version is found (default: true).
	AutoApply bool `yaml:"auto_apply"`
	// ExposeMCPTools exposes system_check_update and system_apply_update in MCP tools/list (default: false to save schema tokens).
	ExposeMCPTools bool `yaml:"expose_mcp_tools"`
}

// LogConfig defines logging verbosity and optional persistent log file path.
type LogConfig struct {
	Level string `yaml:"level"` // "debug", "info", "warn", "error"
	File  string `yaml:"file"`  // optional override path for rotating log file
}

// DefaultConfig returns default configuration settings.
func DefaultConfig() *Config {
	return &Config{
		Server: ServerConfig{
			ListenAddress: "0.0.0.0:8080",
			Transport:     "sse",
			PayloadFormat: "toon",
		},
		Tally: TallyConfig{
			URL:                 "http://localhost:9000",
			DialTimeoutSeconds:  5,
			TimeoutSeconds:      30,
			SyncTimeoutSeconds:  120,
			SyncCacheTTLSeconds: 180,
			DefaultCompany:      "",
			MaxQueueSize:          100,
			ThrottleMs:            200,
			MaxRequestsPerMinute:  60,
			AdaptiveCooldownMaxMs: 3000,
			TimeoutCooldownMs:     5000,
			CacheTTLSeconds:       120,
			ExePath:             "",
			AutoStart:           false,
		},
		Auth: AuthConfig{
			Enabled: false,
			APIKey:  "",
		},
		Relay: RelayConfig{
			Enabled:     true,
			ServerURL:   "https://1erp.work",
			AllowWrites: false,
		},
		Updater: UpdaterConfig{
			GitHubRepo:           "gops/TallyMCP",
			CheckOnStartup:       true,
			CheckIntervalSeconds: 300,
			AutoApply:            true,
		},
		Log: LogConfig{
			Level: "info",
		},
	}
}

// Load loads the configuration from a file path, or falls back to defaults.
// It also checks environment variables for overrides.
func Load(configPath string) (*Config, string, error) {
	cfg := DefaultConfig()
	resolvedPath := ""

	// Determine configuration candidate paths if not explicitly given
	candidates := []string{}
	if configPath != "" {
		candidates = append(candidates, configPath)
	} else {
		// Look in current working directory
		candidates = append(candidates, "config.yaml", "config.yml")

		// Look next to executable
		if exePath, err := os.Executable(); err == nil {
			exeDir := filepath.Dir(exePath)
			candidates = append(candidates, filepath.Join(exeDir, "config.yaml"))
		}
	}

	var found bool
	for _, candidate := range candidates {
		if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
			data, err := os.ReadFile(candidate)
			if err != nil {
				return nil, "", fmt.Errorf("reading config file %s: %w", candidate, err)
			}
			if err := yaml.Unmarshal(data, cfg); err != nil {
				return nil, "", fmt.Errorf("parsing YAML config %s: %w", candidate, err)
			}
			// Preserve explicit 0 values from YAML instead of falling back to defaults.
			if cfg.Tally.ThrottleMs == 0 {
				cfg.Tally.DisableThrottle = true
			}
			if cfg.Tally.MaxRequestsPerMinute == 0 {
				cfg.Tally.DisableRateLimit = true
			}
			if cfg.Tally.CacheTTLSeconds == 0 {
				cfg.Tally.DisableCache = true
			}
			resolvedPath = candidate
			found = true
			break
		}
	}

	if !found && configPath != "" {
		return nil, "", fmt.Errorf("config file not found at %s", configPath)
	}

	// Environment variable overrides
	applyEnvOverrides(cfg)

	return cfg, resolvedPath, nil
}

func applyEnvOverrides(cfg *Config) {
	if val := os.Getenv("TALLY_URL"); val != "" {
		cfg.Tally.URL = strings.TrimRight(val, "/")
	}
	if val := os.Getenv("TALLY_DIAL_TIMEOUT_SECONDS"); val != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n > 0 {
			cfg.Tally.DialTimeoutSeconds = n
		}
	}
	if val := os.Getenv("TALLY_TIMEOUT_SECONDS"); val != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n > 0 {
			cfg.Tally.TimeoutSeconds = n
		}
	}
	if val := os.Getenv("TALLY_SYNC_TIMEOUT_SECONDS"); val != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n > 0 {
			cfg.Tally.SyncTimeoutSeconds = n
		}
	}
	if val := os.Getenv("TALLY_SYNC_CACHE_TTL_SECONDS"); val != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n > 0 {
			cfg.Tally.SyncCacheTTLSeconds = n
		}
	}
	if val := os.Getenv("TALLY_MCP_LISTEN"); val != "" {
		cfg.Server.ListenAddress = val
	}
	if val := os.Getenv("TALLY_MCP_TRANSPORT"); val != "" {
		cfg.Server.Transport = val
	}
	if val := os.Getenv("TALLY_MCP_PAYLOAD_FORMAT"); val != "" {
		cfg.Server.PayloadFormat = strings.ToLower(strings.TrimSpace(val))
	}
	if val := os.Getenv("TALLY_MCP_READ_ONLY"); val != "" {
		valLower := strings.ToLower(strings.TrimSpace(val))
		cfg.Server.ReadOnly = valLower == "true" || valLower == "1" || valLower == "yes" || valLower == "on"
	}
	if val := os.Getenv("TALLY_MCP_DISABLE_MDNS"); val != "" {
		valLower := strings.ToLower(strings.TrimSpace(val))
		cfg.Server.DisableMDNS = valLower == "true" || valLower == "1" || valLower == "yes" || valLower == "on"
	}
	if val := os.Getenv("TALLY_MCP_API_KEY"); val != "" {
		cfg.Auth.APIKey = val
		cfg.Auth.Enabled = true
	}
	if val := os.Getenv("TALLY_MCP_DISABLE_QUERY_TOKEN"); val != "" {
		valLower := strings.ToLower(strings.TrimSpace(val))
		cfg.Auth.DisableQueryToken = valLower == "true" || valLower == "1" || valLower == "yes" || valLower == "on"
	}
	if val := os.Getenv("TALLY_MCP_GITHUB_REPO"); val != "" {
		cfg.Updater.GitHubRepo = val
	}
	if val := os.Getenv("TALLY_MAX_QUEUE_SIZE"); val != "" {
		if n, err := strconv.Atoi(val); err == nil && n > 0 {
			cfg.Tally.MaxQueueSize = n
		}
	}
	if val := os.Getenv("TALLY_THROTTLE_MS"); val != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n >= 0 {
			cfg.Tally.ThrottleMs = n
			cfg.Tally.DisableThrottle = (n == 0)
		}
	}
	if val := os.Getenv("TALLY_MAX_RPM"); val != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n >= 0 {
			cfg.Tally.MaxRequestsPerMinute = n
			cfg.Tally.DisableRateLimit = (n == 0)
		}
	}
	if val := os.Getenv("TALLY_ADAPTIVE_COOLDOWN_MAX_MS"); val != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n >= 0 {
			cfg.Tally.AdaptiveCooldownMaxMs = n
		}
	}
	if val := os.Getenv("TALLY_TIMEOUT_COOLDOWN_MS"); val != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n >= 0 {
			cfg.Tally.TimeoutCooldownMs = n
		}
	}
	if val := os.Getenv("TALLY_CACHE_TTL_SECONDS"); val != "" {
		if n, err := strconv.Atoi(val); err == nil && n >= 0 {
			cfg.Tally.CacheTTLSeconds = n
			cfg.Tally.DisableCache = (n == 0)
		}
	}
	if val := os.Getenv("TALLY_EXE_PATH"); val != "" {
		cfg.Tally.ExePath = val
	}
	if val := os.Getenv("TALLY_AUTO_START"); val != "" {
		valLower := strings.ToLower(strings.TrimSpace(val))
		cfg.Tally.AutoStart = valLower == "true" || valLower == "1" || valLower == "yes" || valLower == "on"
	}
	if val := os.Getenv("TALLY_1ERP_RELAY_ENABLED"); val != "" {
		valLower := strings.ToLower(strings.TrimSpace(val))
		cfg.Relay.Enabled = valLower == "true" || valLower == "1" || valLower == "yes" || valLower == "on"
	}
	if val := os.Getenv("TALLY_1ERP_SERVER_URL"); val != "" {
		cfg.Relay.ServerURL = strings.TrimRight(strings.TrimSpace(val), "/")
	}
	if val := os.Getenv("TALLY_1ERP_CREDENTIALS_FILE"); val != "" {
		cfg.Relay.CredentialsFile = strings.TrimSpace(val)
	}
	if val := os.Getenv("TALLY_1ERP_ALLOW_WRITES"); val != "" {
		valLower := strings.ToLower(strings.TrimSpace(val))
		cfg.Relay.AllowWrites = valLower == "true" || valLower == "1" || valLower == "yes" || valLower == "on"
	}
	if val := os.Getenv("TALLY_UPDATER_CHECK_INTERVAL_SECONDS"); val != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n >= 0 {
			cfg.Updater.CheckIntervalSeconds = n
		}
	}
	if val := os.Getenv("TALLY_UPDATER_AUTO_APPLY"); val != "" {
		valLower := strings.ToLower(strings.TrimSpace(val))
		cfg.Updater.AutoApply = valLower == "true" || valLower == "1" || valLower == "yes" || valLower == "on"
	}
	if val := os.Getenv("TALLY_UPDATER_EXPOSE_MCP_TOOLS"); val != "" {
		valLower := strings.ToLower(strings.TrimSpace(val))
		cfg.Updater.ExposeMCPTools = valLower == "true" || valLower == "1" || valLower == "yes" || valLower == "on"
	}
	if val := os.Getenv("TALLY_LOCKED_BEFORE_DATE"); val != "" {
		cfg.Tally.LockedBeforeDate = strings.TrimSpace(val)
	}
	if val := os.Getenv("TALLY_AUDIT_LOG_FILE"); val != "" {
		cfg.Tally.AuditLogFile = strings.TrimSpace(val)
	}
	if val := os.Getenv("TALLY_STRICT_ACCOUNTING_RULES"); val != "" {
		valLower := strings.ToLower(strings.TrimSpace(val))
		cfg.Tally.StrictAccountingRules = valLower == "true" || valLower == "1" || valLower == "yes" || valLower == "on"
	}
	if val := os.Getenv("TALLY_LOG_FILE"); val != "" {
		cfg.Log.File = strings.TrimSpace(val)
	}
}

// WriteDefaultConfigFile writes a fully commented default config file to path.
func WriteDefaultConfigFile(path string) error {
	content := `# Tally ERP & TallyPrime MCP Server Configuration
# MIT Licensed Open Source Project

server:
  # Network address to listen on for MCP clients (0.0.0.0 allows any machine on LAN)
  listen_address: "0.0.0.0:8080"
  # Transport mode: "sse" (HTTP mode exposing /mcp and /sse for LAN) or "stdio" (Standard I/O)
  transport: "sse"
  # Default serialization format for tool responses: "toon" (Token-Oriented Object Notation)
  payload_format: "toon"
  # Read-only mode: blocks mutating MCP tools (e.g. tally_create_ledger, tally_create_voucher)
  read_only: false
  # Disable mDNS / ZeroConf (_tally-mcp._tcp) LAN auto-discovery advertisement
  disable_mdns: false

tally:
  # HTTP address of Tally ERP 9 or TallyPrime
  # In Tally, ensure "Client/Server configuration" has Server enabled on port 9000
  url: "http://localhost:9000"
  # TCP dial timeout in seconds (fast fail when Tally is not running or port is closed)
  dial_timeout_seconds: 5
  # Request timeout in seconds for standard Tally queries
  timeout_seconds: 30
  # Request timeout in seconds for heavy sync queries like tally_sync_delta (stay below 1ERP's 180s relay cap)
  sync_timeout_seconds: 120
  # Snapshot cache TTL in seconds for paginated tally_sync_delta calls (offset > 0)
  sync_cache_ttl_seconds: 180
  # Specific company name (leave blank to use currently active company in Tally)
  default_company: ""
  # Maximum number of incoming queries to buffer when Tally is busy (prevents overload)
  max_queue_size: 100
  # Minimum cooldown in milliseconds between consecutive queries (keeps TallyPrime's UI responsive)
  throttle_ms: 200
  # Sustained rate limit: max outbound queries to Tally per minute (0 disables)
  max_requests_per_minute: 60
  # Max adaptive UI-breathing cooldown in milliseconds after slow queries (25% of query time, capped here)
  adaptive_cooldown_max_ms: 3000
  # Recovery cooldown in milliseconds after a query timeout so Tally finishes unwinding the aborted query
  timeout_cooldown_ms: 5000
  # In-memory cache TTL for master data in seconds (instant sub-millisecond repeated queries)
  cache_ttl_seconds: 120
  # Optional path to tally.exe / TallyPrime executable (e.g. "C:\\Program Files\\TallyPrime\\tally.exe")
  # If left empty, standard installation directories are automatically searched.
  exe_path: ""
  # Automatically start Tally if not running when an MCP request arrives or when server starts
  auto_start: false
  # Period lock: reject any voucher create/update/alter/cancel/delete on or before this date (YYYY-MM-DD or YYYYMMDD)
  locked_before_date: ""
  # Optional path to append-only JSONL audit log file for all mutating operations
  audit_log_file: ""
  # Enforce accounting rules (e.g. Contra Cash/Bank only) as hard errors instead of preview warnings
  strict_accounting_rules: false

auth:
  # Set to true to require authentication from LAN clients
  enabled: false
  # Secret key to authenticate. Clients pass: Authorization: Bearer <key> or ?token=<key>
  api_key: ""
  # Set to true to reject ?token= / ?api_key= query parameters and only accept header auth
  disable_query_token: false

relay:
  # Enable outbound WebSocket relay to 1erp.work (only connects after logging in via --1erp-login)
  enabled: true
  # 1erp.work server URL (must be https:// for non-localhost)
  server_url: "https://1erp.work"
  # Keep false for safety: relayed requests from 1erp.work run in read-only mode by default
  allow_writes: false

updater:
  # GitHub repository coordinates to check for new releases (owner/repo)
  github_repo: "gops/TallyMCP"
  # Check for new version on application startup
  check_on_startup: true
  # Interval in seconds to check GitHub Releases for new updates (default: 300 = 5 minutes)
  check_interval_seconds: 300
  # Automatically download, install, and restart if a new version is detected
  auto_apply: true

log:
  # Logging level: debug, info, warn, error
  level: "info"
`
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return err
		}
	}
	return os.WriteFile(path, []byte(content), 0644)
}
