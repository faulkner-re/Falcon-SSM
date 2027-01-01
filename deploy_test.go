package main

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const blogCaddyfile = "user.net {\n}\n"

// newDeployHost is a test host with a managed blog.example.net site, and a local
// repository standing in for GitHub. Its fake sudo runs the real build script.
func newDeployHost(test *testing.T, source SiteSource, files map[string]string) (testHost, *Deployer) {
	test.Helper()
	host := newTestHost(test, blogCaddyfile)
	source.Repo = "owner/blog"
	source.Branch = "main"
	host.sources = map[string]SiteSource{"blog-example-net": source}
	writeTestFile(test, host.settings.SudoBinary, "#!/bin/sh\nprintf '%s\\n' \"$*\" >>'"+host.root+"/calls'\n"+
		"[ \"$3\" = stop ] || exec bash '"+host.settings.WorkDir+"/job/build_site.sh'\n", 0o755)

	repoDir := filepath.Join(host.root, "remote", "owner", "blog.git")
	for name, content := range files {
		path := filepath.Join(repoDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			test.Fatal(err)
		}
		writeTestFile(test, path, content, 0o644)
	}
	for _, arguments := range [][]string{
		{"init", "--quiet", "--initial-branch=main"}, {"add", "--all"},
		{"-c", "user.name=Test", "-c", "user.email=test@example.net", "-c", "commit.gpgsign=false", "commit", "--quiet", "--message=Test"},
	} {
		command := exec.Command("git", append([]string{"-C", repoDir}, arguments...)...)
		if output, err := command.CombinedOutput(); err != nil {
			test.Fatalf("git %v: %v %s", arguments, err, output)
		}
	}

	manager := NewCaddyManager(host.settings)
	if _, err := manager.AddSite(SiteRequest{Domain: "blog.example.net", SiteType: siteTypeStatic}); err != nil {
		test.Fatal(err)
	}
	writeTestFile(test, filepath.Join(host.settings.WebRoot, "blog-example-net", "index.html"), "old", 0o644)
	deployer := NewDeployer(host.settings, host.sources, manager)
	deployer.remoteURL = filepath.Join(host.root, "remote") + "/"
	return host, deployer
}

func waitForDeployment(test *testing.T, deployer *Deployer) Deployment {
	test.Helper()
	for range 600 {
		if last := deployer.Info("blog-example-net").Last; last != nil && last.Result != deployRunning {
			return *last
		}
		time.Sleep(50 * time.Millisecond)
	}
	test.Fatal("deployment did not finish")
	return Deployment{}
}

func deployBlog(test *testing.T, deployer *Deployer) Deployment {
	test.Helper()
	if err := deployer.Start("blog-example-net", "admin"); err != nil {
		test.Fatal(err)
	}
	return waitForDeployment(test, deployer)
}

func TestDeployWithoutBuild(test *testing.T) {
	host, deployer := newDeployHost(test, SiteSource{Output: "public"}, map[string]string{
		"public/index.html": "new", "public/css/site.css": "css", "public/.env": "secret",
		"public/.well-known/security.txt": "contact", "README.md": "not published",
	})
	deployment := deployBlog(test, deployer)
	if deployment.Result != deploySucceeded || len(deployment.Commit) != 40 || deployment.User != "admin" {
		test.Fatalf("got %+v\n%s", deployment, deployer.Log("blog-example-net"))
	}
	siteRoot := filepath.Join(host.settings.WebRoot, "blog-example-net")
	if got, want := directoryNames(siteRoot), []string{".well-known", "css", "index.html"}; !reflect.DeepEqual(got, want) {
		test.Errorf("published %v, want %v", got, want)
	}
	if got := readTestFile(test, filepath.Join(hiddenSibling(siteRoot, "previous"), "index.html")); got != "old" {
		test.Errorf("previous version: got %q", got)
	}
	if _, err := os.Stat(filepath.Join(host.root, "calls")); err == nil {
		if calls := readTestFile(test, filepath.Join(host.root, "calls")); strings.Contains(calls, buildUnit) {
			test.Error("a site without a build command must not use the build unit")
		}
	}
	if got := directoryNames(host.settings.WorkDir); !reflect.DeepEqual(got, []string{"records"}) {
		test.Errorf("left behind: %v", got)
	}

	// Deploying again replaces the files and the previous version.
	if second := deployBlog(test, deployer); second.Result != deploySucceeded {
		test.Errorf("second deployment: %+v", second)
	}
	if got := readTestFile(test, filepath.Join(hiddenSibling(siteRoot, "previous"), "index.html")); got != "new" {
		test.Errorf("previous version after the second deployment: got %q", got)
	}
}

