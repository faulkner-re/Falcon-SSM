package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	gitTimeout = 5 * time.Minute
	// buildTimeout is a backstop; TimeoutStartSec in the build unit ends builds first.
	buildTimeout     = 20 * time.Minute
	maxBuildLogBytes = 256 * 1024
	buildUnit        = "falcon-ssm-build.service"
	githubURL        = "https://github.com/"
)

// Deployment results, as returned by the API.
const (
	deployRunning   = "running"
	deploySucceeded = "succeeded"
	deployFailed    = "failed"
)

var errDeployBusy = &CaddyError{"Another deployment is running. Try again when it is done."}

// buildScript runs inside the sandbox of the build unit.
//
//go:embed deploy/build_site.sh
var buildScript []byte

// Deployment describes a site's latest deployment.
type Deployment struct {
	Commit          string    `json:"commit"`
	User            string    `json:"user"`
	StartedAt       time.Time `json:"started_at"`
	DurationSeconds int       `json:"duration_seconds"`
	Result          string    `json:"result"`
	Error           string    `json:"error"`
}

// DeployInfo is the deployment part of a dashboard row.
type DeployInfo struct {
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
	// Last is nil until the site is first deployed.
	Last *Deployment `json:"last"`
}

// Deployer publishes static sites from their repositories. It runs one
// deployment at a time, because all builds share one systemd unit.
type Deployer struct {
	settings  Settings
	sources   map[string]SiteSource
	caddy     *CaddyManager
	remoteURL string
	lock      sync.Mutex
	isRunning bool
	latest    map[string]Deployment
}

// NewDeployer returns a deployer for the configured sources. It touches nothing
// on disk; call Recover before serving requests.
func NewDeployer(settings Settings, sources map[string]SiteSource, caddy *CaddyManager) *Deployer {
	return &Deployer{
		settings:  settings,
		sources:   sources,
		caddy:     caddy,
		remoteURL: githubURL,
		latest:    map[string]Deployment{},
	}
}

func (deployer *Deployer) recordPath(siteID string, extension string) string {
	return filepath.Join(deployer.settings.WorkDir, "records", siteID+extension)
}

// Recover loads the saved records and repairs what a stopped process may have
// left behind: a deployment marked as running, or a half-finished file swap.
func (deployer *Deployer) Recover() {
	deployer.lock.Lock()
	defer deployer.lock.Unlock()
	for siteID := range deployer.sources {
		if err := recoverSiteRoot(filepath.Join(deployer.settings.WebRoot, siteID)); err != nil {
			slog.Error("site_root_recovery_failed", "id", siteID, "error", err)
		}
		content, err := os.ReadFile(deployer.recordPath(siteID, ".json"))
		if err != nil {
			continue
		}
		var deployment Deployment
		if err := json.Unmarshal(content, &deployment); err != nil {
			slog.Warn("deploy_record_unreadable", "id", siteID, "error", err)
			continue
		}
		if deployment.Result == deployRunning {
			deployment.Result = deployFailed
			deployment.Error = "Falcon-SSM stopped during the deployment."
			deployer.saveRecord(siteID, deployment)
		}
		deployer.latest[siteID] = deployment
	}
}

// Info returns the deployment details of a site, or nil if it has no repository.
func (deployer *Deployer) Info(siteID string) *DeployInfo {
	source, found := deployer.sources[siteID]
	if !found {
		return nil
	}
	info := &DeployInfo{Repo: source.Repo, Branch: source.Branch}
	deployer.lock.Lock()
	defer deployer.lock.Unlock()
	if latest, deployed := deployer.latest[siteID]; deployed {
		info.Last = &latest
	}
	return info
}

// Log returns the saved log of a site's latest finished deployment.
func (deployer *Deployer) Log(siteID string) string {
	if _, found := deployer.sources[siteID]; !found {
		return ""
	}
	content, err := os.ReadFile(deployer.recordPath(siteID, ".log"))
	if err != nil {
		return ""
	}
	return string(content)
}

