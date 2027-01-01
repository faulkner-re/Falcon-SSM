package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	commandTimeout    = 30 * time.Second
	maxCaddyfileBytes = 1_000_000
	maxErrorChars     = 600
	backupPrefix      = "Caddyfile."
)

var errCommandFailed = &CaddyError{"Could not run the requested system command."}

// CaddyManager controls the Caddy service and edits managed Caddyfile blocks.
// Edits are serialized in-process, so only one application process may run.
type CaddyManager struct {
	settings Settings
	editLock sync.Mutex
}

// NewCaddyManager returns a manager for the Caddy install described by settings.
func NewCaddyManager(settings Settings) *CaddyManager {
	return &CaddyManager{settings: settings}
}

// SiteRequest is user input describing a site to add.
type SiteRequest struct {
	Domain string `json:"domain"`
	// SiteType is static or reverse_proxy.
	SiteType string `json:"site_type"`
	// Upstream is the host:port target, required for reverse proxies.
	Upstream string `json:"upstream"`
	// RedirectToWWW serves from www and redirects the apex to it (static apex domains only).
	RedirectToWWW bool `json:"redirect_to_www"`
}

type commandResult struct {
	stdout   string
	stderr   string
	exitCode int
}

// runCommand runs a program without a shell. A non-zero exit is reported in the
// result; an error means the program could not run or timed out.
func runCommand(name string, arguments ...string) (commandResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	command := exec.CommandContext(ctx, name, arguments...)
	command.Stdout = &stdout
	command.Stderr = &stderr
	command.WaitDelay = time.Second

	err := command.Run()
	var exitError *exec.ExitError
	if err != nil && (ctx.Err() != nil || !errors.As(err, &exitError)) {
		slog.Error("command_failed", "command", name, "error", err)
		return commandResult{}, errCommandFailed
	}
	return commandResult{
		stdout:   strings.TrimSpace(stdout.String()),
		stderr:   strings.TrimSpace(stderr.String()),
		exitCode: command.ProcessState.ExitCode(),
	}, nil
}

// ServiceStatus returns the systemd active state, such as active or failed, or
// unknown when it cannot be read.
func (manager *CaddyManager) ServiceStatus() string {
	// is-active exits non-zero for inactive services but still prints the state.
	result, err := runCommand(manager.settings.SystemctlBinary, "is-active", manager.settings.ServiceName)
	if err != nil || result.stdout == "" {
		return "unknown"
	}
	return result.stdout
}

// Validate runs caddy validate on the live Caddyfile as the Caddy service user.
// Validation opens and creates the configured log files, so running it as the
// app's user fails on Caddy's logs or leaves files that Caddy cannot write.
func (manager *CaddyManager) Validate() error {
	command := []string{manager.settings.CaddyBinary,
		"validate", "--config", manager.settings.Caddyfile, "--adapter", "caddyfile"}
	if manager.settings.CaddyUser != "" {
		command = append([]string{manager.settings.SudoBinary, "-n", "-u", manager.settings.CaddyUser}, command...)
	}
	result, err := runCommand(command[0], command[1:]...)
	if err != nil {
		return err
	}
	if result.exitCode != 0 {
		detail := cmp.Or(result.stderr, result.stdout)
		return &CaddyError{"Caddyfile validation failed: " + lastRunes(detail, maxErrorChars)}
	}
	return nil
}

// isServiceAction reports whether action is one the manager may run.
func isServiceAction(action string) bool {
	return action == "start" || action == "stop" || action == "reload"
}

// ServiceAction starts, stops or reloads Caddy through sudo systemctl and
// returns a success message. Start and reload validate the Caddyfile first.
func (manager *CaddyManager) ServiceAction(action string) (string, error) {
	if !isServiceAction(action) {
		return "", &CaddyError{"Unknown service action."}
	}
	if action != "stop" {
		if err := manager.Validate(); err != nil {
			return "", err
		}
	}
	result, err := runCommand(manager.settings.SudoBinary,
		"-n", manager.settings.SystemctlBinary, action, manager.settings.ServiceName)
	if err != nil {
		return "", err
	}
	if result.exitCode != 0 {
		return "", &CaddyError{fmt.Sprintf("Caddy %s failed: %s", action, lastRunes(result.stderr, maxErrorChars))}
	}
	return fmt.Sprintf("Caddy %s succeeded.", action), nil
}

// ReadCaddyfile returns the Caddyfile text with line endings normalized to \n.
func (manager *CaddyManager) ReadCaddyfile() (string, error) {
	content, err := os.ReadFile(manager.settings.Caddyfile)
	if err == nil && !utf8.Valid(content) {
		err = errors.New("not valid UTF-8")
	}
	if err != nil {
		slog.Error("caddyfile_read_failed", "path", manager.settings.Caddyfile, "error", err)
		return "", &CaddyError{"Could not read the Caddyfile."}
	}
	return strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(string(content)), nil
}