func TestDeployWithBuild(test *testing.T) {
	test.Setenv("SSM_SECRET_KEY", "must-not-leak")
	host, deployer := newDeployHost(test, SiteSource{Output: "_site", Build: "mkdir _site && cp source.html _site/index.html && echo built"},
		map[string]string{"source.html": "generated"})
	deployment := deployBlog(test, deployer)
	log := deployer.Log("blog-example-net")
	if deployment.Result != deploySucceeded || !strings.Contains(log, "built\n") || !strings.Contains(log, deployment.Commit) {
		test.Fatalf("got %+v\n%s", deployment, log)
	}
	if got := readTestFile(test, filepath.Join(host.settings.WebRoot, "blog-example-net", "index.html")); got != "generated" {
		test.Errorf("got %q", got)
	}
	calls := readTestFile(test, filepath.Join(host.root, "calls"))
	for _, action := range []string{"stop", "start"} {
		if want := "-n " + host.settings.SystemctlBinary + " " + action + " " + buildUnit + "\n"; !strings.Contains(calls, want) {
			test.Errorf("missing command %q", want)
		}
	}
}

func TestFailedDeploymentKeepsLiveSite(test *testing.T) {
	cases := []struct {
		name   string
		source SiteSource
		want   string
	}{
		{"build fails", SiteSource{Output: ".", Build: "echo broken >&2; false; echo not reached"}, "the build failed"},
		{"no output folder", SiteSource{Output: "_site", Build: "true"}, "the build failed"},
		{"no index.html", SiteSource{Output: "docs"}, "no index.html"},
		{"missing folder", SiteSource{Output: "missing"}, "check the output folder"},
		{"link in output", SiteSource{Output: ".", Build: "touch index.html && ln -s /etc/passwd link"}, "links and special files"},
	}
	for _, testCase := range cases {
		test.Run(testCase.name, func(test *testing.T) {
			host, deployer := newDeployHost(test, testCase.source, map[string]string{"docs/page.html": "page"})
			deployment := deployBlog(test, deployer)
			if deployment.Result != deployFailed || !strings.Contains(deployment.Error, testCase.want) {
				test.Errorf("got %+v, want error %q", deployment, testCase.want)
			}
			if got := readTestFile(test, filepath.Join(host.settings.WebRoot, "blog-example-net", "index.html")); got != "old" {
				test.Errorf("live site changed: %q", got)
			}
			if got := directoryNames(host.settings.WebRoot); !reflect.DeepEqual(got, []string{"blog-example-net"}) {
				test.Errorf("left behind: %v", got)
			}
			if log := deployer.Log("blog-example-net"); !strings.Contains(log, "The live site was not changed.") || strings.Contains(log, "\nnot reached") {
				test.Errorf("log: %s", log)
			}
		})
	}
}

func TestFailedFetchIsReported(test *testing.T) {
	_, deployer := newDeployHost(test, SiteSource{Output: "."}, map[string]string{"index.html": "new"})
	deployer.remoteURL += "missing/"
	if deployment := deployBlog(test, deployer); deployment.Result != deployFailed || !strings.Contains(deployment.Error, "could not fetch") {
		test.Errorf("got %+v", deployment)
	}
}

