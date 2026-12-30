// Package main is the entrypoint for the UndineD daemon.
package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"undined-go/internal/api"
	"undined-go/internal/config"
	"undined-go/internal/constants"
	"undined-go/internal/launcher"
	"undined-go/internal/process"
	"undined-go/internal/security"
)

const version = "UndineD 0.1.0"

func findFrontendDir(extraCandidates ...string) string {
	candidates := append([]string{}, extraCandidates...)
	candidates = append(candidates,
		"./frontend",
		"../frontend",
	)

	exePath, err := os.Executable()
	if err == nil {
		exeDir := filepath.Dir(exePath)
		candidates = append([]string{
			filepath.Join(exeDir, "frontend"),
			filepath.Join(exeDir, "..", "frontend"),
		}, candidates...)
	}

	for _, c := range candidates {
		if c == "" {
			continue
		}
		indexPath := filepath.Join(c, "index.html")
		if _, err := os.Stat(indexPath); err == nil {
			return c
		}
	}
	return ""
}

func setupLogging(cfg *config.Config, mcpStdio bool) *os.File {
	if cfg == nil || cfg.General.LogFile == "" {
		return nil
	}
	logFilePath := cfg.General.LogFile
	if err := os.MkdirAll(filepath.Dir(logFilePath), 0700); err != nil {
		log.Printf("Warning: failed to create log directory for %s: %v", logFilePath, err)
		return nil
	}
	f, err := os.OpenFile(logFilePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		log.Printf("Warning: failed to open log file %s: %v", logFilePath, err)
		return nil
	}
	if mcpStdio || os.Getenv("UNDINED_DAEMON_CHILD") == "1" {
		log.SetOutput(f)
	} else {
		log.SetOutput(io.MultiWriter(os.Stderr, f))
	}
	return f
}

type daemonReadyMsg struct {
	Status        string `json:"status"`
	Error         string `json:"error,omitempty"`
	PID           int    `json:"pid,omitempty"`
	PIDFile       string `json:"pid_file,omitempty"`
	WebURL        string `json:"web_url,omitempty"`
	AuthTokenFile string `json:"auth_token_file,omitempty"`
	AuthToken     string `json:"auth_token,omitempty"`
	LogFile       string `json:"log_file,omitempty"`
}

func buildLaunchHostPort(host string, port int) string {
	normalized := strings.Trim(strings.TrimSpace(host), "[]")
	switch normalized {
	case "", "0.0.0.0":
		normalized = "127.0.0.1"
	case "::":
		normalized = "::1"
	}
	return net.JoinHostPort(normalized, strconv.Itoa(port))
}

func effectiveBrowserCmd(flagBrowser, cfgBrowser string) string {
	if b := strings.TrimSpace(flagBrowser); b != "" {
		return b
	}
	return strings.TrimSpace(cfgBrowser)
}

func readAuthTokenFile(tokenPath string) (string, error) {
	if strings.TrimSpace(tokenPath) == "" {
		return "", errors.New("auth token path must not be empty")
	}
	f, err := os.OpenFile(tokenPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", fmt.Errorf("failed to open auth token file %s: %w", tokenPath, err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("failed to stat auth token file %s: %w", tokenPath, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("auth token path %s is not a regular file", tokenPath)
	}
	if info.Mode().Perm()&0077 != 0 {
		return "", fmt.Errorf("auth token file %s has unsafe permissions %#o", tokenPath, info.Mode().Perm())
	}

	data, err := io.ReadAll(io.LimitReader(f, 1024))
	if err != nil {
		return "", fmt.Errorf("failed to read auth token file %s: %w", tokenPath, err)
	}
	token := strings.TrimSpace(string(data))
	if len(token) != 64 {
		return "", fmt.Errorf("auth token in %s has invalid length %d", tokenPath, len(token))
	}
	if _, err := hex.DecodeString(token); err != nil {
		return "", fmt.Errorf("auth token in %s is not valid hex: %w", tokenPath, err)
	}
	return token, nil
}

