package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const testPassword = "correct horse"

var csrfFieldPattern = regexp.MustCompile(`name="csrf_token" value="([0-9a-f]{64})"`)

// testClient is a browser-like client: it keeps cookies but does not follow redirects.
type testClient struct {
	test    *testing.T
	http    *http.Client
	baseURL string
	csrf    string
}

func newTestClient(test *testing.T, host testHost, verifier *TurnstileVerifier) *testClient {
	test.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	if err != nil {
		test.Fatal(err)
	}
	authenticator, err := NewAuthenticator("admin", string(hash))
	if err != nil {
		test.Fatal(err)
	}
	settings := host.settings
	settings.SessionLifetime = 30 * time.Minute
	settings.MaxAttempts = 2
	settings.Lockout = time.Minute
	settings.TurnstileSiteKey = "site-key"
	server, err := NewServer(settings, host.sources, strings.Repeat("k", minSecretKeyLength), authenticator, verifier)
	if err != nil {
		test.Fatal(err)
	}
	httpServer := httptest.NewServer(server.Handler())
	test.Cleanup(httpServer.Close)
	jar, err := cookiejar.New(nil)
	if err != nil {
		test.Fatal(err)
	}
	return &testClient{test: test, baseURL: httpServer.URL, http: &http.Client{
		Jar:           jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (client *testClient) send(method string, path string, body string, headers map[string]string) (*http.Response, string) {
	client.test.Helper()
	request, err := http.NewRequest(method, client.baseURL+path, strings.NewReader(body))
	if err != nil {
		client.test.Fatal(err)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := client.http.Do(request)
	if err != nil {
		client.test.Fatal(err)
	}
	defer response.Body.Close()
	content, err := io.ReadAll(response.Body)
	if err != nil {
		client.test.Fatal(err)
	}
	if match := csrfFieldPattern.FindStringSubmatch(string(content)); match != nil {
		client.csrf = match[1]
	}
	return response, string(content)
}

func (client *testClient) api(method string, path string, body string) (*http.Response, string) {
	client.test.Helper()
	return client.send(method, path, body, map[string]string{"X-CSRF-Token": client.csrf, "Content-Type": "application/json"})
}

func (client *testClient) postForm(path string, fields url.Values, address string) (*http.Response, string) {
	client.test.Helper()
	fields.Set("csrf_token", client.csrf)
	return client.send("POST", path, fields.Encode(), map[string]string{
		"Content-Type": "application/x-www-form-urlencoded", "X-Forwarded-For": address,
	})
}

func (client *testClient) login(password string, address string) (*http.Response, string) {
	client.test.Helper()
	return client.postForm("/login", url.Values{"username": {"admin"}, "password": {password}}, address)
}

func (client *testClient) signIn() {
	client.test.Helper()
	client.send("GET", "/login", "", nil)
	response, _ := client.login(testPassword, "192.0.2.1")
	wantStatus(client.test, response, http.StatusFound)
	client.send("GET", "/", "", nil)
}

func wantStatus(test *testing.T, response *http.Response, statusCode int) {
	test.Helper()
	if response.StatusCode != statusCode {
		test.Errorf("%s %s: got status %d, want %d", response.Request.Method, response.Request.URL.Path, response.StatusCode, statusCode)
	}
}

func TestAnonymousAccess(test *testing.T) {
	client := newTestClient(test, newTestHost(test, ""), nil)
	response, _ := client.send("GET", "/", "", nil)
	wantStatus(test, response, http.StatusFound)
	if location := response.Header.Get("Location"); location != "/login" {
		test.Errorf("redirected to %q", location)
	}
	for _, path := range []string{"/api/status", "/api/caddyfile"} {
		response, body := client.send("GET", path, "", nil)
		wantStatus(test, response, http.StatusUnauthorized)
		if body != `{"error":"Authentication required."}` {
			test.Errorf("%s: got %s", path, body)
		}
	}
	client.send("GET", "/login", "", nil)
	for _, route := range [][2]string{{"POST", "/api/sites"}, {"DELETE", "/api/sites/example-net"}, {"POST", "/api/caddy/stop"}} {
		response, _ := client.api(route[0], route[1], "{}")
		wantStatus(test, response, http.StatusUnauthorized)
	}
	for _, path := range []string{"/static/", "/static/../server.go", "/static/other.js", "/missing"} {
		response, _ := client.send("GET", path, "", nil)
		if response.StatusCode == http.StatusOK {
			test.Errorf("%s should not be served", path)
		}
	}
}

func TestSecurityHeadersAndCookie(test *testing.T) {
	host := newTestHost(test, "")
	host.settings.SecureCookies = true
	client := newTestClient(test, host, nil)
	for _, path := range []string{"/login", "/static/main.js", "/static/style.css", "/missing"} {
		response, _ := client.send("GET", path, "", nil)
		for name, want := range map[string]string{
			"Content-Security-Policy": contentSecurityPolicy, "X-Content-Type-Options": "nosniff",
			"X-Frame-Options": "DENY", "Referrer-Policy": "same-origin",
		} {
			if got := response.Header.Get(name); got != want {
				test.Errorf("%s %s: got %q, want %q", path, name, got, want)
			}
		}
		if path != "/missing" && response.Header.Get("Cache-Control") != "no-store" {
			test.Errorf("%s is cacheable", path)
		}
	}
	response, _ := client.send("GET", "/login", "", nil)
	cookie := response.Header.Get("Set-Cookie")
	for _, attribute := range []string{"HttpOnly", "Secure", "SameSite=Strict", "Max-Age=1800", "Path=/"} {
		if !strings.Contains(cookie, attribute) {
			test.Errorf("cookie lacks %s: %s", attribute, cookie)
		}
	}
}

func TestCSRF(test *testing.T) {
	client := newTestClient(test, newTestHost(test, ""), nil)
	client.signIn()
	response, _ := client.send("POST", "/api/caddy/reload", "{}", nil)
	wantStatus(test, response, http.StatusBadRequest)
	response, _ = client.send("POST", "/api/caddy/reload", "{}", map[string]string{"X-CSRF-Token": strings.Repeat("0", 64)})
	wantStatus(test, response, http.StatusBadRequest)
	response, _ = client.send("DELETE", "/api/sites/example-net", "", nil)
	wantStatus(test, response, http.StatusBadRequest)
	response, _ = client.send("POST", "/logout", "", nil)
	wantStatus(test, response, http.StatusBadRequest)
}

func TestBodyLimit(test *testing.T) {
	client := newTestClient(test, newTestHost(test, ""), nil)
	client.signIn()
	response, _ := client.api("POST", "/api/sites", strings.Repeat("x", maxBodyBytes+1))
	wantStatus(test, response, http.StatusRequestEntityTooLarge)
}

func TestLoginLockoutUsesLastForwardedAddress(test *testing.T) {
	client := newTestClient(test, newTestHost(test, ""), nil)
	client.send("GET", "/login", "", nil)
	// The first entry is attacker-controlled; only the proxy's last one counts.
	for _, address := range []string{"10.0.0.1, 192.0.2.1", "10.0.0.2, 192.0.2.1"} {
		response, body := client.login("wrong", address)
		wantStatus(test, response, http.StatusUnauthorized)
		if !strings.Contains(body, "Invalid username or password.") {
			test.Error("error message missing")
		}
	}
	response, _ := client.login(testPassword, "10.0.0.3, 192.0.2.1")
	wantStatus(test, response, http.StatusTooManyRequests)
	response, _ = client.login(testPassword, "192.0.2.2")
	wantStatus(test, response, http.StatusFound)
}

func TestLogout(test *testing.T) {
	client := newTestClient(test, newTestHost(test, ""), nil)
	client.signIn()
	response, _ := client.postForm("/logout", url.Values{}, "192.0.2.1")
	wantStatus(test, response, http.StatusFound)
	response, _ = client.send("GET", "/api/status", "", nil)
	wantStatus(test, response, http.StatusUnauthorized)
}

func TestDashboardAndAPI(test *testing.T) {
	host := newTestHost(test, "user.net {\n}\n")
	writeTestFile(test, host.settings.LogFile, "one\ntwo\nthree\n", 0o644)
	client := newTestClient(test, host, nil)
	client.signIn()

	_, page := client.send("GET", "/", "", nil)
	for _, want := range []string{`<meta http-equiv="refresh" content="300">`, `<meta name="csrf-token" content="` + client.csrf + `">`, `<span class="topbar-user">admin</span>`, `<meta name="description" content="Manage Caddy`} {
		if !strings.Contains(page, want) {
			test.Errorf("dashboard lacks %s", want)
		}
	}

	response, body := client.api("POST", "/api/sites", `{"domain":"example.net","site_type":"static","upstream":"","redirect_to_www":true}`)
	wantStatus(test, response, http.StatusCreated)
	if body != `{"message":"Added example-net, www-example-net. Reload Caddy to apply."}` {
		test.Errorf("got %s", body)
	}
	response, body = client.api("POST", "/api/sites", `{"domain":"user.net","site_type":"static"}`)
	wantStatus(test, response, http.StatusBadRequest)
	if body != `{"error":"Already configured: user.net"}` {
		test.Errorf("got %s", body)
	}

	_, body = client.send("GET", "/api/status", "", nil)
	var status struct {
		CaddyStatus string         `json:"caddy_status"`
		Stats       map[string]any `json:"stats"`
		LogLines    []string       `json:"log_lines"`
		Sites       []SiteListing  `json:"sites"`
	}
	if err := json.Unmarshal([]byte(body), &status); err != nil {
		test.Fatal(err)
	}
	if status.CaddyStatus != "inactive" || strings.Join(status.LogLines, ",") != "two,three" {
		test.Errorf("got %s", body)
	}
	if len(status.Sites) != 1 || status.Sites[0].ID != "example-net" || !status.Sites[0].WWWRedirect {
		test.Errorf("sites: got %+v", status.Sites)
	}
	for _, key := range []string{"cpu_percent", "memory_percent", "disk_free_gb", "uptime", "package_updates", "server_time"} {
		if _, found := status.Stats[key]; !found {
			test.Errorf("stats lack %s", key)
		}
	}

	response, _ = client.api("DELETE", "/api/sites/example-net", "")
	wantStatus(test, response, http.StatusOK)
	_, body = client.send("GET", "/api/caddyfile", "", nil)
	if body != `{"content":"user.net {\n}\n\n"}` {
		test.Errorf("got %s", body)
	}
	response, _ = client.api("POST", "/api/caddy/reload", "{}")
	wantStatus(test, response, http.StatusOK)
	response, _ = client.api("POST", "/api/caddy/restart", "{}")
	wantStatus(test, response, http.StatusNotFound)
	host.setFailing(test, true)
	response, _ = client.api("POST", "/api/caddy/reload", "{}")
	wantStatus(test, response, http.StatusBadGateway)
}

func TestStatusListsAreNeverNull(test *testing.T) {
	host := newTestHost(test, "")
	client := newTestClient(test, host, nil)
	client.signIn()
	if err := os.Remove(filepath.Join(host.root, "Caddyfile")); err != nil {
		test.Fatal(err)
	}
	_, body := client.send("GET", "/api/status", "", nil)
	if !strings.Contains(body, `"sites":[]`) || !strings.Contains(body, `"log_lines":[]`) {
		test.Errorf("got %s", body)
	}
}

func TestLoginRequiresTurnstileWhenEnabled(test *testing.T) {
	reply := `{"success":false}`
	cloudflare := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		io.WriteString(writer, reply)
	}))
	defer cloudflare.Close()
	verifier := NewTurnstileVerifier("secret", []string{"manage.example.net"})
	verifier.verifyURL = cloudflare.URL
	client := newTestClient(test, newTestHost(test, ""), verifier)
	_, page := client.send("GET", "/login", "", nil)
	if !strings.Contains(page, `data-sitekey="site-key"`) {
		test.Error("widget missing")
	}
	fields := url.Values{"username": {"admin"}, "password": {testPassword}, "cf-turnstile-response": {"token"}}
	response, _ := client.postForm("/login", fields, "192.0.2.1")
	wantStatus(test, response, http.StatusBadRequest)
	reply = `{"success":true,"action":"login","hostname":"manage.example.net"}`
	response, _ = client.postForm("/login", fields, "192.0.2.1")
	wantStatus(test, response, http.StatusFound)
}
