package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadShippedConfig(test *testing.T) {
	settings, err := LoadSettings("config.ini")
	if err != nil {
		test.Fatal(err)
	}
	if settings.Port != 5210 || !settings.SecureCookies || settings.SessionLifetime != 30*time.Minute ||
		settings.Caddyfile != "/etc/caddy/Caddyfile" || settings.CaddyUser != "caddy" || settings.MaxBackups != 20 || settings.TurnstileSiteKey != "" {
		test.Errorf("got %+v", settings)
	}
}

func TestLoadSettingsProblems(test *testing.T) {
	shipped := readTestFile(test, "config.ini")
	cases := []struct {
		name string
		old  string
		new  string
		want string
	}{
		{"env method is accepted", "[auth]", "[auth]\nmethod = env\nadmin_groups = sudo, wheel", ""},
		{"pam is refused", "[auth]", "[auth]\nmethod = pam", "method = pam is no longer supported"},
		{"bad boolean", "secure_cookies = true", "secure_cookies = maybe", "secure_cookies must be true or false"},
		{"bad number", "port = 5210", "port = high", "port must be a whole number"},
		{"port too large", "port = 5210", "port = 70000", "port must be at most 65535"},
		{"IPv6 loopback is accepted", "host = 127.0.0.1", "host = ::1", ""},
		{"all interfaces", "host = 127.0.0.1", "host = 0.0.0.0", "host must be a loopback address"},
		{"public address", "host = 127.0.0.1", "host = 192.0.2.1", "host must be a loopback address"},
		{"hostname", "host = 127.0.0.1", "host = manage.example.net", "host must be a loopback address"},
		{"missing path", "web_root = /var/www", "", "[caddy] web_root is required"},
		{"turnstile without hostnames", "site_key =", "site_key = abc", "hostnames must be set"},
	}
	for _, testCase := range cases {
		test.Run(testCase.name, func(test *testing.T) {
			if !strings.Contains(shipped, testCase.old) {
				test.Fatalf("config.ini lacks %q", testCase.old)
			}
			path := filepath.Join(test.TempDir(), "config.ini")
			writeTestFile(test, path, strings.Replace(shipped, testCase.old, testCase.new, 1), 0o644)
			_, err := LoadSettings(path)
			if (testCase.want == "") != (err == nil) || !strings.Contains(errorText(err), testCase.want) {
				test.Errorf("got %v, want %q", err, testCase.want)
			}
		})
	}
	if _, err := LoadSettings(filepath.Join(test.TempDir(), "missing.ini")); err == nil {
		test.Error("missing file accepted")
	}
}
