package main

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"gopkg.in/ini.v1"
)

// Settings holds the application settings from config.ini. It is never modified
// after loading.
type Settings struct {
	Host            string
	Port            int
	ManagerDomain   string
	SecureCookies   bool
	SessionLifetime time.Duration
	MaxAttempts     int
	Lockout         time.Duration
	Caddyfile       string
	CaddyBinary     string
	SystemctlBinary string
	SudoBinary      string
	ServiceName     string
	// CaddyUser runs caddy validate; empty means the app's own user.
	CaddyUser          string
	BackupDir          string
	MaxBackups         int
	WebRoot            string
	SiteLogDir         string
	LogFile            string
	LogLines           int
	RefreshSeconds     int
	WorkDir            string
	TurnstileSiteKey   string
	TurnstileHostnames []string
}

// settingsReader reads typed values and collects every problem it finds.
type settingsReader struct {
	file     *ini.File
	problems []error
}

func (reader *settingsReader) text(section string, key string, fallback string) string {
	if !reader.file.Section(section).HasKey(key) {
		return fallback
	}
	return strings.TrimSpace(reader.file.Section(section).Key(key).String())
}

func (reader *settingsReader) required(section string, key string) string {
	value := reader.text(section, key, "")
	if value == "" {
		reader.problems = append(reader.problems, fmt.Errorf("[%s] %s is required", section, key))
	}
	return value
}

func (reader *settingsReader) number(section string, key string, fallback int, minimum int) int {
	if !reader.file.Section(section).HasKey(key) {
		return fallback
	}
	value, err := reader.file.Section(section).Key(key).Int()
	if err != nil || value < minimum {
		reader.problems = append(reader.problems, fmt.Errorf("[%s] %s must be a whole number of at least %d", section, key, minimum))
	}
	return value
}

func (reader *settingsReader) boolean(section string, key string, fallback bool) bool {
	if !reader.file.Section(section).HasKey(key) {
		return fallback
	}
	value, err := reader.file.Section(section).Key(key).Bool()
	if err != nil {
		reader.problems = append(reader.problems, fmt.Errorf("[%s] %s must be true or false", section, key))
	}
	return value
}

// LoadSettings reads and validates settings from an ini file. The error lists
// every problem found, not only the first.
func LoadSettings(configPath string) (Settings, error) {
	file, err := ini.LoadSources(ini.LoadOptions{
		Insensitive:         true,
		IgnoreInlineComment: true,
	}, configPath)
	if err != nil {
		return Settings{}, fmt.Errorf("could not load config file: %w", err)
	}

	reader := &settingsReader{file: file}
	settings := Settings{
		Host:             reader.text("server", "host", "127.0.0.1"),
		Port:             reader.number("server", "port", 5210, 1),
		ManagerDomain:    reader.text("server", "manager_domain", ""),
		SecureCookies:    reader.boolean("server", "secure_cookies", true),
		SessionLifetime:  time.Duration(reader.number("server", "session_minutes", 30, 1)) * time.Minute,
		MaxAttempts:      reader.number("auth", "max_attempts", 5, 1),
		Lockout:          time.Duration(reader.number("auth", "lockout_seconds", 300, 1)) * time.Second,
		Caddyfile:        reader.required("caddy", "caddyfile"),
		CaddyBinary:      reader.required("caddy", "caddy_binary"),
		SystemctlBinary:  reader.required("caddy", "systemctl_binary"),
		SudoBinary:       reader.required("caddy", "sudo_binary"),
		ServiceName:      reader.text("caddy", "service_name", "caddy"),
		CaddyUser:        reader.text("caddy", "caddy_user", "caddy"),
		BackupDir:        reader.required("caddy", "backup_dir"),
		MaxBackups:       reader.number("caddy", "max_backups", 20, 1),
		WebRoot:          reader.required("caddy", "web_root"),
		SiteLogDir:       reader.required("caddy", "site_log_dir"),
		LogFile:          reader.required("dashboard", "log_file"),
		LogLines:         reader.number("dashboard", "log_lines", 10, 0),
		RefreshSeconds:   reader.number("dashboard", "refresh_seconds", 300, 1),
		WorkDir:          reader.text("deploy", "work_dir", "/var/lib/falcon-ssm"),
		TurnstileSiteKey: reader.text("turnstile", "site_key", ""),
	}
	for _, hostname := range strings.Split(reader.text("turnstile", "hostnames", ""), ",") {
		if hostname = strings.ToLower(strings.TrimSpace(hostname)); hostname != "" {
			settings.TurnstileHostnames = append(settings.TurnstileHostnames, hostname)
		}
	}

	// Anyone who can reach the app directly could fake their client address, so
	// only the proxy on this machine may connect.
	if address, err := netip.ParseAddr(settings.Host); err != nil || !address.IsLoopback() {
		reader.problems = append(reader.problems, errors.New("[server] host must be a loopback address such as 127.0.0.1"))
	}
	if settings.Port > maxPort {
		reader.problems = append(reader.problems, fmt.Errorf("[server] port must be at most %d", maxPort))
	}
	// Hosts set up with the Python version may still ask for PAM. Refuse instead
	// of silently switching them to a different login.
	if method := reader.text("auth", "method", "env"); !strings.EqualFold(method, "env") {
		reader.problems = append(reader.problems, fmt.Errorf(
			"[auth] method = %s is no longer supported: remove the line and set ADMIN_USERNAME and ADMIN_PASSWORD_HASH in .env", method))
	}
	if settings.TurnstileSiteKey != "" && len(settings.TurnstileHostnames) == 0 {
		reader.problems = append(reader.problems, errors.New("[turnstile] hostnames must be set when site_key is configured"))
	}
	if err := errors.Join(reader.problems...); err != nil {
		return Settings{}, err
	}
	return settings, nil
}