func TestOneDeploymentAtATime(test *testing.T) {
	host, deployer := newDeployHost(test, SiteSource{Output: ".", Build: "while [ ! -e \"$RELEASE_FILE\" ]; do sleep 0.05; done; touch index.html"},
		map[string]string{"README.md": "text"})
	release := filepath.Join(host.root, "release")
	test.Setenv("RELEASE_FILE", release)
	if err := deployer.Start("blog-example-net", "admin"); err != nil {
		test.Fatal(err)
	}
	if err := deployer.Start("blog-example-net", "admin"); err != errDeployBusy {
		test.Errorf("second deployment: got %v", err)
	}
	writeTestFile(test, release, "", 0o644)
	if deployment := waitForDeployment(test, deployer); deployment.Result != deploySucceeded {
		test.Errorf("got %+v", deployment)
	}
}

func TestLongBuildLogIsCut(test *testing.T) {
	_, deployer := newDeployHost(test, SiteSource{Output: ".", Build: "head -c 1000000 /dev/zero | tr '\\0' x; touch index.html"}, map[string]string{"README.md": "text"})
	if deployment := deployBlog(test, deployer); deployment.Result != deploySucceeded {
		test.Errorf("got %+v", deployment)
	}
	if size := len(deployer.Log("blog-example-net")); size > maxBuildLogBytes+1000 {
		test.Errorf("log has %d bytes", size)
	}
}

func TestStartRejectsOtherSites(test *testing.T) {
	host, deployer := newDeployHost(test, SiteSource{Output: "."}, map[string]string{"index.html": "new"})
	if err := deployer.Start("user-net", "admin"); errorText(err) != "This site has no repository in sites.ini." {
		test.Errorf("got %v", err)
	}
	edited := strings.Replace(readTestFile(test, host.settings.Caddyfile), "root * ", "root * /elsewhere", 1)
	writeTestFile(test, host.settings.Caddyfile, edited, 0o644)
	if err := deployer.Start("blog-example-net", "admin"); !strings.Contains(errorText(err), "not a static site served from") {
		test.Errorf("got %v", err)
	}
}

func TestStaticSiteRootOfWWWPair(test *testing.T) {
	host := newTestHost(test, "")
	manager := NewCaddyManager(host.settings)
	if _, err := manager.AddSite(SiteRequest{Domain: "example.net", SiteType: siteTypeStatic, RedirectToWWW: true}); err != nil {
		test.Fatal(err)
	}
	if _, err := manager.AddSite(SiteRequest{Domain: "app.example.net", SiteType: siteTypeReverseProxy, Upstream: "web:80"}); err != nil {
		test.Fatal(err)
	}
	if got, err := manager.StaticSiteRoot("example-net"); err != nil || got != filepath.Join(host.settings.WebRoot, "example-net") {
		test.Errorf("got %q, %v", got, err)
	}
	if _, err := manager.StaticSiteRoot("app-example-net"); err == nil {
		test.Error("accepted a reverse proxy")
	}
}

func TestRecoverAfterCrash(test *testing.T) {
	host, deployer := newDeployHost(test, SiteSource{Output: "."}, map[string]string{"index.html": "new"})
	siteRoot := filepath.Join(host.settings.WebRoot, "blog-example-net")
	if err := os.Rename(siteRoot, hiddenSibling(siteRoot, "previous")); err != nil {
		test.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(host.settings.WorkDir, "records"), 0o700); err != nil {
		test.Fatal(err)
	}
	deployer.saveRecord("blog-example-net", Deployment{User: "admin", Result: deployRunning})
	deployer.Recover()
	if got := readTestFile(test, filepath.Join(siteRoot, "index.html")); got != "old" {
		test.Errorf("got %q", got)
	}
	if last := deployer.Info("blog-example-net").Last; last == nil || last.Result != deployFailed {
		test.Errorf("got %+v", last)
	}
}