// ListSites returns the managed sites as dashboard rows, with www pairs merged.
func (manager *CaddyManager) ListSites() ([]SiteListing, error) {
	content, err := manager.ReadCaddyfile()
	if err != nil {
		return nil, err
	}
	return groupWWWRedirects(findManagedBlocks(splitLines(content))), nil
}

// AddSite appends managed blocks for a site, validates the Caddyfile and rolls
// back on failure. It returns the created sites.
//
// A static site's web root is named after the domain. With RedirectToWWW, only
// the www site is built and the apex redirects to it, but the web root keeps the
// apex name.
func (manager *CaddyManager) AddSite(request SiteRequest) ([]ManagedSite, error) {
	if request.SiteType != siteTypeStatic && request.SiteType != siteTypeReverseProxy {
		return nil, &CaddyError{"Unknown site type."}
	}
	domain, err := normalizeDomain(request.Domain)
	if err != nil {
		return nil, err
	}
	isStatic := request.SiteType == siteTypeStatic
	if request.RedirectToWWW && !(isStatic && isApexDomain(domain)) {
		return nil, &CaddyError{"The www redirect is only available for static root domains."}
	}
	upstream := ""
	if !isStatic {
		if upstream, err = validateUpstream(request.Upstream); err != nil {
			return nil, err
		}
	}

	sites := []ManagedSite{{siteIDFor(domain), request.SiteType, domain}}
	if request.RedirectToWWW {
		sites = []ManagedSite{
			{siteIDFor(domain), siteTypeRedirect, domain},
			{siteIDFor("www." + domain), siteTypeStatic, "www." + domain},
		}
	}
	siteRoot := filepath.Join(manager.settings.WebRoot, siteIDFor(domain))

	manager.editLock.Lock()
	defer manager.editLock.Unlock()
	original, err := manager.ReadCaddyfile()
	if err != nil {
		return nil, err
	}
	if conflicts := findConflicts(sites, splitLines(original)); len(conflicts) > 0 {
		return nil, &CaddyError{"Already configured: " + strings.Join(conflicts, ", ")}
	}
	if isStatic {
		if err := createSiteRoot(siteRoot); err != nil {
			return nil, err
		}
	}

	var updated strings.Builder
	updated.WriteString(original)
	if original != "" && !strings.HasSuffix(original, "\n") {
		updated.WriteString("\n")
	}
	for _, site := range sites {
		updated.WriteString("\n" + manager.renderSite(site, upstream, siteRoot))
	}
	if err := manager.apply(updated.String()); err != nil {
		return nil, err
	}
	for _, site := range sites {
		slog.Info("site_added", "id", site.ID, "type", site.Type, "domain", site.DomainText)
	}
	return sites, nil
}

// findConflicts returns the domains already used by any site in the file, or
// whose id is already taken by a managed site.
func findConflicts(sites []ManagedSite, lines []string) []string {
	taken := findSiteAddresses(lines)
	existingIDs := map[string]bool{}
	for _, block := range findManagedBlocks(lines) {
		existingIDs[block.Site.ID] = true
	}
	var conflicts []string
	for _, site := range sites {
		if taken[site.DomainText] || existingIDs[site.ID] {
			conflicts = append(conflicts, site.DomainText)
		}
	}
	return conflicts
}

func (manager *CaddyManager) renderSite(site ManagedSite, upstream string, siteRoot string) string {
	switch site.Type {
	case siteTypeRedirect:
		return renderRedirectBlock(site)
	case siteTypeStatic:
		return renderStaticBlock(site, siteRoot)
	default:
		return renderReverseProxyBlock(site, upstream, manager.settings.SiteLogDir)
	}
}

// RemoveSite removes a managed block by id, validating and rolling back on
// failure. Removing an apex redirect also removes the www site it points at,
// because the dashboard shows the two as one site.
func (manager *CaddyManager) RemoveSite(siteID string) error {
	manager.editLock.Lock()
	defer manager.editLock.Unlock()
	original, err := manager.ReadCaddyfile()
	if err != nil {
		return err
	}
	lines := splitLines(original)
	blocks := findManagedBlocks(lines)
	target, found := findRemovalTarget(siteID, blocks)
	if !found {
		return &CaddyError{"No managed site with that id."}
	}

	partner, hasPartner := findWWWPartner(target.Site, blocks)
	// Remove from the bottom up so earlier line numbers stay valid.
	for _, block := range slices.Backward(blocks) {
		if block == target || (hasPartner && block.Site == partner) {
			lines = removeLineRange(lines, block.Start, block.End)
		}
	}
	if err := manager.apply(strings.Join(lines, "\n") + "\n"); err != nil {
		return err
	}
	slog.Info("site_removed", "id", siteID, "www_partner", cmp.Or(partner.ID, "none"))
	return nil
}

