package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"tally-mcp/internal/config"
	"tally-mcp/internal/logging"
	"tally-mcp/internal/mcp"
	"tally-mcp/internal/mdns"
	"tally-mcp/internal/relay"
	"tally-mcp/internal/tally"
	"tally-mcp/internal/tray"
	"tally-mcp/internal/updater"
)

// Build information injected via -ldflags during compilation.
var (
	Version   = "v1.0.0"
	Commit    = "dev"
	BuildDate = "unknown"
)

func isVersionOnlyArgs(args []string) bool {
	if len(args) != 1 {
		return false
	}
	return args[0] == "--version" || args[0] == "-version"
}

func main() {
	// Handle --version before AttachParentConsole / logging / cleanup so -H=windowsgui
	// redirected stdout is never lost and smoke-test child invocations have zero side effects.
	if isVersionOnlyArgs(os.Args[1:]) {
		fmt.Printf("tally-mcp %s (commit: %s, built: %s)\n", Version, Commit, BuildDate)
		return
	}

	// Tune GC for a leaner idle memory footprint as a long-running background tray daemon,
	// while respecting any explicit GOGC setting from the user's environment.
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(50)
	}

	// Step 0: Attach to parent console on Windows if invoked from cmd/PowerShell
	tray.AttachParentConsole()

	// Initialize persistent rotating file logging (essential for -H=windowsgui builds where stderr is discarded)
	activeLogPath, logCloser, logErr := logging.Setup(os.Getenv("TALLY_LOG_FILE"), 0)
	if logErr == nil && logCloser != nil {
		defer func() {
			_ = logCloser.Close()
		}()
	}

	// Clean up any stale .old binary or temp files from a previous self-update
	updater.CleanupOldBinary()

	justRestarted := updater.WasJustRestarted()
	if justRestarted {
		_ = os.Unsetenv(updater.RestartedEnvVar)
		log.Printf("[INFO] Restarted cleanly into version %s.", Version)
	}

	// Step 1: Parse CLI flags
	configFlag := flag.String("config", "", "Path to configuration YAML file")
	tallyURLFlag := flag.String("tally-url", "", "Tally ERP HTTP URL (e.g. http://localhost:9000)")
	listenFlag := flag.String("listen", "", "Listen address for MCP server (e.g. 0.0.0.0:8080)")
	transportFlag := flag.String("transport", "", "Transport mode: sse or stdio")
	apiKeyFlag := flag.String("api-key", "", "API key / Bearer token for local network MCP authentication")
	repoFlag := flag.String("repo", "", "GitHub repository for updates (owner/repo)")
	noTrayFlag := flag.Bool("no-tray", false, "Disable system tray and run in console mode")
	versionFlag := flag.Bool("version", false, "Print version and exit")
	checkUpdateFlag := flag.Bool("check-update", false, "Check for newer GitHub releases and exit")
	updateFlag := flag.Bool("update", false, "Download and apply the latest update, then exit")
	startupFlag := flag.String("startup", "", "Configure startup with Windows: enable, disable, or status")
	firewallFlag := flag.String("firewall", "", "Configure Windows Firewall rule: allow, remove, or status")
	initConfigFlag := flag.Bool("init-config", false, "Generate a default config.yaml in the current directory and exit")
	autoStartTallyFlag := flag.Bool("auto-start-tally", false, "Automatically start Tally ERP/Prime if not running")
	tallyPathFlag := flag.String("tally-path", "", "Path to tally.exe executable (e.g. C:\\Program Files\\TallyPrime\\tally.exe)")
	startTallyFlag := flag.Bool("start-tally", false, "Start Tally immediately if not running and exit")
	readOnlyFlag := flag.Bool("read-only", false, "Disable mutating MCP operations (tally_create_ledger, tally_create_voucher, etc.)")
	disableMDNSFlag := flag.Bool("disable-mdns", false, "Disable mDNS / ZeroConf (_tally-mcp._tcp) LAN discovery advertisement")
	login1ERPFlag := flag.Bool("1erp-login", false, "Log in to 1erp.work via browser (or with --1erp-token) to enable cloud relay")
	token1ERPFlag := flag.String("1erp-token", "", "Authenticate to 1erp.work using a device/API token (headless mode)")
	logout1ERPFlag := flag.Bool("1erp-logout", false, "Log out from 1erp.work and remove saved relay credentials")
	status1ERPFlag := flag.Bool("1erp-status", false, "Show 1erp.work login and relay configuration status")
	url1ERPFlag := flag.String("1erp-url", "", "Override 1erp.work server URL (default https://1erp.work)")

	flag.Parse()

	// Handle version
	if *versionFlag {
		fmt.Printf("tally-mcp %s (commit: %s, built: %s)\n", Version, Commit, BuildDate)
		return
	}

	// Handle init-config
	if *initConfigFlag {
		target := "config.yaml"
		if err := config.WriteDefaultConfigFile(target); err != nil {
			log.Fatalf("[ERROR] Failed to write config file: %v", err)
		}
		fmt.Printf("Default configuration file successfully created at %s\n", target)
		return
	}

	// Handle startup configuration
	if *startupFlag != "" {
		switch strings.ToLower(*startupFlag) {
		case "enable", "on", "yes", "true":
			if err := tray.SetAutoStart(true); err != nil {
				log.Fatalf("[ERROR] Failed to enable startup: %v", err)
			}
			fmt.Println("Successfully enabled: Tally MCP will start automatically when Windows boots.")
		case "disable", "off", "no", "false":
			if err := tray.SetAutoStart(false); err != nil {
				log.Fatalf("[ERROR] Failed to disable startup: %v", err)
			}
			fmt.Println("Successfully disabled: Tally MCP will no longer start with Windows.")
		case "status", "check":
			if tray.IsAutoStartEnabled() {
				fmt.Println("Start with Windows: Enabled")
			} else {
				fmt.Println("Start with Windows: Disabled")
			}
		default:
			log.Fatalf("Invalid -startup value '%s': choose enable, disable, or status", *startupFlag)
		}
		return
	}

	// Handle firewall configuration
	if *firewallFlag != "" {
		switch strings.ToLower(*firewallFlag) {
		case "allow", "enable", "add":
			targetPort := 8080
			if *listenFlag != "" {
				if _, pStr, err := net.SplitHostPort(*listenFlag); err == nil {
					if p, err := strconv.Atoi(pStr); err == nil && p > 0 {
						targetPort = p
					}
				}
			}
			fmt.Printf("Configuring Windows Firewall rule for Tally MCP (TCP port range %d-%d)...\n", targetPort, targetPort+10)
			if err := tray.ConfigureFirewallRule(0, targetPort); err != nil {
				log.Fatalf("[ERROR] Failed to configure Windows Firewall: %v", err)
			}
			fmt.Println("Successfully configured: Inbound TCP connections are allowed through Windows Firewall.")
		case "remove", "disable", "delete":
			fmt.Println("Removing Windows Firewall rule for Tally MCP...")
			if err := tray.RemoveFirewallRule(0); err != nil {
				log.Fatalf("[ERROR] Failed to remove Windows Firewall rule: %v", err)
			}
			fmt.Println("Successfully removed: Tally MCP Windows Firewall rule has been deleted.")
		case "status", "check":
			if tray.IsFirewallRuleConfigured() {
				fmt.Println("Windows Firewall: Allowed (TallyMCP inbound rule is active)")
			} else {
				fmt.Println("Windows Firewall: Not Configured (Run with --firewall allow or right-click system tray)")
			}
		default:
			log.Fatalf("Invalid -firewall value '%s': choose allow, remove, or status", *firewallFlag)
		}
		return
	}

	// Step 2: Load configuration
	cfg, configPath, err := config.Load(*configFlag)
	if err != nil {
		log.Printf("[WARN] Error loading configuration: %v (falling back to defaults)", err)
		cfg = config.DefaultConfig()
	}

	// CLI flags override config file
	if *tallyURLFlag != "" {
		cfg.Tally.URL = *tallyURLFlag
	}
	if *listenFlag != "" {
		cfg.Server.ListenAddress = *listenFlag
	}
	if *transportFlag != "" {
		cfg.Server.Transport = *transportFlag
	}
	if *apiKeyFlag != "" {
		cfg.Auth.APIKey = *apiKeyFlag
		cfg.Auth.Enabled = true
	}
	if *repoFlag != "" {
		cfg.Updater.GitHubRepo = *repoFlag
	}
	if *autoStartTallyFlag {
		cfg.Tally.AutoStart = true
	}
	if *tallyPathFlag != "" {
		cfg.Tally.ExePath = *tallyPathFlag
	}
	if *readOnlyFlag {
		cfg.Server.ReadOnly = true
	}
	if *disableMDNSFlag {
		cfg.Server.DisableMDNS = true
	}
	if *url1ERPFlag != "" {
		cfg.Relay.ServerURL = strings.TrimRight(*url1ERPFlag, "/")
	}

	// If config.yaml specifies a custom log file, switch the rotating file logger to it.
	if cfg.Log.File != "" && cfg.Log.File != activeLogPath {
		if newPath, newCloser, err := logging.Setup(cfg.Log.File, 0); err == nil && newCloser != nil {
			if logCloser != nil {
				_ = logCloser.Close()
			}
			activeLogPath = newPath
			logCloser = newCloser
		} else if err != nil {
			log.Printf("[WARN] Failed to open configured log file %q: %v", cfg.Log.File, err)
		}
	}

	// Handle 1erp.work login / logout / status flags
	if *login1ERPFlag {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		var (
			creds *relay.Credentials
			err   error
		)
		if *token1ERPFlag != "" {
			fmt.Printf("Verifying token with %s...\n", cfg.Relay.ServerURL)
			creds, err = relay.LoginWithToken(ctx, cfg.Relay.ServerURL, *token1ERPFlag, cfg.Relay.CredentialsFile)
		} else {
			fmt.Printf("Opening browser to log in to %s...\n", cfg.Relay.ServerURL)
			creds, err = relay.LoginWithBrowser(ctx, cfg.Relay.ServerURL, cfg.Relay.CredentialsFile)
		}
		if err != nil {
			log.Fatalf("[ERROR] 1erp.work login failed: %v", err)
		}
		fmt.Printf("Logged in to 1erp.work successfully!\n")
		fmt.Printf("  Account:   %s\n", creds.UserEmail)
		fmt.Printf("  Tenant ID: %s\n", creds.TenantID)
		fmt.Printf("  Device ID: %s (%s)\n", creds.DeviceID, creds.DeviceName)
		fmt.Printf("  Relay:     %s (read_only=%v)\n", creds.ServerURL, !cfg.Relay.AllowWrites)
		return
	}

	if *logout1ERPFlag {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := relay.Logout(ctx, cfg.Relay.CredentialsFile); err != nil {
			log.Fatalf("[ERROR] 1erp.work logout failed: %v", err)
		}
		fmt.Println("Logged out from 1erp.work. Local relay credentials removed.")
		return
	}

	if *status1ERPFlag {
		creds, err := relay.LoadCredentials(cfg.Relay.CredentialsFile)
		if err != nil {
			fmt.Printf("1erp.work Status: Not logged in (%v)\n", err)
			fmt.Println("Run with --1erp-login to authenticate and enable the 1erp.work relay.")
			return
		}
		fmt.Printf("1erp.work Status: Logged in\n")
		fmt.Printf("  Account:      %s\n", creds.UserEmail)
		fmt.Printf("  Tenant ID:    %s\n", creds.TenantID)
		fmt.Printf("  Device ID:    %s (%s)\n", creds.DeviceID, creds.DeviceName)
		fmt.Printf("  Server URL:   %s\n", creds.ServerURL)
		fmt.Printf("  Relay Active: %v (allow_writes=%v)\n", cfg.Relay.Enabled, cfg.Relay.AllowWrites)
		return
	}

	// Handle start-tally flag
	if *startTallyFlag {
		targetPath := *tallyPathFlag
		if targetPath == "" {
			targetPath = cfg.Tally.ExePath
		}
		fmt.Printf("Checking Tally connection at %s...\n", cfg.Tally.URL)
		tallyClient := tally.NewClient(cfg.Tally)
		ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		defer cancel()

		res, err := tallyClient.StartTally(ctx, targetPath, 30*time.Second)
		if err != nil {
			log.Fatalf("[ERROR] Failed to start Tally: %v", err)
		}
		if res.Status == "already_running" {
			fmt.Printf("Tally is already running and responding at %s (%d loaded companies)\n", cfg.Tally.URL, res.CompaniesCount)
		} else {
			fmt.Printf("Tally started successfully! Connected at %s (%d loaded companies)\n", cfg.Tally.URL, res.CompaniesCount)
			if res.ExePath != "" {
				fmt.Printf("Executable: %s\n", res.ExePath)
			}
		}
		return
	}

	// Handle check-update flag
	if *checkUpdateFlag {
		fmt.Printf("Checking for updates from GitHub repo: %s ...\n", cfg.Updater.GitHubRepo)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		info, err := updater.CheckForUpdate(ctx, Version, cfg.Updater.GitHubRepo)
		if err != nil {
			log.Fatalf("[ERROR] Update check failed: %v", err)
		}

		if info.HasUpdate {
			fmt.Printf("A new version is available: %s (Current: %s)\n", info.LatestVersion, Version)
			fmt.Printf("Asset: %s (%d bytes)\n", info.AssetName, info.AssetSize)
			fmt.Printf("Release Notes:\n%s\n", info.ReleaseNotes)
			fmt.Printf("To update, run: %s --update\n", filepath.Base(os.Args[0]))
		} else {
			fmt.Printf("You are running the latest version (%s). No updates available.\n", Version)
		}
		return
	}

	// Handle update flag
	if *updateFlag {
		fmt.Printf("Checking for updates from %s ...\n", cfg.Updater.GitHubRepo)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()

		info, err := updater.CheckForUpdate(ctx, Version, cfg.Updater.GitHubRepo)
		if err != nil {
			log.Fatalf("[ERROR] Update check failed: %v", err)
		}

		if !info.HasUpdate {
			fmt.Printf("Already running the latest version (%s). Nothing to update.\n", Version)
			return
		}

		fmt.Printf("Downloading and applying update %s (%s)...\n", info.LatestVersion, info.AssetName)
		err = updater.ApplyUpdate(ctx, info, func(downloaded, total int64) {
			if total > 0 {
				fmt.Printf("\rDownloading: %d%% (%d / %d bytes)", (downloaded*100)/total, downloaded, total)
			} else {
				fmt.Printf("\rDownloading: %d bytes", downloaded)
			}
		})
		fmt.Println()

		if err != nil {
			log.Fatalf("[ERROR] Failed to install update: %v", err)
		}

		fmt.Printf("Successfully updated to %s! Please restart %s.\n", info.LatestVersion, filepath.Base(os.Args[0]))
		return
	}

	// If no config file existed, write a default one in the working directory for convenience
	if configPath == "" {
		_ = config.WriteDefaultConfigFile("config.yaml")
	}

	// Step 3: Bind network listener for MCP Server (with automatic port conflict resolution)
	var (
		listener     net.Listener
		activePort   int
		portChanged  bool
		originalPort int
		mdnsAdv      *mdns.Advertiser
	)

	if cfg.Server.Transport != "stdio" {
		_, originalPort = mcp.ParseHostAndPort(cfg.Server.ListenAddress)

		var retryWindow time.Duration
		if justRestarted {
			retryWindow = 3 * time.Second
		}

		var err error
		listener, _, activePort, portChanged, err = mcp.BindAvailableListenerWithRetry(cfg.Server.ListenAddress, retryWindow)
		if err != nil {
			log.Fatalf("[FATAL] Failed to bind network port: %v", err)
		}

		mdnsAdv = mdns.Start(mdns.Config{
			Enabled: !cfg.Server.DisableMDNS,
			Port:    activePort,
			Version: Version,
		})

		printBanner(cfg, configPath, activePort, portChanged, originalPort)
	}

	// Step 4: Initialize Tally Client (auto-update loop starts once context & server are wired)
	tallyClient := tally.NewClient(cfg.Tally)

	// Quick check of Tally connection
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		status, err := tallyClient.Ping(ctx)
		if err != nil {
			log.Printf("[WARN] Tally connection check: Tally ERP is not responding at %s.", cfg.Tally.URL)
			if cfg.Tally.AutoStart {
				log.Printf("[INFO] Auto-start is enabled. Attempting to launch Tally ERP / TallyPrime...")
				startCtx, startCancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer startCancel()
				res, startErr := tallyClient.EnsureRunning(startCtx, 30*time.Second)
				if startErr != nil {
					log.Printf("[WARN] Auto-start failed: %v", startErr)
				} else if res.Connected {
					log.Printf("[INFO] Tally auto-started successfully! (%d loaded companies found)", res.CompaniesCount)
				}
			} else {
				exe, findErr := tallyClient.FindExecutable("")
				if findErr == nil && exe != "" {
					log.Printf("[INFO] Discovered Tally executable at: %s (Right-click tray -> 'Start Tally', pass --auto-start-tally, or call 'tally_start' tool)", exe)
				} else {
					log.Printf("[INFO] Please ensure Tally is open and server port 9000 is enabled.")
				}
			}
		} else {
			log.Printf("[INFO] Connected to Tally ERP! (%d loaded companies found)", status.CompaniesCount)
		}
	}()

	// Step 6: Initialize MCP Server
	srv := mcp.NewServer(cfg, tallyClient, Version)

	// Step 7: Handle OS signals for graceful shutdown
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// Periodically evict expired master-data and sync snapshot cache entries so idle RAM stays low
	tallyClient.StartCacheCleanup(ctx)

	if mdnsAdv != nil {
		srv.SetMDNSStatusProvider(mdnsAdv.Status)
	}

	var restartRequested atomic.Bool
	requestRestart := func(skipSpawn bool) error {
		if !restartRequested.CompareAndSwap(false, true) {
			// Restart already scheduled; ensure shutdown is triggered.
			cancel()
			return nil
		}
		if err := updater.PrepareRestart(skipSpawn); err != nil {
			restartRequested.Store(false)
			return err
		}
		cancel()
		return nil
	}

	dashPort := activePort
	if dashPort == 0 {
		dashPort = 8080
	}
	dashURL := fmt.Sprintf("http://localhost:%d", dashPort)

	// Step 7a: Background auto-updater (checks every 5 minutes by default, auto-downloads, installs & restarts)
	// Delay startup check briefly so an immediate restart never races tray window / server creation.
	var autoUpdater *updater.AutoUpdater
	autoUpdater = updater.NewAutoUpdater(updater.AutoConfig{
		CurrentVersion: Version,
		Repo:           cfg.Updater.GitHubRepo,
		CheckOnStartup: cfg.Updater.CheckOnStartup,
		StartupDelay:   5 * time.Second,
		Interval:       time.Duration(cfg.Updater.CheckIntervalSeconds) * time.Second,
		AutoApply:      cfg.Updater.AutoApply,
		OnAvailableFn: func(info *updater.UpdateInfo) {
			log.Println("==================================================================")
			log.Printf("🎉 A NEW VERSION IS AVAILABLE: %s (current: %s)", info.LatestVersion, Version)
			log.Printf("   Run '%s --update' to apply the update.", filepath.Base(os.Args[0]))
			log.Println("==================================================================")
			tray.UpdateTooltip(fmt.Sprintf("Tally MCP (%s) :%d - Update %s ready", Version, dashPort, info.LatestVersion))
		},
		OnUpdatingFn: func(info *updater.UpdateInfo) {
			tray.Notify("Tally MCP Auto-Update", fmt.Sprintf("Downloading and installing %s in background...", info.LatestVersion))
			tray.UpdateTooltip(fmt.Sprintf("Tally MCP (Downloading %s...)", info.LatestVersion))
		},
		OnRestartFn: func(info *updater.UpdateInfo) error {
			tray.Notify("Tally MCP Updated", fmt.Sprintf("Installed %s. Closing connections and restarting...", info.LatestVersion))
			return requestRestart(cfg.Server.Transport == "stdio")
		},
		OnErrorFn: func(info *updater.UpdateInfo, err error) {
			tray.NotifyError("Tally MCP Auto-Update Failed", fmt.Sprintf("Failed to update to %s: %v", info.LatestVersion, err))
			tray.UpdateTooltip(fmt.Sprintf("Tally MCP (%s) :%d - Update %s failed", Version, dashPort, info.LatestVersion))
		},
	})
	srv.SetUpdaterStatusProvider(autoUpdater.Status)
	if activeLogPath != "" {
		log.Printf("[INFO] Logging to %s", activeLogPath)
	}
	if !cfg.Updater.AutoApply {
		log.Printf("[WARN] Auto-update auto_apply is disabled (config=%q). Set updater.auto_apply: true to receive automatic updates.", configPath)
	}
	go autoUpdater.Run(ctx)

	// Step 7b: Initialize 1erp.work outbound relay (starts immediately if enabled and logged in,
	// or live-connects right after the user signs in from the system tray menu)
	allowRelayWrites := cfg.Relay.AllowWrites && !cfg.Server.ReadOnly
	relayClient := relay.NewClient(cfg.Relay.CredentialsFile, allowRelayWrites, Version, srv.ServeRelayMCP)
	srv.SetRelayStatusProvider(relayClient.Status)
	if cfg.Relay.Enabled {
		relayClient.Start(ctx)
	}

	serverDone := make(chan struct{})
	serverErrChan := make(chan error, 1)
	go func() {
		defer close(serverDone)
		if listener != nil {
			if err := srv.RunSSEWithListener(ctx, listener); err != nil {
				serverErrChan <- err
			}
		} else {
			if err := srv.Run(ctx); err != nil {
				serverErrChan <- err
			}
		}
	}()

	// Unified graceful shutdown: explicitly closes MCP HTTP/SSE/StreamableHTTP clients,
	// drains & closes the 1erp.work WebSocket relay (1001 Going Away), sends mDNS goodbye
	// packets, and releases Tally idle connections BEFORE process exit or execve restart.
	var shutdownOnce sync.Once
	shutdownAll := func() {
		shutdownOnce.Do(func() {
			cancel()

			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-serverDone
			}()

			wg.Add(1)
			go func() {
				defer wg.Done()
				relayClient.Stop()
			}()

			if mdnsAdv != nil {
				wg.Add(1)
				go func() {
					defer wg.Done()
					mdnsAdv.Shutdown()
				}()
			}

			wg.Add(1)
			go func() {
				defer wg.Done()
				tallyClient.Close()
			}()

			done := make(chan struct{})
			go func() {
				wg.Wait()
				close(done)
			}()

			select {
			case <-done:
				log.Println("[INFO] All connections closed cleanly.")
			case <-time.After(6 * time.Second):
				log.Println("[WARN] Shutdown drain ceiling reached; proceeding with exit.")
			}
		})
	}
	defer shutdownAll()

	// If headless mode is requested or stdio transport is used, run without tray
	if *noTrayFlag || cfg.Server.Transport == "stdio" {
		select {
		case err := <-serverErrChan:
			shutdownAll()
			log.Fatalf("[FATAL] Server terminated with error: %v", err)
		case <-ctx.Done():
			shutdownAll()
			log.Println("[INFO] Server exited cleanly.")
		}
		if restartRequested.Load() {
			if err := updater.CompleteRestart(); err != nil {
				log.Fatalf("[FATAL] Auto-restart failed: %v", err)
			}
		}
		return
	}

	// Step 8: Run System Tray (runs on main thread on Windows; blocks until exit)
	var (
		lastUpdateInfo *updater.UpdateInfo
		updateMu       sync.Mutex
	)

	trayCfg := tray.Config{
		Version:      Version,
		Port:         activePort,
		PortChanged:  portChanged,
		OriginalPort: originalPort,
		ListenURL:    dashURL,
		TallyURL:     cfg.Tally.URL,
		ConfigPath:   configPath,
		LogPath:      activeLogPath,
		GitHubRepo:   cfg.Updater.GitHubRepo,
		GetUpdateStatus: func() tray.UpdateStatus {
			st := autoUpdater.Status()
			return tray.UpdateStatus{
				State:               string(st.State),
				CurrentVersion:      st.CurrentVersion,
				LatestVersion:       st.LatestVersion,
				UpdateAvailable:     st.UpdateAvailable,
				DownloadProgress:    st.DownloadProgress,
				PendingRestart:      st.PendingRestart,
				ConsecutiveFailures: st.ConsecutiveFailures,
				LastError:           st.LastError,
			}
		},
		OnStartTally: func(c context.Context) (string, string, error) {
			res, err := tallyClient.StartTally(c, "", 30*time.Second)
			if err != nil {
				return "error", err.Error(), err
			}
			return res.Status, res.Message, nil
		},
		Get1ERPStatus: func() tray.RelayStatus {
			st := relayClient.Status()
			res := tray.RelayStatus{
				Enabled:   cfg.Relay.Enabled,
				LoggedIn:  st.LoggedIn,
				State:     string(st.State),
				UserEmail: st.UserEmail,
				ServerURL: st.ServerURL,
				LastError: st.LastError,
			}
			if res.ServerURL == "" {
				res.ServerURL = cfg.Relay.ServerURL
			}
			if !cfg.Relay.Enabled {
				if creds, err := relay.LoadCredentials(cfg.Relay.CredentialsFile); err == nil {
					res.LoggedIn = true
					res.UserEmail = creds.UserEmail
					if creds.ServerURL != "" {
						res.ServerURL = creds.ServerURL
					}
				}
			}
			return res
		},
		On1ERPLogin: func(c context.Context, req tray.LoginRequest) (string, bool, error) {
			opts := relay.BrowserLoginOptions{
				OnAuthURLReady: req.OnURLReady,
				OpenURL: func(authURL string) error {
					var err error
					switch req.Mode {
					case tray.LoginModeCopyURL:
						err = relay.CopyToClipboard(authURL)
					case tray.LoginModeDefaultBrowser:
						err = relay.OpenURLInDefaultBrowser(authURL)
					case tray.LoginModeSpecificBrowser:
						err = relay.OpenURLInBrowser(authURL, req.BrowserPath)
					default: // LoginModeLastBrowser
						err = relay.OpenURLInBrowser(authURL, req.BrowserPath)
					}
					if err != nil {
						return err
					}
					if req.OnDispatched != nil {
						req.OnDispatched()
					}
					return nil
				},
			}
			creds, err := relay.LoginWithBrowserOptions(c, cfg.Relay.ServerURL, cfg.Relay.CredentialsFile, opts)
			if err != nil {
				return "", false, err
			}
			if cfg.Relay.Enabled {
				relayClient.Start(ctx)
			}
			return creds.UserEmail, cfg.Relay.Enabled, nil
		},
		ListBrowsers: func() (*tray.BrowserOption, []tray.BrowserOption) {
			last, installed := relay.DetectBrowsers()
			var lastOpt *tray.BrowserOption
			if last != nil {
				lastOpt = &tray.BrowserOption{
					ID:   last.ID,
					Name: last.Name,
					Path: last.Path,
				}
			}
			opts := make([]tray.BrowserOption, 0, len(installed))
			for _, b := range installed {
				opts = append(opts, tray.BrowserOption{
					ID:   b.ID,
					Name: b.Name,
					Path: b.Path,
				})
			}
			return lastOpt, opts
		},
		CopyToClipboard: relay.CopyToClipboard,
		On1ERPLogout: func(c context.Context) error {
			relayClient.Stop()
			err := relay.Logout(c, cfg.Relay.CredentialsFile)
			relayClient.MarkLoggedOut()
			return err
		},
		OnCheckUpdate: func(c context.Context) (bool, string, string, error) {
			info, err := updater.CheckForUpdate(c, Version, cfg.Updater.GitHubRepo)
			if err != nil {
				return false, "", "", err
			}
			updateMu.Lock()
			lastUpdateInfo = info
			updateMu.Unlock()
			return info.HasUpdate, info.LatestVersion, info.ReleaseNotes, nil
		},
		OnApplyUpdate: func(c context.Context, progressFn func(downloaded, total int64)) error {
			updateMu.Lock()
			info := lastUpdateInfo
			updateMu.Unlock()

			if info == nil || !info.HasUpdate {
				var err error
				info, err = updater.CheckForUpdate(c, Version, cfg.Updater.GitHubRepo)
				if err != nil {
					return err
				}
				if !info.HasUpdate {
					return fmt.Errorf("already running the latest version (%s)", Version)
				}
			}
			return updater.ApplyUpdate(c, info, progressFn)
		},
		OnRestart: func() error {
			return requestRestart(false)
		},
		OnQuit: func() {
			cancel()
		},
	}

	if err := tray.Run(ctx, trayCfg); err != nil {
		log.Printf("[WARN] System tray error: %v", err)
	}

	// Shut down all active connections cleanly BEFORE completing restart or exiting
	shutdownAll()

	select {
	case err := <-serverErrChan:
		log.Fatalf("[FATAL] Server terminated with error: %v", err)
	default:
	}

	log.Println("[INFO] Server exited cleanly.")
	if restartRequested.Load() {
		if err := updater.CompleteRestart(); err != nil {
			log.Fatalf("[FATAL] Auto-restart failed: %v", err)
		}
	}
}

