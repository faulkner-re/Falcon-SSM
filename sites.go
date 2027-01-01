package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/ini.v1"
)

var (
	siteIDPattern = regexp.MustCompile(`^[a-z0-9-]+$`)
	repoPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_-][A-Za-z0-9._-]*$`)
	branchPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
	outputPattern = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._/-]*$`)
)

// SiteSource says where a site's files come from. It is only ever read from
// sites.ini on the server, so a stolen browser session cannot change commands.
type SiteSource struct {
	// Repo is a GitHub repository, as owner/name.
	Repo   string
	Branch string
	// Build is a shell command run in the build sandbox. Empty publishes the
	// repository's files as they are.
	Build string
	// Output is the folder to publish, relative to the repository root.
	Output string
}

// LoadSiteSources reads sites.ini, which has one section per site id. A missing
// file means no site has a repository. The error lists every problem found.
func LoadSiteSources(path string) (map[string]SiteSource, error) {
	sources := map[string]SiteSource{}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return sources, nil
	}
	file, err := ini.LoadSources(ini.LoadOptions{
		IgnoreInlineComment:     true,
		IgnoreContinuation:      true,
		PreserveSurroundedQuote: true,
	}, path)
	if err != nil {
		return nil, fmt.Errorf("could not load sites file: %w", err)
	}

	var problems []error
	for _, section := range file.Sections() {
		if section.Name() == ini.DefaultSection && len(section.Keys()) == 0 {
			continue
		}
		source, err := readSiteSource(section)
		if err != nil {
			problems = append(problems, fmt.Errorf("%s: [%s] %w", filepath.Base(path), section.Name(), err))
			continue
		}
		sources[section.Name()] = source
	}
	return sources, errors.Join(problems...)
}

func readSiteSource(section *ini.Section) (SiteSource, error) {
	source := SiteSource{Branch: "main", Output: "."}
	for _, key := range section.Keys() {
		value := strings.TrimSpace(key.Value())
		switch key.Name() {
		case "repo":
			source.Repo = value
		case "branch":
			source.Branch = value
		case "build":
			source.Build = value
		case "output":
			source.Output = value
		default:
			return source, fmt.Errorf("has an unknown setting: %s", key.Name())
		}
	}
	switch {
	case !siteIDPattern.MatchString(section.Name()):
		return source, errors.New("must be a site ID as shown on the dashboard, such as blog-example-net")
	case !repoPattern.MatchString(source.Repo):
		return source, errors.New("repo must look like owner/name")
	case !branchPattern.MatchString(source.Branch) || strings.Contains(source.Branch, ".."):
		return source, errors.New("branch is not a valid branch name")
	case !outputPattern.MatchString(source.Output) || !filepath.IsLocal(source.Output):
		return source, errors.New("output must be a folder inside the repository")
	}
	source.Output = filepath.Clean(source.Output)
	return source, nil
}
