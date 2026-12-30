package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"undined-go/internal/config"
	"undined-go/internal/gmail"
	"undined-go/internal/launcher"
)

const defaultAuthLoginTimeout = 3 * time.Minute

type authCommandDeps struct {
	stdout      io.Writer
	stderr      io.Writer
	stdin       io.Reader
	manualInput io.Reader
	endpoints   gmail.Endpoints
	httpClient  *http.Client
	openBrowser func(authURL string) error
}

func (d authCommandDeps) writers() (io.Writer, io.Writer, io.Reader) {
	stdout := d.stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := d.stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	stdin := d.stdin
	if stdin == nil {
		stdin = os.Stdin
	}
	return stdout, stderr, stdin
}

func (d authCommandDeps) resolvedEndpoints() (gmail.Endpoints, error) {
	if d.endpoints != (gmail.Endpoints{}) {
		return d.endpoints, nil
	}
	return resolveLoopbackEndpointsFromEnv()
}

// resolveLoopbackEndpointsFromEnv allows E2E tests running the compiled undined binary
// to point CLI OAuth requests at an isolated loopback mock server without risking
// redirection of production credentials to remote hosts.
func resolveLoopbackEndpointsFromEnv() (gmail.Endpoints, error) {
	var ep gmail.Endpoints
	parseLoopback := func(envKey string) (string, error) {
		raw := strings.TrimSpace(os.Getenv(envKey))
		if raw == "" {
			return "", nil
		}
		u, err := url.Parse(raw)
		if err != nil {
			return "", fmt.Errorf("invalid %s: %w", envKey, err)
		}
		if u.Opaque != "" {
			return "", fmt.Errorf("invalid %s: opaque URLs are not allowed", envKey)
		}
		if u.User != nil {
			return "", fmt.Errorf("invalid %s: userinfo credentials are not allowed", envKey)
		}
		scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
		if scheme != "http" && scheme != "https" {
			return "", fmt.Errorf("invalid %s: unsupported URL scheme %q", envKey, u.Scheme)
		}
		host := strings.ToLower(strings.TrimSpace(u.Hostname()))
		if host != "127.0.0.1" && host != "localhost" && host != "::1" {
			return "", fmt.Errorf("invalid %s: non-loopback host %q is not allowed", envKey, u.Hostname())
		}
		return raw, nil
	}
	var err error
	if ep.AuthURL, err = parseLoopback("UNDINED_GMAIL_AUTH_URL"); err != nil {
		return gmail.Endpoints{}, err
	}
	if ep.TokenURL, err = parseLoopback("UNDINED_GMAIL_TOKEN_URL"); err != nil {
		return gmail.Endpoints{}, err
	}
	if ep.RevokeURL, err = parseLoopback("UNDINED_GMAIL_REVOKE_URL"); err != nil {
		return gmail.Endpoints{}, err
	}
	if ep.ProfileURL, err = parseLoopback("UNDINED_GMAIL_PROFILE_URL"); err != nil {
		return gmail.Endpoints{}, err
	}
	return ep, nil
}

func runAuthCommand(args []string) int {
	return runAuthCommandWithDeps(args, authCommandDeps{
		stdout: os.Stdout,
		stderr: os.Stderr,
		stdin:  os.Stdin,
	})
}

func runAuthCommandWithDeps(args []string, deps authCommandDeps) int {
	stdout, stderr, _ := deps.writers()

	configPath, rest, err := extractLeadingConfigFlag(args)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n\n", err)
		printAuthHelp(stderr)
		return 1
	}

	if len(rest) == 0 {
		printAuthHelp(stdout)
		return 0
	}

	provider := strings.ToLower(strings.TrimSpace(rest[0]))
	switch provider {
	case "gmail":
		return runAuthGmailCommand(rest[1:], configPath, deps)
	case "help", "-h", "--help":
		printAuthHelp(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "Error: unknown auth provider %q\n\n", rest[0])
		printAuthHelp(stderr)
		return 1
	}
}