func TestExtractTarRejectsUnsafePaths(test *testing.T) {
	for _, header := range []tar.Header{
		{Name: "../escape.html", Typeflag: tar.TypeReg},
		{Name: "/etc/escape.html", Typeflag: tar.TypeReg},
		{Name: "link", Linkname: "/etc", Typeflag: tar.TypeSymlink},
		{Name: "hard", Linkname: "index.html", Typeflag: tar.TypeLink},
		{Name: "pipe", Typeflag: tar.TypeFifo},
		{Name: "huge", Typeflag: tar.TypeReg, Size: maxPublishedBytes + 1},
	} {
		var archive bytes.Buffer
		header.Mode = 0o644
		if err := tar.NewWriter(&archive).WriteHeader(&header); err != nil {
			test.Fatal(err)
		}
		directory := filepath.Join(test.TempDir(), "site")
		if err := os.Mkdir(directory, 0o755); err != nil {
			test.Fatal(err)
		}
		if err := extractTar(&archive, directory); err == nil {
			test.Errorf("accepted %q", header.Name)
		}
		if got := directoryNames(directory); len(got) != 0 {
			test.Errorf("%q created %v", header.Name, got)
		}
	}
}

func TestLoadSiteSources(test *testing.T) {
	path := filepath.Join(test.TempDir(), "sites.ini")
	if sources, err := LoadSiteSources(path); err != nil || len(sources) != 0 {
		test.Errorf("missing file: got %v, %v", sources, err)
	}
	if _, err := LoadSiteSources("sites.ini.example"); err != nil {
		test.Errorf("shipped example: %v", err)
	}
	writeTestFile(test, path, "[blog-example-net]\nrepo = owner/blog\nbuild = echo \"a # b\" && echo 'c'\noutput = _site/\n", 0o600)
	sources, err := LoadSiteSources(path)
	want := SiteSource{Repo: "owner/blog", Branch: "main", Build: `echo "a # b" && echo 'c'`, Output: "_site"}
	if err != nil || sources["blog-example-net"] != want {
		test.Errorf("got %+v, %v", sources, err)
	}
	for content, want := range map[string]string{
		"[blog-example-net]\n":                                "repo must look like",
		"[blog-example-net]\nrepo = https://github.com/a/b\n": "repo must look like",
		"[blog-example-net]\nrepo = owner/..\n":               "repo must look like",
		"[blog.example.net]\nrepo = a/b\n":                    "must be a site ID",
		"[../etc]\nrepo = a/b\n":                              "must be a site ID",
		"[a-net]\nrepo = a/b\nbranch = --upload-pack=x\n":     "branch is not a valid",
		"[a-net]\nrepo = a/b\noutput = ../x\n":                "output must be",
		"[a-net]\nrepo = a/b\noutput = /etc\n":                "output must be",
		"[a-net]\nrepo = a/b\nbiuld = make\n":                 "unknown setting: biuld",
	} {
		writeTestFile(test, path, content, 0o600)
		if _, err := LoadSiteSources(path); !strings.Contains(errorText(err), want) {
			test.Errorf("%q: got %v, want %q", content, err, want)
		}
	}
}

func TestDeployAPI(test *testing.T) {
	host, _ := newDeployHost(test, SiteSource{Output: "."}, map[string]string{"index.html": "new"})
	client := newTestClient(test, host, nil)
	response, _ := client.send("GET", "/api/sites/blog-example-net/deploy", "", nil)
	wantStatus(test, response, http.StatusUnauthorized)
	client.signIn()
	response, _ = client.send("POST", "/api/sites/blog-example-net/deploy", "{}", nil)
	wantStatus(test, response, http.StatusBadRequest)
	response, _ = client.api("POST", "/api/sites/user-net/deploy", "{}")
	wantStatus(test, response, http.StatusBadRequest)
	response, _ = client.send("GET", "/api/sites/user-net/deploy", "", nil)
	wantStatus(test, response, http.StatusNotFound)

	_, body := client.send("GET", "/api/status", "", nil)
	if !strings.Contains(body, `"deploy":{"repo":"owner/blog","branch":"main","last":null}`) {
		test.Errorf("status: %s", body)
	}
	_, body = client.send("GET", "/api/sites/blog-example-net/deploy", "", nil)
	var detail struct {
		Deploy DeployInfo `json:"deploy"`
		Log    string     `json:"log"`
	}
	if err := json.Unmarshal([]byte(body), &detail); err != nil || detail.Deploy.Repo != "owner/blog" {
		test.Errorf("got %s, %v", body, err)
	}
}
