package main

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const (
	maxPublishedFiles = 100_000
	maxPublishedBytes = 2 << 30
)

// publishTar unpacks a tar file next to siteRoot and then swaps it in, so the
// live site is unchanged until every file is ready. The replaced files are kept
// in a hidden folder until the next deployment.
func publishTar(tarPath string, siteRoot string) error {
	archive, err := os.Open(tarPath)
	if err != nil {
		return err
	}
	defer archive.Close()

	staging := hiddenSibling(siteRoot, "new")
	if err := os.RemoveAll(staging); err != nil {
		return err
	}
	if err := os.Mkdir(staging, 0o755); err != nil {
		return err
	}
	// After a successful swap the staging folder no longer exists.
	defer os.RemoveAll(staging)
	if err := extractTar(archive, staging); err != nil {
		return err
	}
	if info, err := os.Stat(filepath.Join(staging, "index.html")); err != nil || !info.Mode().IsRegular() {
		return errors.New("the output folder has no index.html")
	}
	return swapSiteRoot(staging, siteRoot)
}

func hiddenSibling(siteRoot string, suffix string) string {
	return filepath.Join(filepath.Dir(siteRoot), "."+filepath.Base(siteRoot)+"."+suffix)
}

// extractTar unpacks an untrusted archive into directory. It accepts only plain
// files and folders within the size limits, and skips hidden files.
func extractTar(archive io.Reader, directory string) error {
	root, err := os.OpenRoot(directory)
	if err != nil {
		return err
	}
	defer root.Close()

	reader := tar.NewReader(archive)
	remainingBytes := int64(maxPublishedBytes)
	for range maxPublishedFiles {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("could not read the built files: %w", err)
		}
		// git archive starts with a global header that holds the commit id.
		if header.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name := filepath.Clean(header.Name)
		if !filepath.IsLocal(name) {
			return fmt.Errorf("unsafe path in the built files: %q", header.Name)
		}
		if isHiddenPath(name) {
			continue
		}
		switch header.Typeflag {
		case tar.TypeDir:
			err = root.MkdirAll(name, 0o755)
		case tar.TypeReg:
			remainingBytes -= header.Size
			if remainingBytes < 0 {
				return errors.New("the built files are too large")
			}
			err = extractFile(root, name, reader)
		default:
			return fmt.Errorf("links and special files cannot be published: %q", header.Name)
		}
		if err != nil {
			return err
		}
	}
	return errors.New("the build produced too many files")
}

// isHiddenPath reports whether any part of a path starts with a dot, so files
// such as .git or .env are never published. .well-known is the exception.
func isHiddenPath(name string) bool {
	for _, part := range strings.Split(name, string(filepath.Separator)) {
		if strings.HasPrefix(part, ".") && part != "." && part != ".well-known" {
			return true
		}
	}
	return false
}

func extractFile(root *os.Root, name string, content io.Reader) error {
	if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(file, content)
	return errors.Join(copyErr, file.Close())
}

// swapSiteRoot replaces siteRoot with staging and puts the old files back if
// that fails. recoverSiteRoot covers a crash between the two renames.
func swapSiteRoot(staging string, siteRoot string) error {
	previous := hiddenSibling(siteRoot, "previous")
	if err := os.RemoveAll(previous); err != nil {
		return err
	}
	if err := os.Rename(siteRoot, previous); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Rename(staging, siteRoot); err != nil {
		return errors.Join(err, recoverSiteRoot(siteRoot))
	}
	return nil
}

// recoverSiteRoot restores the previous files if siteRoot is missing.
func recoverSiteRoot(siteRoot string) error {
	if _, err := os.Lstat(siteRoot); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	err := os.Rename(hiddenSibling(siteRoot, "previous"), siteRoot)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