func runAuthGmailCommand(args []string, defaultConfig string, deps authCommandDeps) int {
	stdout, stderr, _ := deps.writers()

	leadingCfg, rest, err := extractLeadingConfigFlag(args)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n\n", err)
		printAuthGmailHelp(stderr)
		return 1
	}
	if leadingCfg != "" {
		defaultConfig = leadingCfg
	}

	if len(rest) == 0 {
		printAuthGmailHelp(stdout)
		return 0
	}

	subcmd := strings.ToLower(strings.TrimSpace(rest[0]))
	switch subcmd {
	case "login":
		return runAuthGmailLogin(rest[1:], defaultConfig, deps)
	case "status":
		return runAuthGmailStatus(rest[1:], defaultConfig, deps)
	case "logout":
		return runAuthGmailLogout(rest[1:], defaultConfig, deps)
	case "help", "-h", "--help":
		printAuthGmailHelp(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "Error: unknown gmail auth subcommand %q\n\n", rest[0])
		printAuthGmailHelp(stderr)
		return 1
	}
}

func extractLeadingConfigFlag(args []string) (string, []string, error) {
	var configPath string
	i := 0
	for i < len(args) {
		arg := args[i]
		switch {
		case arg == "-C" || arg == "--config":
			if i+1 >= len(args) {
				return "", nil, fmt.Errorf("missing path after %s", arg)
			}
			configPath = args[i+1]
			i += 2
		case strings.HasPrefix(arg, "--config="):
			configPath = strings.TrimPrefix(arg, "--config=")
			i++
		case strings.HasPrefix(arg, "-C="):
			configPath = strings.TrimPrefix(arg, "-C=")
			i++
		default:
			return configPath, args[i:], nil
		}
	}
	return configPath, nil, nil
}

func runAuthGmailLogin(args []string, defaultConfig string, deps authCommandDeps) int {
	stdout, stderr, stdin := deps.writers()

	var configPath string
	var noBrowser bool
	var mcpMode bool
	var port int
	timeout := defaultAuthLoginTimeout

	fs := flag.NewFlagSet("undined auth gmail login", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&configPath, "config", defaultConfig, "Path to config.toml configuration file")
	fs.StringVar(&configPath, "C", defaultConfig, "Path to config.toml configuration file (shorthand)")
	fs.BoolVar(&noBrowser, "no-browser", false, "Print authorization URL and read pasted callback URL from stdin")
	fs.BoolVar(&mcpMode, "mcp", false, "Authenticate the dedicated MCP/agentic Gmail OAuth client and token file")
	fs.IntVar(&port, "port", 0, "Loopback OAuth callback port (0 for ephemeral)")
	fs.DurationVar(&timeout, "timeout", defaultAuthLoginTimeout, "Authorization flow timeout")
	fs.Usage = func() {
		printAuthGmailLoginHelp(stderr)
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "Error: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return 1
	}
	if port < 0 || port > 65535 {
		fmt.Fprintf(stderr, "Error: invalid loopback port %d (must be 0..65535)\n", port)
		return 1
	}
	if timeout <= 0 {
		fmt.Fprintf(stderr, "Error: timeout must be positive\n")
		return 1
	}

	cfg, err := loadAuthConfig(configPath)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}

	var clientID, clientSecret string
	if mcpMode {
		clientID, clientSecret, err = cfg.Gmail.ResolveMCPClientCredentials()
	} else {
		clientID, clientSecret, err = cfg.Gmail.ResolveClientCredentials()
	}
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}

	endpoints, err := deps.resolvedEndpoints()
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	var store *gmail.TokenStore
	if mcpMode {
		if err := cfg.Gmail.ValidateMCPTokenFile(resolveDataDir(cfg)); err != nil {
			fmt.Fprintf(stderr, "Error: %v\n", err)
			return 1
		}
		store = gmail.NewTokenStoreAtPath(cfg.Gmail.ResolveMCPTokenPath(resolveDataDir(cfg)), clientID, clientSecret, endpoints, deps.httpClient)
	} else {
		store = gmail.NewTokenStore(resolveDataDir(cfg), clientID, clientSecret, endpoints, deps.httpClient)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	scope := gmail.DefaultOAuthScope
	if mcpMode {
		scope = gmail.MCPReadOnlyOAuthScope
	}
	opts := gmail.OAuthFlowOptions{
		Port:      port,
		LoginHint: strings.TrimSpace(cfg.Gmail.Email),
		Scope:     scope,
		Timeout:   timeout,
		OnURLReady: func(authURL, redirectURI string) {
			if noBrowser {
				fmt.Fprintf(stdout, "Open the following URL in your browser to authorize Gmail access:\n\n  %s\n\n", authURL)
				fmt.Fprintf(stdout, "After authorizing, paste the redirected %s URL here and press Enter:\n", redirectURI)
				return
			}
			fmt.Fprintf(stdout, "Opening browser for Gmail authorization...\nIf the browser does not open automatically, visit:\n\n  %s\n\n", authURL)
		},
	}

	if noBrowser {
		if deps.manualInput != nil {
			opts.ManualURLReader = deps.manualInput
		} else {
			opts.ManualURLReader = stdin
		}
	} else {
		if deps.manualInput != nil {
			opts.ManualURLReader = deps.manualInput
		}
		openFn := deps.openBrowser
		if openFn == nil {
			openFn = func(authURL string) error {
				return openAuthURLInBrowser(cfg, authURL)
			}
		}
		opts.OpenBrowser = func(authURL string) error {
			if openErr := openFn(authURL); openErr != nil {
				fmt.Fprintf(stderr, "Warning: could not launch browser automatically: %v\n", openErr)
				return openErr
			}
			return nil
		}
	}

	tok, err := gmail.RunLoopbackAuthFlow(ctx, store, clientID, clientSecret, endpoints, opts)
	if err != nil {
		fmt.Fprintf(stderr, "Error: gmail login failed: %v\n", err)
		return 1
	}

	email := strings.TrimSpace(tok.Email)
	if email == "" {
		email = "(unknown)"
	}
	expiry := "none"
	if !tok.Expiry.IsZero() {
		expiry = tok.Expiry.Local().Format(time.RFC3339)
	}

	fmt.Fprintf(stdout, "Gmail OAuth login succeeded.\n")
	fmt.Fprintf(stdout, "  Email:      %s\n", email)
	fmt.Fprintf(stdout, "  Token file: %s\n", config.DisplayPath(store.Path()))
	fmt.Fprintf(stdout, "  Expiry:     %s\n", expiry)
	return 0
}

