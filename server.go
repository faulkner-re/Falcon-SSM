package main

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"

	"github.com/gorilla/sessions"
)

const (
	maxBodyBytes  = 16 * 1024
	sessionCookie = "falcon_ssm_session"
	userKey       = "user"
	csrfKey       = "csrf_token"

	contentSecurityPolicy = "default-src 'self'; style-src 'self'; script-src 'self' " + turnstileOrigin +
		"; frame-src " + turnstileOrigin + "; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
)

//go:embed templates/*.html static
var embeddedFiles embed.FS

// Server serves the login page, the dashboard and the JSON API.
type Server struct {
	settings      Settings
	authenticator *Authenticator
	throttle      *LoginThrottle
	verifier      *TurnstileVerifier
	caddy         *CaddyManager
	deployer      *Deployer
	sessions      *sessions.CookieStore
	templates     *template.Template
}

// NewServer wires the application together. A nil verifier turns the login bot
// check off.
func NewServer(settings Settings, sources map[string]SiteSource, secretKey string, authenticator *Authenticator, verifier *TurnstileVerifier) (*Server, error) {
	templates, err := template.ParseFS(embeddedFiles, "templates/*.html")
	if err != nil {
		return nil, err
	}
	store := sessions.NewCookieStore([]byte(secretKey))
	store.Options = &sessions.Options{
		Path:     "/",
		HttpOnly: true,
		Secure:   settings.SecureCookies,
		SameSite: http.SameSiteStrictMode,
	}
	// Sets both the cookie lifetime and the age limit checked on the server.
	store.MaxAge(int(settings.SessionLifetime.Seconds()))
	caddy := NewCaddyManager(settings)
	return &Server{
		settings:      settings,
		authenticator: authenticator,
		throttle:      NewLoginThrottle(settings.MaxAttempts, settings.Lockout),
		verifier:      verifier,
		caddy:         caddy,
		deployer:      NewDeployer(settings, sources, caddy),
		sessions:      store,
		templates:     templates,
	}, nil
}

// Handler returns the routes wrapped in the security middleware. Every route
// that changes state is covered by the CSRF check.
func (server *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /static/style.css", serveStatic("static/style.css"))
	mux.HandleFunc("GET /static/main.js", serveStatic("static/main.js"))
	mux.HandleFunc("GET /login", server.showLogin)
	mux.HandleFunc("POST /login", server.login)
	mux.HandleFunc("POST /logout", server.logout)
	mux.HandleFunc("GET /{$}", server.requireLogin(server.dashboard))
	mux.HandleFunc("GET /api/status", server.requireLogin(server.status))
	mux.HandleFunc("GET /api/caddyfile", server.requireLogin(server.caddyfile))
	mux.HandleFunc("POST /api/caddy/{action}", server.requireLogin(server.caddyAction))
	mux.HandleFunc("POST /api/sites", server.requireLogin(server.addSite))
	mux.HandleFunc("DELETE /api/sites/{id}", server.requireLogin(server.removeSite))
	mux.HandleFunc("GET /api/sites/{id}/deploy", server.requireLogin(server.deployment))
	mux.HandleFunc("POST /api/sites/{id}/deploy", server.requireLogin(server.startDeployment))
	return secureHeaders(limitBody(server.enforceCSRF(mux)))
}

func serveStatic(name string) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		http.ServeFileFS(writer, request, embeddedFiles, name)
	}
}

func secureHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		headers := writer.Header()
		headers.Set("Content-Security-Policy", contentSecurityPolicy)
		headers.Set("X-Content-Type-Options", "nosniff")
		headers.Set("X-Frame-Options", "DENY")
		headers.Set("Referrer-Policy", "same-origin")
		headers.Set("Cache-Control", "no-store")
		next.ServeHTTP(writer, request)
	})
}

func limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.ContentLength > maxBodyBytes {
			http.Error(writer, "Request too large.", http.StatusRequestEntityTooLarge)
			return
		}
		request.Body = http.MaxBytesReader(writer, request.Body, maxBodyBytes)
		next.ServeHTTP(writer, request)
	})
}

func (server *Server) enforceCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(writer, request)
			return
		}
		submitted := cmp.Or(request.Header.Get("X-CSRF-Token"), request.PostFormValue(csrfKey))
		expected := sessionText(server.session(request), csrfKey)
		if expected == "" || subtle.ConstantTimeCompare([]byte(submitted), []byte(expected)) != 1 {
			slog.Warn("csrf_rejected", "path", request.URL.Path, "client", clientAddress(request))
			http.Error(writer, "Invalid or expired form. Go back, reload the page and try again.", http.StatusBadRequest)
			return
		}
		next.ServeHTTP(writer, request)
	})
}

// requireLogin rejects anonymous requests and extends the session of signed-in
// ones, so it expires only after a period without use.
func (server *Server) requireLogin(next http.HandlerFunc) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		session := server.session(request)
		if sessionText(session, userKey) == "" {
			if strings.HasPrefix(request.URL.Path, "/api/") {
				writeError(writer, http.StatusUnauthorized, "Authentication required.")
				return
			}
			http.Redirect(writer, request, "/login", http.StatusFound)
			return
		}
		if !saveSession(writer, request, session) {
			return
		}
		next(writer, request)
	}
}

