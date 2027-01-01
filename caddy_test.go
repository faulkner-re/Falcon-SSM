package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// rootPlaceholder stands for the temporary directory in recorded text.
const rootPlaceholder = "@ROOT@"

type recordedCase struct {
	Input  string `json:"input"`
	Output string `json:"output"`
	Error  string `json:"error"`
}

type recordedStep struct {
	SiteRequest
	Operation     string        `json:"op"`
	SiteID        string        `json:"site_id"`
	ValidateFails bool          `json:"validate_fails"`
	Error         string        `json:"error"`
	Caddyfile     string        `json:"caddyfile"`
	WebRoots      []string      `json:"web_roots"`
	Backups       int           `json:"backups"`
	Listings      []SiteListing `json:"listings"`
}

// recordedBehavior is output captured from the original Python version.
type recordedBehavior struct {
	Domains   []recordedCase `json:"domains"`
	Upstreams []recordedCase `json:"upstreams"`
	Scenarios []struct {
		Name    string         `json:"name"`
		Initial string         `json:"initial"`
		Steps   []recordedStep `json:"steps"`
	} `json:"scenarios"`
}

func loadRecordedBehavior(test *testing.T) recordedBehavior {
	test.Helper()
	content, err := os.ReadFile("testdata/python_behavior.json")
	if err != nil {
		test.Fatal(err)
	}
	var behavior recordedBehavior
	if err := json.Unmarshal(content, &behavior); err != nil {
		test.Fatal(err)
	}
	return behavior
}

// testHost is a temporary directory standing in for a web host. Its fake caddy
// and sudo fail while the file fail exists.
type testHost struct {
	root     string
	settings Settings
	sources  map[string]SiteSource
}

func newTestHost(test *testing.T, caddyfile string) testHost {
	test.Helper()
	root := test.TempDir()
	host := testHost{root: root, settings: Settings{
		Caddyfile:       filepath.Join(root, "Caddyfile"),
		CaddyBinary:     filepath.Join(root, "caddy"),
		SystemctlBinary: filepath.Join(root, "systemctl"),
		SudoBinary:      filepath.Join(root, "sudo"),
		ServiceName:     "caddy",
		BackupDir:       filepath.Join(root, "backups"),
		MaxBackups:      3,
		WebRoot:         filepath.Join(root, "www"),
		SiteLogDir:      filepath.Join(root, "logs"),
		LogFile:         filepath.Join(root, "access.log"),
		LogLines:        2,
		RefreshSeconds:  300,
		WorkDir:         filepath.Join(root, "work"),
	}}
	script := "#!/bin/sh\nif [ -e '" + root + "/fail' ]; then echo 'bad config' >&2; exit 1; fi\nprintf '%s\\n' \"$*\" >>'" + root + "/calls'\n"
	writeTestFile(test, host.settings.CaddyBinary, script, 0o755)
	writeTestFile(test, host.settings.SudoBinary, script, 0o755)
	writeTestFile(test, host.settings.SystemctlBinary, "#!/bin/sh\necho inactive\nexit 3\n", 0o755)
	writeTestFile(test, host.settings.Caddyfile, caddyfile, 0o640)
	if err := os.Mkdir(host.settings.WebRoot, 0o755); err != nil {
		test.Fatal(err)
	}
	return host
}

func (host testHost) setFailing(test *testing.T, failing bool) {
	test.Helper()
	path := filepath.Join(host.root, "fail")
	if failing {
		writeTestFile(test, path, "", 0o644)
		return
	}
	if err := os.RemoveAll(path); err != nil {
		test.Fatal(err)
	}
}

func writeTestFile(test *testing.T, path string, content string, mode os.FileMode) {
	test.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		test.Fatal(err)
	}
}

func readTestFile(test *testing.T, path string) string {
	test.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		test.Fatal(err)
	}
	return string(content)
}