// Start begins a deployment in the background. Only one runs at a time.
func (deployer *Deployer) Start(siteID string, user string) error {
	source, found := deployer.sources[siteID]
	if !found {
		return &CaddyError{"This site has no repository in sites.ini."}
	}
	siteRoot, err := deployer.caddy.StaticSiteRoot(siteID)
	if err != nil {
		return err
	}

	deployer.lock.Lock()
	defer deployer.lock.Unlock()
	if deployer.isRunning {
		return errDeployBusy
	}
	if err := os.MkdirAll(filepath.Join(deployer.settings.WorkDir, "records"), 0o700); err != nil {
		slog.Error("work_dir_failed", "error", err)
		return &CaddyError{"Could not write to " + deployer.settings.WorkDir + ". Run first_time_install.sh to create it."}
	}
	deployment := Deployment{User: user, StartedAt: time.Now().UTC().Truncate(time.Second), Result: deployRunning}
	// The log on disk belongs to the deployment before this one.
	if err := os.RemoveAll(deployer.recordPath(siteID, ".log")); err != nil {
		slog.Warn("deploy_log_remove_failed", "id", siteID, "error", err)
	}
	deployer.saveRecord(siteID, deployment)
	deployer.latest[siteID] = deployment
	deployer.isRunning = true
	slog.Info("deploy_started", "id", siteID, "user", user, "repo", source.Repo, "branch", source.Branch)
	go deployer.run(siteID, source, siteRoot, deployment)
	return nil
}

func (deployer *Deployer) run(siteID string, source SiteSource, siteRoot string, deployment Deployment) {
	var log bytes.Buffer
	commit, err := deployer.deploy(source, siteRoot, &log)
	deployment.Commit = commit
	deployment.DurationSeconds = int(time.Since(deployment.StartedAt).Seconds())
	deployment.Result = deploySucceeded
	if err != nil {
		deployment.Result = deployFailed
		deployment.Error = err.Error()
		fmt.Fprintf(&log, "\nFailed: %s\nThe live site was not changed.\n", err)
	} else {
		fmt.Fprintln(&log, "\nPublished.")
	}
	slog.Info("deploy_finished", "id", siteID, "user", deployment.User, "commit", commit,
		"result", deployment.Result, "seconds", deployment.DurationSeconds, "error", deployment.Error)

	deployer.lock.Lock()
	defer deployer.lock.Unlock()
	text := strings.ToValidUTF8(log.String(), "\uFFFD")
	if err := os.WriteFile(deployer.recordPath(siteID, ".log"), []byte(text), 0o600); err != nil {
		slog.Error("deploy_log_write_failed", "id", siteID, "error", err)
	}
	deployer.saveRecord(siteID, deployment)
	deployer.latest[siteID] = deployment
	deployer.isRunning = false
}

func (deployer *Deployer) saveRecord(siteID string, deployment Deployment) {
	content, err := json.Marshal(deployment)
	if err == nil {
		err = os.WriteFile(deployer.recordPath(siteID, ".json"), content, 0o600)
	}
	if err != nil {
		slog.Error("deploy_record_write_failed", "id", siteID, "error", err)
	}
}

// deploy fetches, builds and publishes a site. It returns the commit as soon as
// it is known, also on failure.
func (deployer *Deployer) deploy(source SiteSource, siteRoot string, log *bytes.Buffer) (string, error) {
	jobDir := filepath.Join(deployer.settings.WorkDir, "job")
	if source.Build != "" {
		// A build can outlive the app if the app was stopped while it ran.
		if err := deployer.buildUnitAction("stop", log); err != nil {
			return "", errors.New("could not reset the build unit; check the sudoers line from first_time_install.sh")
		}
	}
	if err := os.RemoveAll(jobDir); err != nil {
		return "", err
	}
	// The build user reads this folder through a bind mount; the work dir around
	// it stays private.
	if err := os.Mkdir(jobDir, 0o755); err != nil {
		return "", err
	}
	defer os.RemoveAll(jobDir)

	// A build needs the whole repository. Otherwise only the output folder is published.
	archivePath := filepath.Join(jobDir, "source.tar")
	folder := "."
	if source.Build == "" {
		folder = source.Output
	}
	commit, err := deployer.fetchSource(source, folder, archivePath, log)
	if err != nil {
		return commit, err
	}
	if source.Build != "" {
		archivePath = filepath.Join(jobDir, "output.tar")
		if err := deployer.build(source, jobDir, archivePath, log); err != nil {
			return commit, err
		}
	}
	return commit, publishTar(archivePath, siteRoot)
}