// session returns the request's session. A missing, expired or forged cookie
// gives an empty one.
func (server *Server) session(request *http.Request) *sessions.Session {
	session, _ := server.sessions.Get(request, sessionCookie)
	return session
}

func sessionText(session *sessions.Session, key string) string {
	value, _ := session.Values[key].(string)
	return value
}

// saveSession writes the session cookie. It must run before the response body.
func saveSession(writer http.ResponseWriter, request *http.Request, session *sessions.Session) bool {
	if err := session.Save(request, writer); err != nil {
		slog.Error("session_save_failed", "error", err)
		http.Error(writer, "Internal server error.", http.StatusInternalServerError)
		return false
	}
	return true
}

// currentUser returns the signed-in username.
func (server *Server) currentUser(request *http.Request) string {
	return sessionText(server.session(request), userKey)
}

// clientAddress returns the visitor's IP address. The app is bound to loopback
// behind one proxy (Tailscale Serve or Caddy), so only the entry added by that
// proxy is trusted.
func clientAddress(request *http.Request) string {
	forwarded := strings.Split(strings.Join(request.Header.Values("X-Forwarded-For"), ","), ",")
	if address := strings.TrimSpace(forwarded[len(forwarded)-1]); address != "" {
		return address
	}
	host, _, err := net.SplitHostPort(request.RemoteAddr)
	if err != nil {
		return request.RemoteAddr
	}
	return host
}

type pageData struct {
	CSRFToken      string
	Error          string
	SiteKey        string
	User           string
	RefreshSeconds int
}

// renderPage renders a template with a CSRF token, creating the token if the
// session has none yet. Anonymous sessions are renewed here so the login form
// stays valid for a full session lifetime; requireLogin renews the others.
func (server *Server) renderPage(writer http.ResponseWriter, request *http.Request, statusCode int, name string, data pageData) {
	session := server.session(request)
	data.CSRFToken = sessionText(session, csrfKey)
	if data.CSRFToken == "" {
		data.CSRFToken = newCSRFToken()
		session.Values[csrfKey] = data.CSRFToken
	}
	if sessionText(session, userKey) == "" && !saveSession(writer, request, session) {
		return
	}
	var page bytes.Buffer
	if err := server.templates.ExecuteTemplate(&page, name, data); err != nil {
		slog.Error("template_failed", "template", name, "error", err)
		http.Error(writer, "Internal server error.", http.StatusInternalServerError)
		return
	}
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	writer.WriteHeader(statusCode)
	writeBody(writer, page.Bytes())
}

func newCSRFToken() string {
	token := make([]byte, 32)
	rand.Read(token) // Never fails; the runtime aborts if no randomness is available.
	return hex.EncodeToString(token)
}

func writeJSON(writer http.ResponseWriter, statusCode int, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		slog.Error("json_encode_failed", "error", err)
		http.Error(writer, "Internal server error.", http.StatusInternalServerError)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(statusCode)
	writeBody(writer, body)
}

func writeError(writer http.ResponseWriter, statusCode int, message string) {
	writeJSON(writer, statusCode, map[string]string{"error": message})
}

func writeBody(writer http.ResponseWriter, body []byte) {
	if _, err := writer.Write(body); err != nil {
		slog.Debug("response_write_failed", "error", err)
	}
}

func (server *Server) showLogin(writer http.ResponseWriter, request *http.Request) {
	server.renderLogin(writer, request, http.StatusOK, "")
}

func (server *Server) renderLogin(writer http.ResponseWriter, request *http.Request, statusCode int, message string) {
	data := pageData{Error: message}
	if server.verifier != nil {
		data.SiteKey = server.settings.TurnstileSiteKey
	}
	server.renderPage(writer, request, statusCode, "login.html", data)
}

func (server *Server) login(writer http.ResponseWriter, request *http.Request) {
	username := strings.TrimSpace(request.PostFormValue("username"))
	client := clientAddress(request)
	logger := slog.With("user", firstRunes(username, maxUsernameLength), "client", client)

	if server.throttle.IsLocked(username, client) {
		logger.Warn("login_locked")
		server.renderLogin(writer, request, http.StatusTooManyRequests, "Too many attempts. Try again later.")
		return
	}
	if server.verifier != nil && !server.verifier.Verify(request.PostFormValue("cf-turnstile-response"), client) {
		logger.Warn("login_turnstile_failed")
		server.renderLogin(writer, request, http.StatusBadRequest, "Bot check failed. Try again.")
		return
	}
	if !server.authenticator.Authenticate(username, request.PostFormValue("password")) {
		server.throttle.RecordFailure(username, client)
		logger.Warn("login_failed")
		server.renderLogin(writer, request, http.StatusUnauthorized, "Invalid username or password.")
		return
	}

	server.throttle.Reset(username, client)
	session := server.session(request)
	session.Values = map[any]any{userKey: username, csrfKey: newCSRFToken()}
	if !saveSession(writer, request, session) {
		return
	}
	logger.Info("login_succeeded")
	http.Redirect(writer, request, "/", http.StatusFound)
}