func requestBootstrapToken(baseURL, authToken string, client *http.Client) (string, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(baseURL), "/") + "/api/auth/bootstrap"
	req, err := http.NewRequest(http.MethodPost, endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("failed to build bootstrap request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(authToken))

	var httpClient *http.Client
	if client == nil {
		httpClient = &http.Client{Timeout: 5 * time.Second}
	} else {
		copied := *client
		httpClient = &copied
	}
	// Never follow HTTP redirects while carrying the Authorization: Bearer header.
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to request bootstrap token from %s: %w", endpoint, err)
	}
	defer resp.Body.Close()

	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if readErr != nil {
		return "", fmt.Errorf("failed to read bootstrap token response: %w", readErr)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("bootstrap token request failed (%s): %s", resp.Status, strings.TrimSpace(string(body)))
	}

	var payload struct {
		BootstrapToken string `json:"bootstrap_token"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", fmt.Errorf("failed to decode bootstrap token response: %w", err)
	}
	nonce := strings.TrimSpace(payload.BootstrapToken)
	if len(nonce) != 64 {
		return "", fmt.Errorf("bootstrap token response has invalid length %d", len(nonce))
	}
	if _, err := hex.DecodeString(nonce); err != nil {
		return "", fmt.Errorf("bootstrap token response is not valid hex: %w", err)
	}
	return nonce, nil
}

func resolveDataDir(cfg *config.Config) string {
	dataDir := constants.DefaultDataDir
	if cfg != nil {
		if trimmed := strings.TrimSpace(cfg.General.DataDir); trimmed != "" {
			dataDir = trimmed
		}
	}
	expanded := config.ExpandPath(dataDir)
	if abs, err := filepath.Abs(expanded); err == nil {
		return abs
	}
	return filepath.Clean(expanded)
}

func resolveBrowserProfileDir(cfg *config.Config) string {
	return filepath.Join(resolveDataDir(cfg), constants.BrowserProfileDirName)
}

func launchAppWindow(cfg *config.Config, browserFlag, hostPort, nonce string) error {
	targetURL := fmt.Sprintf("http://%s/?bootstrap=%s", hostPort, url.QueryEscape(nonce))
	var cfgBrowser string
	if cfg != nil {
		cfgBrowser = cfg.General.BrowserCmd
	}
	preferredBrowser := config.ExpandPath(effectiveBrowserCmd(browserFlag, cfgBrowser))
	return launcher.OpenAppWindow(targetURL, preferredBrowser, resolveBrowserProfileDir(cfg))
}

func openExistingDaemonAppWindow(cfg *config.Config, browserFlag string) error {
	if cfg == nil {
		return errors.New("configuration must not be nil")
	}
	if cfg.General.Port <= 0 {
		return fmt.Errorf("cannot target running daemon on invalid configured port %d (pass --port to override)", cfg.General.Port)
	}
	tokenPath := filepath.Join(resolveDataDir(cfg), constants.AuthTokenFileName)
	authToken, err := readAuthTokenFile(tokenPath)
	if err != nil {
		return err
	}

	launchHostPort := buildLaunchHostPort(cfg.General.Host, cfg.General.Port)
	nonce, err := requestBootstrapToken("http://"+launchHostPort, authToken, nil)
	if err != nil {
		return err
	}

	return launchAppWindow(cfg, browserFlag, launchHostPort, nonce)
}

func reopenRunningAppOrExit(pid int, cfg *config.Config, browserFlag string) {
	if openErr := openExistingDaemonAppWindow(cfg, browserFlag); openErr != nil {
		fmt.Fprintf(os.Stderr, "Error: UndineD is already running (PID: %d), and opening app window failed: %v\n", pid, openErr)
		os.Exit(1)
	}
	fmt.Printf("UndineD is already running (PID: %d). Opened standalone app window.\n", pid)
	os.Exit(0)
}

func sendDaemonMsg(pipe *os.File, msg daemonReadyMsg) {
	if pipe == nil {
		return
	}
	_ = json.NewEncoder(pipe).Encode(msg)
	_ = pipe.Close()
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "config" {
		os.Exit(runConfigCommand(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "auth" {
		os.Exit(runAuthCommand(os.Args[2:]))
	}

	var configPath string
	var host string
	var port int
	var mcpStdio bool
	var logLevel string
	var showVersion bool
	var renewToken bool
	var noServer bool
	var daemonMode bool
	var quitMode bool
	var pidFileFlag string
	var showConfig bool
	var getConfigKey string
	var setConfigVal string
	var editConfig bool
	var showConfigPath bool
	var openApp bool
	var browserFlag string
	var autoReload bool

	flag.StringVar(&configPath, "config", "", "Path to config.toml configuration file.")
	flag.StringVar(&configPath, "C", "", "Path to config.toml configuration file (shorthand).")
	flag.StringVar(&host, "host", "", "Host to bind Web UI and API (overrides config).")
	flag.IntVar(&port, "port", 0, "Port number to bind Web UI and API (overrides config).")
	flag.IntVar(&port, "p", 0, "Port number to bind Web UI and API (shorthand).")
	flag.BoolVar(&mcpStdio, "mcp-stdio", false, "Run in MCP STDIO mode (JSON-RPC 2.0 over stdin/stdout).")
	flag.BoolVar(&autoReload, "auto-reload", false, "Automatically re-exec --mcp-stdio in place when the undined binary or config.toml changes.")
	flag.StringVar(&logLevel, "log-level", "", "Logging level (debug, info, warning, error).")
	flag.BoolVar(&showVersion, "version", false, "Print version and exit.")
	flag.BoolVar(&showVersion, "v", false, "Print version and exit (shorthand).")
	flag.BoolVar(&renewToken, "renew-token", false, "Renew authentication token (generates a new token and overwrites auth_token file).")
	flag.BoolVar(&noServer, "no-server", false, "Do not start the HTTP server (useful with --renew-token to only rotate token and exit).")
	flag.BoolVar(&daemonMode, "daemon", false, "Run UndineD as a background daemon detached from terminal.")
	flag.BoolVar(&daemonMode, "d", false, "Run UndineD as a background daemon (shorthand).")
	flag.BoolVar(&quitMode, "quit", false, "Terminate running UndineD daemon instance.")
	flag.BoolVar(&quitMode, "q", false, "Terminate running UndineD daemon instance (shorthand).")
	flag.StringVar(&pidFileFlag, "pid-file", "", "Path to PID file (overrides config).")
	flag.BoolVar(&showConfig, "show-config", false, "Print active configuration and exit.")
	flag.StringVar(&getConfigKey, "config-get", "", "Print value of a config setting (e.g. patchwork.delegate-users) and exit.")
	flag.StringVar(&setConfigVal, "config-set", "", "Set a config setting in section.key=value format and exit.")
	flag.BoolVar(&editConfig, "config-edit", false, "Open configuration file in $EDITOR and exit.")
	flag.BoolVar(&editConfig, "edit-config", false, "Open configuration file in $EDITOR (shorthand).")
	flag.BoolVar(&showConfigPath, "config-path", false, "Print active configuration file path and exit.")
	flag.BoolVar(&openApp, "open-app", false, "Automatically launch the Web UI in a standalone browser app window after startup.")
	flag.StringVar(&browserFlag, "browser", "", "Explicit browser executable name or path for --open-app (overrides config and auto-detection).")

	flag.Parse()

	if showVersion {
		fmt.Println(version)
		os.Exit(0)
	}

	if showConfigPath {
		if err := doShowConfigPath(configPath); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	if showConfig {
		if err := doShowConfig(configPath); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	if getConfigKey != "" {
		if err := doConfigGet(configPath, getConfigKey); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	if setConfigVal != "" {
		if err := doConfigSet(configPath, setConfigVal); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	if editConfig {
		if err := doConfigEdit(configPath); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	if mcpStdio && daemonMode {
		fmt.Fprintln(os.Stderr, "Error: --daemon cannot be used with --mcp-stdio (STDIO mode requires interactive stdin/stdout).")
		os.Exit(1)
	}

	if quitMode {
		cfg, err := config.Load(configPath)
		if err != nil && configPath != "" {
			log.Fatalf("Failed to load specified config %s: %v", configPath, err)
		}
		if cfg == nil {
			cfg = config.NewDefaultConfig()
		}
		pidFile := cfg.General.PIDFile
		if pidFileFlag != "" {
			pidFile = config.ExpandPath(pidFileFlag)
		}

		pid, running, err := process.CheckRunning(pidFile)
		if err != nil {
			if os.IsNotExist(err) {
				fmt.Printf("UndineD is not running (PID file %s does not exist).\n", pidFile)
				os.Exit(0)
			}
			fmt.Fprintf(os.Stderr, "Error reading PID file %s: %v\n", pidFile, err)
			os.Exit(1)
		}

		if !running {
			_ = process.RemovePIDFile(pidFile)
			fmt.Printf("UndineD is not running (removed stale PID file %s).\n", pidFile)
			os.Exit(0)
		}

		fmt.Printf("Stopping UndineD (PID %d)...\n", pid)
		if err := process.TerminateProcess(pid, 5*time.Second); err != nil {
			fmt.Fprintf(os.Stderr, "Failed to terminate UndineD (PID %d): %v\n", pid, err)
			os.Exit(1)
		}
		_ = process.RemovePIDFile(pidFile)
		fmt.Printf("UndineD (PID %d) stopped successfully.\n", pid)
		os.Exit(0)
	}

	isDaemonChild := os.Getenv("UNDINED_DAEMON_CHILD") == "1"
	var readyPipe *os.File
	if isDaemonChild {
		readyPipe = os.NewFile(uintptr(3), "ready_pipe")
	}

	if daemonMode && !isDaemonChild {
		// Parent process in daemon mode: check if already running, fork child with setsid, wait for readiness, print info and exit.
		cfg, err := config.Load(configPath)
		if err != nil && configPath != "" {
			log.Fatalf("Failed to load specified config %s: %v", configPath, err)
		}
		if cfg == nil {
			cfg = config.NewDefaultConfig()
		}
		if host != "" {
			cfg.General.Host = host
		}
		if port != 0 {
			cfg.General.Port = port
		}
		pidFile := cfg.General.PIDFile
		if pidFileFlag != "" {
			pidFile = config.ExpandPath(pidFileFlag)
		}

		if pid, running, _ := process.CheckRunning(pidFile); running {
			if openApp && !noServer {
				reopenRunningAppOrExit(pid, cfg, browserFlag)
			}
			fmt.Fprintf(os.Stderr, "Error: UndineD is already running (PID: %d). Use 'undined --quit' to stop it.\n", pid)
			os.Exit(1)
		}

		readyR, readyW, err := os.Pipe()
		if err != nil {
			log.Fatalf("Failed to create pipe for daemonization: %v", err)
		}

		exe, err := os.Executable()
		if err != nil {
			log.Fatalf("Failed to determine executable path: %v", err)
		}

		cmd := exec.Command(exe, os.Args[1:]...)
		cmd.Env = append(os.Environ(), "UNDINED_DAEMON_CHILD=1")
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Setsid: true,
		}
		devNull, err := os.Open(os.DevNull)
		if err == nil {
			cmd.Stdin = devNull
			cmd.Stdout = devNull
			cmd.Stderr = devNull
			defer devNull.Close()
		}
		cmd.ExtraFiles = []*os.File{readyW}

		if err := cmd.Start(); err != nil {
			log.Fatalf("Failed to spawn daemon process: %v", err)
		}
		_ = readyW.Close()

		resultChan := make(chan daemonReadyMsg, 1)
		errChan := make(chan error, 1)

		go func() {
			decoder := json.NewDecoder(readyR)
			var msg daemonReadyMsg
			if err := decoder.Decode(&msg); err != nil {
				errChan <- err
				return
			}
			resultChan <- msg
		}()

		select {
		case msg := <-resultChan:
			_ = readyR.Close()
			if msg.Status != "ok" {
				fmt.Fprintf(os.Stderr, "Failed to start UndineD daemon: %s\n", msg.Error)
				os.Exit(1)
			}
			fmt.Println()
			fmt.Println("=================================================================")
			fmt.Println(" Starting Project UndineD (Linux Kernel MUA Daemon & Web UI)")
			fmt.Println("=================================================================")
			fmt.Printf("🚀 Web UI running at:    %s (Token authentication required)\n", msg.WebURL)
			fmt.Printf("🤖 MCP Server tool:      undined --mcp-stdio\n")
			fmt.Printf("🔑 Auth Token file:      %s\n", msg.AuthTokenFile)
			fmt.Printf("🔑 Authentication Token: %s\n", msg.AuthToken)
			if msg.LogFile != "" {
				fmt.Printf("📝 Log file:             %s\n", msg.LogFile)
			}
			fmt.Printf("📌 PID file:             %s (PID: %d)\n", msg.PIDFile, msg.PID)
			fmt.Println("=================================================================")
			fmt.Printf("Daemon started in background. To terminate, run: undined --quit\n\n")
			os.Exit(0)
		case err := <-errChan:
			_ = readyR.Close()
			_ = cmd.Wait()
			fmt.Fprintf(os.Stderr, "Daemon child process failed during startup: %v\n", err)
			os.Exit(1)
		case <-time.After(10 * time.Second):
			_ = readyR.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			fmt.Fprintf(os.Stderr, "Timed out waiting for daemon to start\n")
			os.Exit(1)
		}
	}

	// Always set process comm name to undined on Linux
	process.SetProcessName("undined")

	// 1. Load configuration
	confFile := config.FindConfigFile(configPath)
	cfg, err := config.Load(configPath)
	if err != nil {
		if configPath != "" {
			if isDaemonChild {
				sendDaemonMsg(readyPipe, daemonReadyMsg{
					Status: "error",
					Error:  fmt.Sprintf("Failed to load specified config %s: %v", configPath, err),
				})
				os.Exit(1)
			}
			log.Fatalf("Failed to load specified config %s: %v", configPath, err)
		}
		cfg = config.NewDefaultConfig()
	}

	if host != "" {
		cfg.General.Host = host
	}
	if port != 0 {
		cfg.General.Port = port
	}
	if logLevel != "" {
		cfg.General.LogLevel = logLevel
	}
	if pidFileFlag != "" {
		cfg.General.PIDFile = config.ExpandPath(pidFileFlag)
	}
	pidFile := cfg.General.PIDFile

	if !mcpStdio && !noServer && openApp && !isDaemonChild {
		if pid, running, _ := process.CheckRunning(pidFile); running && pid != os.Getpid() {
			reopenRunningAppOrExit(pid, cfg, browserFlag)
		}
	}

	// 2. Set up logging to file
	logFileHandle := setupLogging(cfg, mcpStdio)
	if logFileHandle != nil {
		defer logFileHandle.Close()
	}

	if mcpStdio {
		fmt.Fprintf(os.Stderr, "UndineD MCP running. Log file: %s\n", cfg.General.LogFile)
	} else if !isDaemonChild {
		log.Printf("UndineD log file: %s", cfg.General.LogFile)
	}

	// Check if already running (for server modes)
	if !mcpStdio && !noServer {
		pid, running, err := process.CheckRunning(pidFile)
		if err != nil {
			log.Printf("Warning: error reading existing PID file %s: %v (overwriting)", pidFile, err)
		} else if running && pid != os.Getpid() {
			errMsg := fmt.Sprintf("UndineD is already running (PID: %d). Use 'undined --quit' to stop it.", pid)
			if isDaemonChild {
				sendDaemonMsg(readyPipe, daemonReadyMsg{
					Status: "error",
					Error:  errMsg,
				})
				os.Exit(1)
			}
			log.Fatalf("%s", errMsg)
		}
	}

	// 3. Initialize common storage and LKML subsystems
	base, err := InitBaseRuntime(cfg, !mcpStdio && !noServer)
	if err != nil {
		errMsg := err.Error()
		if isDaemonChild {
			sendDaemonMsg(readyPipe, daemonReadyMsg{
				Status: "error",
				Error:  errMsg,
			})
			os.Exit(1)
		}
		log.Fatalf("%s", errMsg)
	}
	base.ConfigPath = confFile
	defer func() {
		if closeErr := base.Close(); closeErr != nil {
			log.Printf("Warning: database close error: %v", closeErr)
		}
	}()

	// Mode A: MCP STDIO Server Mode
	if mcpStdio {
		if openApp {
			log.Printf("Warning: --open-app is ignored when --mcp-stdio is active")
		}
		// In STDIO mode, stdout is strictly reserved for JSON-RPC messages.
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		if err := runMCPSTDIO(ctx, base, confFile, autoReload); err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) {
			fmt.Fprintf(os.Stderr, "MCP STDIO error: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if autoReload {
		log.Printf("Warning: --auto-reload is only supported with --mcp-stdio and will be ignored")
	}

	// Mode B: Main Daemon Web UI and REST API Mode
	sec, err := security.NewSecurityManager(cfg.General.Host, cfg.General.Port, cfg.General.DataDir, renewToken)
	if err != nil {
		errMsg := fmt.Sprintf("Failed to initialize security auth token: %v", err)
		if isDaemonChild {
			sendDaemonMsg(readyPipe, daemonReadyMsg{
				Status: "error",
				Error:  errMsg,
			})
			os.Exit(1)
		}
		log.Fatalf("%s", errMsg)
	}

	if renewToken {
		log.Printf("UndineD security token renewed. Token SHA-256 fingerprint: %s", sec.TokenFingerprint())
	} else {
		log.Printf("UndineD security initialized. Token SHA-256 fingerprint: %s", sec.TokenFingerprint())
	}

	if noServer {
		if openApp {
			log.Printf("Warning: --open-app is ignored when --no-server is active")
		}
		fmt.Println()
		fmt.Println("=================================================================")
		if renewToken {
			fmt.Println(" UndineD Authentication Token Renewed")
		} else {
			fmt.Println(" UndineD Authentication Token")
		}
		fmt.Println("=================================================================")
		fmt.Printf("🔑 Auth Token file:      %s\n", sec.TokenPath)
		fmt.Printf("🔑 Authentication Token: %s\n", sec.Token)
		tokenURL := fmt.Sprintf("http://%s/?token=%s", buildLaunchHostPort(cfg.General.Host, cfg.General.Port), sec.Token)
		fmt.Printf("🚀 Web UI URL:           %s\n", tokenURL)
		if cfg.General.LogFile != "" {
			fmt.Printf("📝 Log file:             %s\n", cfg.General.LogFile)
		}
		fmt.Println("=================================================================")
		fmt.Println()
		return
	}

	frontendDir := findFrontendDir()
	daemonRuntime := BuildDaemonRuntime(base, sec, frontendDir)
	apiServer := daemonRuntime.APIServer
	poller := daemonRuntime.Poller

	serverAddr := net.JoinHostPort(strings.Trim(strings.TrimSpace(cfg.General.Host), "[]"), strconv.Itoa(cfg.General.Port))
	ln, err := net.Listen("tcp", serverAddr)
	if err != nil {
		errMsg := fmt.Sprintf("failed to listen on %s: %v", serverAddr, err)
		if isDaemonChild {
			sendDaemonMsg(readyPipe, daemonReadyMsg{
				Status: "error",
				Error:  errMsg,
			})
			os.Exit(1)
		}
		log.Fatalf("%s", errMsg)
	}
	defer ln.Close()

	if err := process.WritePIDFile(pidFile, os.Getpid()); err != nil {
		errMsg := fmt.Sprintf("failed to write PID file %s: %v", pidFile, err)
		if isDaemonChild {
			sendDaemonMsg(readyPipe, daemonReadyMsg{
				Status: "error",
				Error:  errMsg,
			})
			os.Exit(1)
		}
		log.Fatalf("%s", errMsg)
	}
	defer process.RemovePIDFile(pidFile)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	actualPort := cfg.General.Port
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok && tcpAddr.Port > 0 {
		actualPort = tcpAddr.Port
	}
	if actualPort != sec.Port {
		sec.RegisterPort(actualPort)
	}
	launchHostPort := buildLaunchHostPort(cfg.General.Host, actualPort)
	tokenURL := fmt.Sprintf("http://%s/?token=%s", launchHostPort, sec.Token)

	if syncer := daemonRuntime.Syncer; syncer != nil {
		go syncer.Start(ctx)
	} else if poller != nil {
		go poller.Start(ctx)
	}
	apiServer.StartDataVersionWatcher(ctx, 2*time.Second)

	srv := &http.Server{
		Handler: apiServer.Router(),
	}

	go func() {
		if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTP server failed: %v", err)
		}
	}()

	if isDaemonChild {
		sendDaemonMsg(readyPipe, daemonReadyMsg{
			Status:        "ok",
			PID:           os.Getpid(),
			PIDFile:       pidFile,
			WebURL:        tokenURL,
			AuthTokenFile: sec.TokenPath,
			AuthToken:     sec.Token,
			LogFile:       cfg.General.LogFile,
		})
	} else {
		fmt.Println()
		fmt.Println("=================================================================")
		fmt.Println(" Starting Project UndineD (Linux Kernel MUA Daemon & Web UI)")
		fmt.Println("=================================================================")
		fmt.Printf("🚀 Web UI running at:    %s (Token authentication required)\n", tokenURL)
		fmt.Printf("🤖 MCP Server tool:      undined --mcp-stdio\n")
		fmt.Printf("🔑 Auth Token file:      %s\n", sec.TokenPath)
		fmt.Printf("🔑 Authentication Token: %s\n", sec.Token)
		if cfg.General.LogFile != "" {
			fmt.Printf("📝 Log file:             %s\n", cfg.General.LogFile)
		}
		fmt.Printf("📌 PID file:             %s (PID: %d)\n", pidFile, os.Getpid())
		fmt.Println("=================================================================")
		fmt.Println()
	}

	if openApp {
		nonce, issueErr := apiServer.Bootstrap.Issue(api.DefaultBootstrapTTL)
		if issueErr != nil {
			log.Printf("Warning: failed to generate bootstrap token for --open-app: %v", issueErr)
		} else if launchErr := launchAppWindow(cfg, browserFlag, launchHostPort, nonce); launchErr != nil {
			log.Printf("Warning: failed to open desktop app window: %v", launchErr)
		}
	}

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	<-sigChan

	log.Println("Shutting down UndineD gracefully...")
	cancel()

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("Server shutdown error: %v", err)
	}
	apiServer.CancelGmailOAuth()
	if apiServer.Translate != nil {
		apiServer.Translate.Close()
	}

	_ = process.RemovePIDFile(pidFile)
	log.Println("UndineD daemon terminated.")
}
