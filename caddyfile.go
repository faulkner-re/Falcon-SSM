package main

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Site types, as written in markers and returned by the API.
const (
	siteTypeStatic       = "static"
	siteTypeReverseProxy = "reverse_proxy"
	siteTypeRedirect     = "redirect"
)

const (
	maxDomainLength = 253
	maxPort         = 65535
	labelPattern    = `[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?`
	tldPattern      = `[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?`
)

var (
	domainPattern      = regexp.MustCompile(`^(?:` + labelPattern + `\.)+` + tldPattern + `$`)
	upstreamPattern    = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9.-]{0,251}[a-z0-9])?:(\d{1,5})$`)
	markerPattern      = regexp.MustCompile(`^# (BEGIN|END) falcon-ssm id=([a-z0-9-]+)(?: type=([a-z_]+) domains=([a-z0-9.,-]+))?$`)
	siteAddressPattern = regexp.MustCompile(`^[^\s#][^{]*\{\s*$`)
)

// CaddyError is a failure whose message is safe to show to the user.
type CaddyError struct {
	Message string
}

// Error returns the user-facing message.
func (failure *CaddyError) Error() string {
	return failure.Message
}

// ManagedSite is a site block written by this application. It is comparable,
// so two sites are equal when their id, type and domains all match.
type ManagedSite struct {
	ID   string
	Type string
	// DomainText is the comma-separated domain list, exactly as in the marker.
	DomainText string
}

// Domains returns the site's domains in marker order.
func (site ManagedSite) Domains() []string {
	return strings.Split(site.DomainText, ",")
}

// ManagedBlock is a managed site and its inclusive line range in the Caddyfile.
type ManagedBlock struct {
	Site  ManagedSite
	Start int
	End   int
}

// SiteListing is one dashboard row: a managed site, or an apex redirect merged
// with the www site it points at.
type SiteListing struct {
	ID          string   `json:"id"`
	Type        string   `json:"type"`
	Domains     []string `json:"domains"`
	WWWRedirect bool     `json:"www_redirect"`
	// Deploy is nil for sites without a repository. The server fills it in.
	Deploy *DeployInfo `json:"deploy"`
}

// normalizeDomain lowercases and validates a single domain name.
func normalizeDomain(rawDomain string) (string, error) {
	domain := strings.ToLower(strings.TrimSpace(rawDomain))
	if domain == "" {
		return "", &CaddyError{"Enter a domain."}
	}
	if len(domain) > maxDomainLength || !domainPattern.MatchString(domain) {
		return "", &CaddyError{"Invalid domain: " + firstRunes(domain, 80)}
	}
	return domain, nil
}

// isApexDomain reports whether a validated domain is a root domain. Only
// two-label names count; example.co.uk is treated as a subdomain.
func isApexDomain(domain string) bool {
	return strings.Count(domain, ".") == 1
}

// siteIDFor builds the site id from a validated domain, for example
// blog.example.net becomes blog-example-net. It also names the web root.
func siteIDFor(domain string) string {
	return strings.ReplaceAll(domain, ".", "-")
}

// validateUpstream normalizes and validates a host:port reverse proxy target.
func validateUpstream(rawUpstream string) (string, error) {
	upstream := strings.ToLower(strings.TrimSpace(rawUpstream))
	match := upstreamPattern.FindStringSubmatch(upstream)
	if match == nil {
		return "", &CaddyError{"Upstream must look like host:port, e.g. 127.0.0.1:8080."}
	}
	port, err := strconv.Atoi(match[1])
	if err != nil || port < 1 || port > maxPort {
		return "", &CaddyError{"Upstream port must be between 1 and 65535."}
	}
	return upstream, nil
}

const staticBody = `	file_server

	encode zstd gzip

	try_files {path} {path}.html {path}/index.html

	header {
		Strict-Transport-Security "max-age=31536000; includeSubDomains; preload"
		X-Content-Type-Options "nosniff"
		X-Frame-Options "DENY"
		Referrer-Policy "strict-origin-when-cross-origin"
	}

	@static {
		path *.css *.js *.png *.jpg *.jpeg *.gif *.svg *.ico *.woff *.woff2
	}
	header @static Cache-Control "public, max-age=31536000"

	@html {
		path *.html
	}
	header @html Cache-Control "public, max-age=300, must-revalidate"
`

const reverseProxyHead = `	encode zstd gzip

	@blocked {
		path /.git* /.env*
	}
	respond @blocked 403

	header {
		Strict-Transport-Security "max-age=31536000; includeSubDomains"
		X-Content-Type-Options "nosniff"
		X-Frame-Options "SAMEORIGIN"
		Referrer-Policy "strict-origin-when-cross-origin"
		Permissions-Policy "camera=(), microphone=(), geolocation=()"
		-Server
		-X-Powered-By
	}

	request_body {
		max_size 64MB
	}

`

const reverseProxyTransport = `		transport http {
			dial_timeout 5s
			response_header_timeout 60s
		}
	}

`