func (server *Server) logout(writer http.ResponseWriter, request *http.Request) {
	session := server.session(request)
	slog.Info("logout", "user", cmp.Or(sessionText(session, userKey), "unknown"))
	session.Values = map[any]any{}
	session.Options.MaxAge = -1
	if saveSession(writer, request, session) {
		http.Redirect(writer, request, "/login", http.StatusFound)
	}
}

func (server *Server) dashboard(writer http.ResponseWriter, request *http.Request) {
	server.renderPage(writer, request, http.StatusOK, "dashboard.html", pageData{
		User:           server.currentUser(request),
		RefreshSeconds: server.settings.RefreshSeconds,
	})
}

func (server *Server) status(writer http.ResponseWriter, _ *http.Request) {
	diskPath := server.settings.WebRoot
	if _, err := os.Stat(diskPath); err != nil {
		diskPath = "/"
	}
	// The read failure is already logged; the dashboard shows an empty list.
	sites, err := server.caddy.ListSites()
	if err != nil {
		sites = []SiteListing{}
	}
	for index := range sites {
		sites[index].Deploy = server.deployer.Info(sites[index].ID)
	}
	writeJSON(writer, http.StatusOK, map[string]any{
		"caddy_status": server.caddy.ServiceStatus(),
		"stats":        CollectStats(diskPath),
		"log_lines":    TailLines(server.settings.LogFile, server.settings.LogLines),
		"sites":        sites,
	})
}

func (server *Server) caddyAction(writer http.ResponseWriter, request *http.Request) {
	action := request.PathValue("action")
	if !isServiceAction(action) {
		http.NotFound(writer, request)
		return
	}
	logger := slog.With("action", action, "user", server.currentUser(request))
	message, err := server.caddy.ServiceAction(action)
	if err != nil {
		logger.Warn("caddy_action_failed", "error", err)
		writeError(writer, http.StatusBadGateway, err.Error())
		return
	}
	logger.Info("caddy_action")
	writeJSON(writer, http.StatusOK, map[string]string{"message": message, "caddy_status": server.caddy.ServiceStatus()})
}

func (server *Server) caddyfile(writer http.ResponseWriter, _ *http.Request) {
	content, err := server.caddy.ReadCaddyfile()
	if err != nil {
		writeError(writer, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(writer, http.StatusOK, map[string]string{"content": content})
}

func (server *Server) addSite(writer http.ResponseWriter, request *http.Request) {
	user := server.currentUser(request)
	var siteRequest SiteRequest
	if err := json.NewDecoder(request.Body).Decode(&siteRequest); err != nil {
		slog.Warn("site_add_rejected", "user", user, "error", err)
		writeError(writer, http.StatusBadRequest, "Invalid request.")
		return
	}
	sites, err := server.caddy.AddSite(siteRequest)
	if err != nil {
		slog.Warn("site_add_rejected", "user", user, "error", err)
		writeError(writer, http.StatusBadRequest, err.Error())
		return
	}
	var siteIDs []string
	for _, site := range sites {
		siteIDs = append(siteIDs, site.ID)
	}
	idText := strings.Join(siteIDs, ", ")
	slog.Info("site_add", "user", user, "ids", idText)
	writeJSON(writer, http.StatusCreated, map[string]string{"message": "Added " + idText + ". Reload Caddy to apply."})
}

func (server *Server) removeSite(writer http.ResponseWriter, request *http.Request) {
	siteID := request.PathValue("id")
	logger := slog.With("user", server.currentUser(request), "id", firstRunes(siteID, 64))
	if err := server.caddy.RemoveSite(siteID); err != nil {
		logger.Warn("site_remove_rejected", "error", err)
		writeError(writer, http.StatusBadRequest, err.Error())
		return
	}
	logger.Info("site_remove")
	writeJSON(writer, http.StatusOK, map[string]string{"message": "Removed " + siteID + ". Reload Caddy to apply."})
}

func (server *Server) deployment(writer http.ResponseWriter, request *http.Request) {
	siteID := request.PathValue("id")
	info := server.deployer.Info(siteID)
	if info == nil {
		writeError(writer, http.StatusNotFound, "This site has no repository in sites.ini.")
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"deploy": info, "log": server.deployer.Log(siteID)})
}

func (server *Server) startDeployment(writer http.ResponseWriter, request *http.Request) {
	siteID := request.PathValue("id")
	user := server.currentUser(request)
	if err := server.deployer.Start(siteID, user); err != nil {
		slog.Warn("deploy_rejected", "user", user, "id", firstRunes(siteID, 64), "error", err)
		statusCode := http.StatusBadRequest
		if errors.Is(err, errDeployBusy) {
			statusCode = http.StatusConflict
		}
		writeError(writer, statusCode, err.Error())
		return
	}
	writeJSON(writer, http.StatusAccepted, map[string]string{"message": "Deploying " + siteID + "."})
}