func runAuthGmailStatus(args []string, defaultConfig string, deps authCommandDeps) int {
	stdout, stderr, _ := deps.writers()

	var configPath string
	var verify bool
	var mcpMode bool

	fs := flag.NewFlagSet("undined auth gmail status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&configPath, "config", defaultConfig, "Path to config.toml configuration file")
	fs.StringVar(&configPath, "C", defaultConfig, "Path to config.toml configuration file (shorthand)")
	fs.BoolVar(&verify, "verify", false, "Verify token validity and test token refresh if expired")
	fs.BoolVar(&mcpMode, "mcp", false, "Inspect the dedicated MCP/agentic Gmail OAuth token file")
	fs.Usage = func() {
		printAuthGmailStatusHelp(stderr)
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "Error: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return 1
	}

	cfg, err := loadAuthConfig(configPath)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}

	// Resolve client credentials best-effort so status works even without credentials,
	// while still enabling refresh during --verify when credentials are configured.
	var clientID, clientSecret string
	var credErr error
	if mcpMode {
		clientID, clientSecret, credErr = cfg.Gmail.ResolveMCPClientCredentials()
	} else {
		clientID, clientSecret, credErr = cfg.Gmail.ResolveClientCredentials()
	}
	if credErr != nil {
		clientID = ""
		clientSecret = ""
	}

	endpoints, err := deps.resolvedEndpoints()
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	var store *gmail.TokenStore
	if mcpMode {
		if err := cfg.Gmail.ValidateMCPTokenFile(resolveDataDir(cfg)); err != nil {
			fmt.Fprintf(stderr, "Error: %v\n", err)
			return 1
		}
		store = gmail.NewTokenStoreAtPath(cfg.Gmail.ResolveMCPTokenPath(resolveDataDir(cfg)), clientID, clientSecret, endpoints, deps.httpClient)
	} else {
		store = gmail.NewTokenStore(resolveDataDir(cfg), clientID, clientSecret, endpoints, deps.httpClient)
	}

	var verifyErr error
	if verify {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		verifyCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()

		// Intentionally discard the returned access token; never print raw tokens.
		if _, err := store.ValidAccessToken(verifyCtx); err != nil {
			verifyErr = err
		}
	}

	status := store.Status()
	email := strings.TrimSpace(status.Email)
	if email == "" {
		email = "(none)"
	}
	scope := strings.TrimSpace(status.Scope)
	if scope == "" {
		scope = "(none)"
	}
	expiry := "none"
	if status.Expiry != nil && !status.Expiry.IsZero() {
		expiry = status.Expiry.Local().Format(time.RFC3339)
	}

	fmt.Fprintf(stdout, "Token file:    %s\n", config.DisplayPath(store.Path()))
	fmt.Fprintf(stdout, "Has token:     %t\n", status.HasToken)
	fmt.Fprintf(stdout, "Authenticated: %t\n", status.Authenticated)
	fmt.Fprintf(stdout, "Needs reauth:  %t\n", status.NeedsReauth)
	fmt.Fprintf(stdout, "Email:         %s\n", email)
	fmt.Fprintf(stdout, "Scope:         %s\n", scope)
	fmt.Fprintf(stdout, "Expiry:        %s\n", expiry)

	if verify {
		if verifyErr != nil {
			if credErr != nil && clientID == "" {
				fmt.Fprintf(stderr, "Error: gmail token verification failed: %v (credentials: %v)\n", verifyErr, credErr)
			} else {
				fmt.Fprintf(stderr, "Error: gmail token verification failed: %v\n", verifyErr)
			}
			return 1
		}
		fmt.Fprintf(stdout, "Verified:      true\n")
	}

	return 0
}