func printBanner(cfg *config.Config, configPath string, activePort int, portChanged bool, originalPort int) {
	fmt.Println(`
  ╔═══════════════════════════════════════════════════════════════════╗
  ║                      TALLY ERP MCP SERVER                         ║
  ║             Bridging AI Agents to Tally ERP & TallyPrime          ║
  ║                   Open Source (MIT License)                       ║
  ╚═══════════════════════════════════════════════════════════════════╝`)
	fmt.Printf("  • Version:        %s\n", Version)
	fmt.Printf("  • Tally URL:      %s\n", cfg.Tally.URL)
	fmt.Printf("  • MCP Transport:  %s\n", cfg.Server.Transport)
	if portChanged {
		fmt.Printf("  • Listen Address: port %d (auto-switched; port %d was busy)\n", activePort, originalPort)
	} else {
		fmt.Printf("  • Listen Address: %s\n", cfg.Server.ListenAddress)
	}
	if configPath != "" {
		fmt.Printf("  • Config File:    %s\n", configPath)
	} else {
		fmt.Printf("  • Config File:    Loaded defaults\n")
	}

	if cfg.Auth.Enabled {
		fmt.Printf("  • Auth Security:  Enabled (API key required)\n")
	} else {
		fmt.Printf("  • Auth Security:  Disabled (Open LAN access)\n")
	}
	if cfg.Tally.AutoStart {
		fmt.Printf("  • Auto-Start:     Enabled (Auto-launches Tally if stopped)\n")
	}
	if known, allowed := tray.FirewallRuleStatusCached(); known {
		if allowed {
			fmt.Printf("  • Win Firewall:   Allowed (Inbound TCP rule active)\n")
		} else {
			fmt.Printf("  • Win Firewall:   Not configured (Use tray menu -> 'Allow through Windows Firewall' or run --firewall allow)\n")
		}
	} else {
		fmt.Printf("  • Win Firewall:   Checking in background (run --firewall status to inspect)\n")
	}
	fmt.Printf("  • GitHub Repo:    %s\n", cfg.Updater.GitHubRepo)

	// Display local network IP addresses
	localIPs := getLocalIPs()
	if len(localIPs) > 0 {
		port := strconv.Itoa(activePort)
		if activePort == 0 {
			port = "8080"
		}
		fmt.Println("\n  LAN MCP Endpoints:")
		for _, ip := range localIPs {
			fmt.Printf("    -> Streamable HTTP: http://%s:%s/mcp  (Spec 2025-03-26)\n", ip, port)
			fmt.Printf("    -> Legacy SSE:      http://%s:%s/sse\n", ip, port)
		}
	}
	fmt.Println()
}

func getLocalIPs() []string {
	var ips []string
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ips
	}
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
			if ipnet.IP.To4() != nil {
				ips = append(ips, ipnet.IP.String())
			}
		}
	}
	return ips
}