func directoryNames(path string) []string {
	names := []string{}
	entries, _ := os.ReadDir(path)
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestValidationMatchesPython(test *testing.T) {
	behavior := loadRecordedBehavior(test)
	check := func(validate func(string) (string, error), cases []recordedCase) {
		for _, recorded := range cases {
			output, err := validate(recorded.Input)
			if output != recorded.Output || errorText(err) != recorded.Error {
				test.Errorf("%q: got (%q, %q), want (%q, %q)", recorded.Input, output, errorText(err), recorded.Output, recorded.Error)
			}
		}
	}
	check(normalizeDomain, behavior.Domains)
	check(validateUpstream, behavior.Upstreams)
}

func TestEditsMatchPython(test *testing.T) {
	for _, scenario := range loadRecordedBehavior(test).Scenarios {
		test.Run(scenario.Name, func(test *testing.T) {
			host := newTestHost(test, scenario.Initial)
			manager := NewCaddyManager(host.settings)
			for index, step := range scenario.Steps {
				host.setFailing(test, step.ValidateFails)
				var err error
				if step.Operation == "add" {
					_, err = manager.AddSite(step.SiteRequest)
				} else {
					err = manager.RemoveSite(step.SiteID)
				}
				scrub := func(text string) string { return strings.ReplaceAll(text, host.root, rootPlaceholder) }
				if got := scrub(errorText(err)); got != step.Error {
					test.Errorf("step %d error: got %q, want %q", index, got, step.Error)
				}
				if got := scrub(readTestFile(test, host.settings.Caddyfile)); got != step.Caddyfile {
					test.Errorf("step %d Caddyfile:\ngot  %q\nwant %q", index, got, step.Caddyfile)
				}
				if got := directoryNames(host.settings.WebRoot); !reflect.DeepEqual(got, step.WebRoots) {
					test.Errorf("step %d web roots: got %v, want %v", index, got, step.WebRoots)
				}
				if got := len(directoryNames(host.settings.BackupDir)); got != step.Backups {
					test.Errorf("step %d backups: got %d, want %d", index, got, step.Backups)
				}
				listings, err := manager.ListSites()
				if err != nil || !reflect.DeepEqual(listings, step.Listings) {
					test.Errorf("step %d listings: got %+v (%v), want %+v", index, listings, err, step.Listings)
				}
			}
		})
	}
}

func TestRollbackRestoresExactBytes(test *testing.T) {
	original := "user.net {\r\n}\r\n"
	host := newTestHost(test, original)
	host.setFailing(test, true)
	if _, err := NewCaddyManager(host.settings).AddSite(SiteRequest{Domain: "example.net", SiteType: siteTypeStatic}); err == nil {
		test.Fatal("expected a validation error")
	}
	if got := readTestFile(test, host.settings.Caddyfile); got != original {
		test.Errorf("got %q, want %q", got, original)
	}
}

func TestEditKeepsFileModeAndBacksUpOriginal(test *testing.T) {
	host := newTestHost(test, "user.net {\n}\n")
	if _, err := NewCaddyManager(host.settings).AddSite(SiteRequest{Domain: "example.net", SiteType: siteTypeStatic}); err != nil {
		test.Fatal(err)
	}
	info, err := os.Stat(host.settings.Caddyfile)
	if err != nil || info.Mode().Perm() != 0o640 {
		test.Errorf("mode: got %v (%v), want 0640", info.Mode(), err)
	}
	backups := directoryNames(host.settings.BackupDir)
	if len(backups) != 1 || readTestFile(test, filepath.Join(host.settings.BackupDir, backups[0])) != "user.net {\n}\n" {
		test.Errorf("backup does not hold the original text: %v", backups)
	}
}

func TestBackupFailureLeavesCaddyfileUntouched(test *testing.T) {
	host := newTestHost(test, "user.net {\n}\n")
	writeTestFile(test, host.settings.BackupDir, "a file, not a directory", 0o644)
	_, err := NewCaddyManager(host.settings).AddSite(SiteRequest{Domain: "example.net", SiteType: siteTypeStatic})
	if errorText(err) != "Could not back up the Caddyfile; no changes were made." {
		test.Errorf("got %v", err)
	}
	if got := readTestFile(test, host.settings.Caddyfile); got != "user.net {\n}\n" {
		test.Errorf("Caddyfile changed: %q", got)
	}
}

func TestValidateRunsAsCaddyUser(test *testing.T) {
	host := newTestHost(test, "")
	host.settings.CaddyUser = "caddy"
	if err := NewCaddyManager(host.settings).Validate(); err != nil {
		test.Fatal(err)
	}
	want := "-n -u caddy " + host.settings.CaddyBinary + " validate --config " + host.settings.Caddyfile + " --adapter caddyfile\n"
	if got := readTestFile(test, filepath.Join(host.root, "calls")); got != want {
		test.Errorf("command: got %q, want %q", got, want)
	}
}

func TestServiceAction(test *testing.T) {
	host := newTestHost(test, "")
	manager := NewCaddyManager(host.settings)
	if message, err := manager.ServiceAction("reload"); err != nil || message != "Caddy reload succeeded." {
		test.Errorf("got %q, %v", message, err)
	}
	want := "validate --config " + host.settings.Caddyfile + " --adapter caddyfile\n-n " + host.settings.SystemctlBinary + " reload caddy\n"
	if got := readTestFile(test, filepath.Join(host.root, "calls")); got != want {
		test.Errorf("commands: got %q, want %q", got, want)
	}
	if _, err := manager.ServiceAction("restart"); errorText(err) != "Unknown service action." {
		test.Errorf("got %v", err)
	}
	host.setFailing(test, true)
	if _, err := manager.ServiceAction("reload"); errorText(err) != "Caddyfile validation failed: bad config" {
		test.Errorf("got %v", err)
	}
	if _, err := manager.ServiceAction("stop"); errorText(err) != "Caddy stop failed: bad config" {
		test.Errorf("got %v", err)
	}
	if got := manager.ServiceStatus(); got != "inactive" {
		test.Errorf("status: got %q, want inactive", got)
	}
}