func runAuthGmailLogout(args []string, defaultConfig string, deps authCommandDeps) int {
	stdout, stderr, _ := deps.writers()

	var configPath string
	var noRevoke bool
	var mcpMode bool

	fs := flag.NewFlagSet("undined auth gmail logout", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&configPath, "config", defaultConfig, "Path to config.toml configuration file")
	fs.StringVar(&configPath, "C", defaultConfig, "Path to config.toml configuration file (shorthand)")
	fs.BoolVar(&noRevoke, "no-revoke", false, "Remove local token file without revoking token remotely")
	fs.BoolVar(&mcpMode, "mcp", false, "Revoke and remove the dedicated MCP/agentic Gmail OAuth token file")
	fs.Usage = func() {
		printAuthGmailLogoutHelp(stderr)
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "Error: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return 1
	}

	cfg, err := loadAuthConfig(configPath)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}

	endpoints, err := deps.resolvedEndpoints()
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	var store *gmail.TokenStore
	if mcpMode {
		if err := cfg.Gmail.ValidateMCPTokenFile(resolveDataDir(cfg)); err != nil {
			fmt.Fprintf(stderr, "Error: %v\n", err)
			return 1
		}
		store = gmail.NewTokenStoreAtPath(cfg.Gmail.ResolveMCPTokenPath(resolveDataDir(cfg)), "", "", endpoints, deps.httpClient)
	} else {
		store = gmail.NewTokenStore(resolveDataDir(cfg), "", "", endpoints, deps.httpClient)
	}
	displayPath := config.DisplayPath(store.Path())

	tok, loadErr := store.Load()
	if errors.Is(loadErr, gmail.ErrTokenNotFound) {
		fmt.Fprintf(stdout, "No Gmail OAuth token stored at %s.\n", displayPath)
		return 0
	}

	revoked := false
	if loadErr != nil {
		fmt.Fprintf(stderr, "Warning: could not load stored Gmail OAuth token for revocation: %v\n", loadErr)
	} else if !noRevoke && tok != nil {
		tokenToRevoke := strings.TrimSpace(tok.RefreshToken)
		if tokenToRevoke == "" {
			tokenToRevoke = strings.TrimSpace(tok.AccessToken)
		}
		if tokenToRevoke != "" {
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			revokeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()

			if revokeErr := gmail.RevokeToken(revokeCtx, deps.httpClient, endpoints.RevokeURL, tokenToRevoke); revokeErr != nil {
				fmt.Fprintf(stderr, "Warning: remote token revocation failed: %v\n", revokeErr)
			} else {
				revoked = true
			}
		}
	}

	if err := store.Delete(); err != nil {
		fmt.Fprintf(stderr, "Error: failed to delete Gmail OAuth token %s: %v\n", displayPath, err)
		return 1
	}

	if revoked {
		fmt.Fprintf(stdout, "Revoked Gmail OAuth token and removed %s.\n", displayPath)
	} else {
		fmt.Fprintf(stdout, "Removed Gmail OAuth token %s.\n", displayPath)
	}
	return 0
}