// StaticSiteRoot returns the web root of a managed static site, or of the www
// site behind an apex redirect. It fails if the block was edited to serve
// another folder, so a deployment never replaces files that are not live.
func (manager *CaddyManager) StaticSiteRoot(siteID string) (string, error) {
	content, err := manager.ReadCaddyfile()
	if err != nil {
		return "", err
	}
	lines := splitLines(content)
	blocks := findManagedBlocks(lines)
	target, found := findRemovalTarget(siteID, blocks)
	if !found {
		return "", &CaddyError{"No managed site with that id."}
	}
	site := target.Site
	if partner, hasPartner := findWWWPartner(site, blocks); hasPartner {
		site = partner
	}
	siteRoot := filepath.Join(manager.settings.WebRoot, siteID)
	for _, block := range blocks {
		if block.Site == site && site.Type == siteTypeStatic &&
			slices.Contains(lines[block.Start:block.End], "\troot * "+siteRoot) {
			return siteRoot, nil
		}
	}
	return "", &CaddyError{"This site is not a static site served from " + siteRoot + "."}
}

// findRemovalTarget picks the block to remove for an id. A redirect can share
// its id with its www site, so the redirect wins and both are removed.
func findRemovalTarget(siteID string, blocks []ManagedBlock) (ManagedBlock, bool) {
	var target ManagedBlock
	found := false
	for _, block := range blocks {
		if block.Site.ID != siteID {
			continue
		}
		if block.Site.Type == siteTypeRedirect {
			return block, true
		}
		if !found {
			target, found = block, true
		}
	}
	return target, found
}

func createSiteRoot(siteRoot string) error {
	err := os.Mkdir(siteRoot, 0o755)
	if errors.Is(err, fs.ErrExist) {
		info, statErr := os.Stat(siteRoot)
		if statErr == nil && info.IsDir() {
			return nil
		}
	}
	if err != nil {
		slog.Error("web_root_create_failed", "path", siteRoot, "error", err)
		return &CaddyError{"Could not create " + siteRoot + "."}
	}
	return nil
}

// apply backs up the Caddyfile, writes the new text and validates it, restoring
// the original bytes on failure. The caller must hold editLock.
func (manager *CaddyManager) apply(updated string) error {
	if len(updated) > maxCaddyfileBytes {
		return &CaddyError{"Caddyfile would exceed the maximum size."}
	}
	original, err := manager.backupCaddyfile()
	if err != nil {
		slog.Error("backup_failed", "dir", manager.settings.BackupDir, "error", err)
		return &CaddyError{"Could not back up the Caddyfile; no changes were made."}
	}
	if err := manager.writeCaddyfile([]byte(updated)); err != nil {
		slog.Error("caddyfile_write_failed", "error", err)
		return manager.rollBack(original, &CaddyError{"Could not write the Caddyfile."})
	}
	if err := manager.Validate(); err != nil {
		return manager.rollBack(original, err)
	}
	return nil
}

// rollBack restores the original Caddyfile and returns the error to report.
func (manager *CaddyManager) rollBack(original []byte, reason error) error {
	if err := manager.writeCaddyfile(original); err != nil {
		slog.Error("caddyfile_restore_failed", "error", err)
		return &CaddyError{reason.Error() + " The original Caddyfile could not be restored; recover it from the backup directory."}
	}
	slog.Warn("caddyfile_rolled_back", "reason", reason)
	return reason
}

// writeCaddyfile writes in place, because the service user may own only the
// file and not its directory. This also keeps the file's mode and group.
func (manager *CaddyManager) writeCaddyfile(content []byte) error {
	return os.WriteFile(manager.settings.Caddyfile, content, 0o644)
}

// backupCaddyfile copies the Caddyfile to the backup directory, prunes old
// copies and returns the exact bytes that were backed up.
func (manager *CaddyManager) backupCaddyfile() ([]byte, error) {
	backupDir := manager.settings.BackupDir
	info, err := os.Stat(manager.settings.Caddyfile)
	if err != nil {
		return nil, err
	}
	content, err := os.ReadFile(manager.settings.Caddyfile)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	name := fmt.Sprintf("%s%s%06dZ", backupPrefix, now.Format("20060102T150405"), now.Nanosecond()/1000)
	if err := os.WriteFile(filepath.Join(backupDir, name), content, info.Mode().Perm()); err != nil {
		return nil, err
	}
	return content, manager.pruneBackups()
}

func (manager *CaddyManager) pruneBackups() error {
	// ReadDir sorts by name, and the timestamped names sort oldest first.
	entries, err := os.ReadDir(manager.settings.BackupDir)
	if err != nil {
		return err
	}
	var backups []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), backupPrefix) {
			backups = append(backups, entry.Name())
		}
	}
	staleCount := max(0, len(backups)-manager.settings.MaxBackups)
	for _, name := range backups[:staleCount] {
		if err := os.Remove(filepath.Join(manager.settings.BackupDir, name)); err != nil {
			return err
		}
	}
	return nil
}