// renderBlock wraps a site body in its address line and begin/end markers.
func renderBlock(site ManagedSite, body string) string {
	return "# BEGIN falcon-ssm id=" + site.ID + " type=" + site.Type + " domains=" + site.DomainText + "\n" +
		strings.Join(site.Domains(), ", ") + " {\n" +
		body +
		"}\n" +
		"# END falcon-ssm id=" + site.ID + "\n"
}

// renderStaticBlock renders a static site served from siteRoot.
func renderStaticBlock(site ManagedSite, siteRoot string) string {
	return renderBlock(site, "\troot * "+siteRoot+"\n"+staticBody)
}

// renderRedirectBlock renders a permanent redirect from an apex domain to www.
func renderRedirectBlock(site ManagedSite) string {
	return renderBlock(site, "\tredir https://www."+site.DomainText+"{uri} permanent\n")
}

// renderReverseProxyBlock renders a proxy to upstream with its own log in logDir.
func renderReverseProxyBlock(site ManagedSite, upstream string, logDir string) string {
	return renderBlock(site, reverseProxyHead+
		"\treverse_proxy "+upstream+" {\n"+
		reverseProxyTransport+
		"\tlog {\n\t\toutput file "+filepath.Join(logDir, site.ID+".log")+"\n\t}\n")
}

// splitLines splits text on newlines, without an empty item for a final newline.
func splitLines(text string) []string {
	if text == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(text, "\n"), "\n")
}

// findManagedBlocks locates managed blocks. Malformed or unterminated blocks
// are ignored, so they are never modified.
func findManagedBlocks(lines []string) []ManagedBlock {
	var blocks []ManagedBlock
	var open *ManagedBlock
	for index, line := range lines {
		match := markerPattern.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		kind, siteID, siteType, domainText := match[1], match[2], match[3], match[4]
		switch {
		case kind == "BEGIN" && isMarkerSiteType(siteType):
			open = &ManagedBlock{Site: ManagedSite{siteID, siteType, domainText}, Start: index}
		case kind == "END" && open != nil && open.Site.ID == siteID:
			open.End = index
			blocks = append(blocks, *open)
			open = nil
		}
	}
	return blocks
}

func isMarkerSiteType(siteType string) bool {
	return siteType == siteTypeStatic || siteType == siteTypeReverseProxy || siteType == siteTypeRedirect
}

// findWWWPartner finds the static www site that an apex redirect points at.
// Only redirect sites can have a partner.
func findWWWPartner(site ManagedSite, blocks []ManagedBlock) (ManagedSite, bool) {
	if site.Type != siteTypeRedirect {
		return ManagedSite{}, false
	}
	for _, block := range blocks {
		if block.Site.Type == siteTypeStatic && block.Site.DomainText == "www."+site.DomainText {
			return block.Site, true
		}
	}
	return ManagedSite{}, false
}

// groupWWWRedirects merges each apex redirect and its www site into one static
// listing for the apex domain. Other sites get one listing each, in file order.
func groupWWWRedirects(blocks []ManagedBlock) []SiteListing {
	// Partners are matched by whole site, not by id alone: a www site can share
	// its id with the apex redirect.
	partners := map[ManagedSite]bool{}
	for _, block := range blocks {
		if partner, found := findWWWPartner(block.Site, blocks); found {
			partners[partner] = true
		}
	}

	listings := []SiteListing{}
	for _, block := range blocks {
		site := block.Site
		if partners[site] {
			continue
		}
		listing := SiteListing{ID: site.ID, Type: site.Type, Domains: site.Domains()}
		if _, found := findWWWPartner(site, blocks); found {
			listing.Type = siteTypeStatic
			listing.WWWRedirect = true
		}
		listings = append(listings, listing)
	}
	return listings
}

// removeLineRange returns lines without start..end inclusive, collapsing the
// blank lines left behind.
func removeLineRange(lines []string, start int, end int) []string {
	rest := lines[end+1:]
	for start > 0 && lines[start-1] == "" && len(rest) > 0 && rest[0] == "" {
		rest = rest[1:]
	}
	remaining := make([]string, 0, start+len(rest))
	remaining = append(remaining, lines[:start]...)
	return append(remaining, rest...)
}

// findSiteAddresses collects every lowercased site address declared at the top
// level of the Caddyfile, managed or not.
func findSiteAddresses(lines []string) map[string]bool {
	addresses := map[string]bool{}
	for _, line := range lines {
		if !siteAddressPattern.MatchString(line) {
			continue
		}
		header, _, _ := strings.Cut(line, "{")
		for _, address := range strings.Fields(strings.ReplaceAll(header, ",", " ")) {
			addresses[strings.ToLower(address)] = true
		}
	}
	return addresses
}

// firstRunes returns at most limit characters from the start of text.
func firstRunes(text string, limit int) string {
	characters := []rune(text)
	return string(characters[:min(limit, len(characters))])
}

// lastRunes returns at most limit characters from the end of text.
func lastRunes(text string, limit int) string {
	characters := []rune(text)
	return string(characters[max(0, len(characters)-limit):])
}