func loadAuthConfig(configPath string) (*config.Config, error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load config %s: %w", config.DisplayPath(config.FindConfigFile(configPath)), err)
	}
	if cfg == nil {
		cfg = config.NewDefaultConfig()
	}
	return cfg, nil
}

func openAuthURLInBrowser(cfg *config.Config, targetURL string) error {
	targetURL = strings.TrimSpace(targetURL)
	parsed, err := url.Parse(targetURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return errors.New("authorization URL must be a valid http or https URL")
	}

	var preferredBrowser string
	if cfg != nil {
		preferredBrowser = config.ExpandPath(strings.TrimSpace(cfg.General.BrowserCmd))
	}

	var bin string
	if preferredBrowser != "" {
		resolved, _, resolveErr := launcher.ResolveBrowser(preferredBrowser, exec.LookPath)
		if resolveErr != nil {
			return resolveErr
		}
		bin = resolved
	} else if xdgPath, lookErr := exec.LookPath("xdg-open"); lookErr == nil {
		bin = xdgPath
	} else {
		resolved, _, resolveErr := launcher.ResolveBrowser("", exec.LookPath)
		if resolveErr != nil {
			return resolveErr
		}
		bin = resolved
	}

	cmd := exec.Command(bin, targetURL)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to launch browser %q: %w", bin, err)
	}
	go func() {
		// Browser process outlives CLI invocation; exit status is asynchronous and non-fatal.
		_ = cmd.Wait()
	}()
	return nil
}

func printAuthHelp(w io.Writer) {
	fmt.Fprintln(w, `Usage: undined auth <provider> <subcommand> [options]

Providers:
  gmail                               Manage Gmail OAuth2 authentication

Options:
  -C, --config <path>                 Specify custom path to config.toml

Examples:
  undined auth gmail login
  undined auth gmail login --no-browser
  undined auth gmail status --verify
  undined auth gmail logout`)
}

func printAuthGmailHelp(w io.Writer) {
	fmt.Fprintln(w, `Usage: undined auth gmail <subcommand> [options]

Subcommands:
  login                               Authorize Gmail access via OAuth2 PKCE
  status                              Show Gmail OAuth2 authentication status
  logout                              Revoke and delete stored Gmail OAuth2 token

Options:
  -C, --config <path>                 Specify custom path to config.toml`)
}

func printAuthGmailLoginHelp(w io.Writer) {
	fmt.Fprintln(w, `Usage: undined auth gmail login [options]

Options:
  -C, --config <path>                 Specify custom path to config.toml
      --mcp                           Authenticate dedicated MCP/agentic OAuth client (gmail.readonly)
      --no-browser                    Print URL and paste callback URL into stdin
      --port <port>                   Loopback callback port (default 0)
      --timeout <duration>            Authorization timeout (default 3m)`)
}

func printAuthGmailStatusHelp(w io.Writer) {
	fmt.Fprintln(w, `Usage: undined auth gmail status [options]

Options:
  -C, --config <path>                 Specify custom path to config.toml
      --mcp                           Inspect dedicated MCP/agentic Gmail OAuth token
      --verify                        Verify token validity and refresh if expired`)
}

func printAuthGmailLogoutHelp(w io.Writer) {
	fmt.Fprintln(w, `Usage: undined auth gmail logout [options]

Options:
  -C, --config <path>                 Specify custom path to config.toml
      --mcp                           Revoke and delete dedicated MCP/agentic Gmail OAuth token
      --no-revoke                     Delete local token without remote revocation`)
}