// fetchSource writes one folder of the branch's newest commit to a tar file. The
// archive has no git data or credentials, so it is safe to hand to a build.
func (deployer *Deployer) fetchSource(source SiteSource, folder string, archivePath string, log *bytes.Buffer) (string, error) {
	repoDir := filepath.Join(deployer.settings.WorkDir, "repo")
	if err := os.RemoveAll(repoDir); err != nil {
		return "", err
	}
	defer os.RemoveAll(repoDir)
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()

	fmt.Fprintf(log, "Fetching %s, branch %s\n", source.Repo, source.Branch)
	if _, err := runGit(ctx, log, "init", "--quiet", "--bare", repoDir); err != nil {
		return "", errors.New("could not prepare a git repository")
	}
	_, err := runGit(ctx, log, "--git-dir", repoDir,
		// gh answers git's password prompt with the service user's own login.
		"-c", "credential."+strings.TrimSuffix(githubURL, "/")+".helper=!gh auth git-credential",
		"fetch", "--quiet", "--depth=1", "--no-tags", deployer.remoteURL+source.Repo+".git", "refs/heads/"+source.Branch)
	if err != nil {
		return "", errors.New("could not fetch the repository; check the repo and branch, and that gh is signed in as the service user")
	}
	commit, err := runGit(ctx, log, "--git-dir", repoDir, "rev-parse", "FETCH_HEAD")
	if err != nil {
		return "", errors.New("could not read the commit")
	}
	fmt.Fprintf(log, "Commit %s\n", commit)

	tree := commit
	if folder != "." {
		tree += ":" + folder
	}
	if _, err := runGit(ctx, log, "--git-dir", repoDir, "archive", "--format=tar", "--output="+archivePath, tree); err != nil {
		return commit, errors.New("could not read the files to publish; check the output folder")
	}
	return commit, os.Chmod(archivePath, 0o644)
}

// runGit runs git without the app's secrets in its environment. Error output
// goes to log; standard output is returned.
func runGit(ctx context.Context, log io.Writer, arguments ...string) (string, error) {
	command := exec.CommandContext(ctx, "git", arguments...)
	command.Env = []string{"LC_ALL=C", "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
	for _, name := range []string{"PATH", "HOME", "XDG_CONFIG_HOME", "GH_CONFIG_DIR", "GH_TOKEN"} {
		if value := os.Getenv(name); value != "" {
			command.Env = append(command.Env, name+"="+value)
		}
	}
	var output bytes.Buffer
	command.Stdout = &output
	command.Stderr = log
	command.WaitDelay = time.Second
	err := command.Run()
	if err != nil {
		slog.Warn("git_failed", "error", err)
	}
	return strings.TrimSpace(output.String()), err
}

// build runs the site's build command in the sandboxed systemd unit, which reads
// its job from jobDir and writes the built files to outputPath.
func (deployer *Deployer) build(source SiteSource, jobDir string, outputPath string, log *bytes.Buffer) error {
	logPath := filepath.Join(jobDir, "build.log")
	files := []struct {
		path    string
		content string
		mode    os.FileMode
	}{
		{filepath.Join(jobDir, "build_site.sh"), string(buildScript), 0o644},
		{filepath.Join(jobDir, "command.sh"), source.Build + "\n", 0o644},
		{filepath.Join(jobDir, "output_folder"), source.Output + "\n", 0o644},
		// The build user may write to these two existing files and nothing else.
		{outputPath, "", 0o666},
		{logPath, "", 0o666},
	}
	for _, file := range files {
		if err := os.WriteFile(file.path, []byte(file.content), file.mode); err != nil {
			return err
		}
		// WriteFile's mode is reduced by the umask.
		if err := os.Chmod(file.path, file.mode); err != nil {
			return err
		}
	}

	fmt.Fprintf(log, "Building: %s\n", source.Build)
	buildErr := deployer.buildUnitAction("start", log)
	if err := appendBuildLog(log, logPath); err != nil {
		slog.Warn("build_log_read_failed", "error", err)
	}
	if buildErr != nil {
		return errors.New("the build failed or ran out of time")
	}
	return nil
}

func appendBuildLog(log *bytes.Buffer, logPath string) error {
	file, err := os.Open(logPath)
	if err != nil {
		return err
	}
	defer file.Close()
	_, err = io.Copy(log, io.LimitReader(file, maxBuildLogBytes))
	return err
}

// buildUnitAction starts or stops the build unit. Start returns when the build
// has finished.
func (deployer *Deployer) buildUnitAction(action string, log io.Writer) error {
	ctx, cancel := context.WithTimeout(context.Background(), buildTimeout)
	defer cancel()
	command := exec.CommandContext(ctx, deployer.settings.SudoBinary,
		"-n", deployer.settings.SystemctlBinary, action, buildUnit)
	command.Stdout = log
	command.Stderr = log
	command.WaitDelay = time.Second
	err := command.Run()
	if err != nil {
		slog.Warn("build_unit_failed", "action", action, "error", err)
	}
	return err
}
