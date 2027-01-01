// Falcon Static Site Manager: a small dashboard that controls Caddy and edits
// the site blocks it manages in the Caddyfile.
package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/joho/godotenv"
	"golang.org/x/term"
)

const (
	minSecretKeyLength = 32
	usageText          = `Usage: falcon-ssm [command]

Commands:
  serve          run the web server (default)
  check          check config.ini, sites.ini and .env, then exit
  hash-password  read a password and print its ADMIN_PASSWORD_HASH line`
)

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	command := "serve"
	if len(os.Args) > 1 {
		command = os.Args[1]
	}
	if len(os.Args) > 2 {
		command = ""
	}
	if err := run(command); err != nil {
		fmt.Fprintln(os.Stderr, "ERROR:", err)
		os.Exit(1)
	}
}

func run(command string) error {
	switch command {
	case "serve":
		return serve()
	case "check":
		if _, _, err := loadServer(); err != nil {
			return err
		}
		fmt.Println("Configuration is valid.")
		return nil
	case "hash-password":
		return printPasswordHash()
	case "help", "-h", "--help":
		fmt.Println(usageText)
		return nil
	default:
		return errors.New("unknown command\n\n" + usageText)
	}
}

// loadServer builds the server from config.ini and the environment.
func loadServer() (*Server, Settings, error) {
	envFile := cmp.Or(os.Getenv("SSM_ENV_FILE"), ".env")
	// Load never overrides variables that are already set, such as systemd's.
	if err := godotenv.Load(envFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		// The parser's error can quote file contents, so it is not shown.
		return nil, Settings{}, fmt.Errorf("could not read %s: check its permissions and syntax", envFile)
	}
	configPath := cmp.Or(os.Getenv("SSM_CONFIG"), "config.ini")
	settings, err := LoadSettings(configPath)
	if err != nil {
		return nil, Settings{}, err
	}
	sources, err := LoadSiteSources(filepath.Join(filepath.Dir(configPath), "sites.ini"))
	if err != nil {
		return nil, Settings{}, err
	}
	secretKey := os.Getenv("SSM_SECRET_KEY")
	if len(secretKey) < minSecretKeyLength {
		return nil, Settings{}, fmt.Errorf("SSM_SECRET_KEY must be set to at least %d characters", minSecretKeyLength)
	}
	authenticator, err := NewAuthenticator(os.Getenv("ADMIN_USERNAME"), os.Getenv("ADMIN_PASSWORD_HASH"))
	if err != nil {
		return nil, Settings{}, err
	}
	var verifier *TurnstileVerifier
	if settings.TurnstileSiteKey != "" {
		secret := os.Getenv("TURNSTILE_SECRET")
		if secret == "" {
			return nil, Settings{}, errors.New("TURNSTILE_SECRET must be set when [turnstile] site_key is configured")
		}
		verifier = NewTurnstileVerifier(secret, settings.TurnstileHostnames)
	}
	server, err := NewServer(settings, sources, secretKey, authenticator, verifier)
	return server, settings, err
}

// serve runs the web server until SIGINT or SIGTERM, then lets running requests
// finish so a Caddyfile edit is not cut off halfway.
func serve() error {
	server, settings, err := loadServer()
	if err != nil {
		return err
	}
	server.deployer.Recover()
	httpServer := &http.Server{
		Addr:              net.JoinHostPort(settings.Host, strconv.Itoa(settings.Port)),
		Handler:           server.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		// A service action runs up to three commands of commandTimeout each.
		WriteTimeout: 4 * commandTimeout,
		IdleTimeout:  2 * time.Minute,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	listenResult := make(chan error, 1)
	go func() { listenResult <- httpServer.ListenAndServe() }()
	slog.Info("server_started", "address", httpServer.Addr, "manager_domain", settings.ManagerDomain)

	select {
	case err := <-listenResult:
		return err
	case <-ctx.Done():
	}
	slog.Info("server_stopping")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*commandTimeout)
	defer cancel()
	return httpServer.Shutdown(shutdownCtx)
}

func printPasswordHash() error {
	password, err := readPassword()
	if err != nil {
		return err
	}
	hash, err := hashPassword(password)
	if err != nil {
		return err
	}
	// Single quotes stop the .env parser from expanding the $ signs.
	fmt.Printf("ADMIN_PASSWORD_HASH='%s'\n", hash)
	return nil
}

// readPassword prompts without echo on a terminal, or reads one line from a pipe.
func readPassword() (string, error) {
	descriptor := int(os.Stdin.Fd())
	if !term.IsTerminal(descriptor) {
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return "", errors.New("no password given")
		}
		return strings.TrimRight(line, "\r\n"), nil
	}
	fmt.Fprint(os.Stderr, "Password: ")
	first, err := term.ReadPassword(descriptor)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}
	fmt.Fprint(os.Stderr, "Repeat password: ")
	second, err := term.ReadPassword(descriptor)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}
	if string(first) != string(second) {
		return "", errors.New("passwords do not match")
	}
	return string(first), nil
}
