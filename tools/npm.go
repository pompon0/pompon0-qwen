package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/pompon0/pompon0-qwen/utils"
)

const npmBinDirectory = "node_modules/.bin"

// NPMPackage identifies a package, its executable, and the requested version.
type NPMPackage struct {
	Name    string
	Bin     string
	Version NPMVersion
}

// NPMInstallation locates a cached npm package installation and its executable.
type NPMInstallation struct {
	Directory  utils.AbsPath
	EntryPoint string // Relative to Directory.
}

// NPMVersion selects a published version or dist-tag of the requested registry package.
type NPMVersion string

var npmVersionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)
var npmReleasePattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-[A-Za-z0-9.-]+)?(?:\+[A-Za-z0-9.-]+)?$`)

func (v *NPMVersion) Set(value string) error {
	if !npmVersionPattern.MatchString(value) {
		return fmt.Errorf("invalid npm version %q: use an npm version or dist-tag", value)
	}
	*v = NPMVersion(value)
	return nil
}

func (v NPMVersion) String() string {
	if v == "" {
		return "latest"
	}
	return string(v)
}

func (NPMVersion) Type() string { return "version" }

// npmCache returns the resolved cache path npm uses for the temporary prefix.
func (t Tools) npmCache(ctx context.Context, directory utils.AbsPath) (utils.AbsPath, error) {
	cmd := exec.CommandContext(ctx, t.NPM.String(), "config", "get", "cache", "--global=false", "--prefix", directory.String())
	cmd.Dir = directory.String()
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("npm config get(cache): %w", err)
	}
	cache, err := utils.ResolveAbsPath(strings.TrimSuffix(string(output), "\n"))
	if err != nil {
		return "", fmt.Errorf("ResolveAbsPath(npm cache): %w", err)
	}
	return cache, nil
}

// InstallNPMPackage installs the requested package in the host npm exec cache.
func (t Tools) InstallNPMPackage(ctx context.Context, pkg NPMPackage) (installation NPMInstallation, err error) {
	release := pkg.Version.String()
	if !npmVersionPattern.MatchString(release) {
		return NPMInstallation{}, fmt.Errorf("invalid version %q for %s: use an npm version or dist-tag", release, pkg.Name)
	}
	// Use an empty working directory and prefix so npm exec skips the workspace's
	// dependencies and prepares the requested package in the host npm cache.
	path, err := os.MkdirTemp("/tmp", "code-box-npm-")
	if err != nil {
		return NPMInstallation{}, fmt.Errorf("MkdirTemp(npm working directory): %w", err)
	}
	defer func() {
		if cleanupErr := os.RemoveAll(path); cleanupErr != nil {
			installation = NPMInstallation{}
			err = errors.Join(err, fmt.Errorf("RemoveAll(npm working directory): %w", cleanupErr))
		}
	}()
	directory, err := utils.ResolveAbsPath(path)
	if err != nil {
		return NPMInstallation{}, fmt.Errorf("ResolveAbsPath(npm working directory): %w", err)
	}
	if !npmReleasePattern.MatchString(release) {
		release, err = t.resolveNPMRelease(ctx, pkg, directory)
		if err != nil {
			return NPMInstallation{}, err
		}
	}

	// Ask npm which executable it installed without running the package on the host.
	lookup := "command -v -- '" + strings.ReplaceAll(pkg.Bin, "'", `'\''`) + "'"
	spec := pkg.Name + "@" + release
	var diagnostics bytes.Buffer
	runNPMExec := func(extraArgs ...string) ([]byte, error) {
		args := []string{"exec", "--prefix", directory.String(), "--global=false", "--ignore-scripts", "--yes",
			"--package", spec, "--call", lookup}
		cmd := exec.CommandContext(ctx, t.NPM.String(), append(args, extraArgs...)...)
		cmd.Dir = directory.String()
		diagnostics.Reset()
		cmd.Stderr = &diagnostics
		return cmd.Output()
	}
	output, err := runNPMExec("--offline")
	// Offline npm exec can report ETARGET when the cached metadata predates the release.
	if err != nil && ctx.Err() == nil {
		message := diagnostics.String()
		if strings.Contains(message, "code ENOTCACHED") || strings.Contains(message, "code ETARGET") {
			output, err = runNPMExec()
		}
	}
	if err != nil {
		return NPMInstallation{}, fmt.Errorf("npm exec(%s): %w\n%s", spec, err, strings.TrimSpace(diagnostics.String()))
	}
	cache, err := t.npmCache(ctx, directory)
	if err != nil {
		return NPMInstallation{}, err
	}
	// Keep the npm symlink path so its location in the installation can be checked.
	installation, err = npmInstallationFromEntryPoint(cache, strings.TrimSpace(string(output)), pkg.Bin)
	if err != nil {
		return NPMInstallation{}, err
	}
	if directory.Overlap(installation.Directory) {
		return NPMInstallation{}, fmt.Errorf("npm installation %s is inside the temporary npm directory", installation.Directory)
	}
	return installation, nil
}

// npmInstallationFromEntryPoint identifies the single npm exec installation to mount.
func npmInstallationFromEntryPoint(cache utils.AbsPath, entryPoint, bin string) (NPMInstallation, error) {
	binPath := filepath.Join(npmBinDirectory, bin)
	installationPath, ok := strings.CutSuffix(entryPoint, string(filepath.Separator)+binPath)
	npx := filepath.Dir(installationPath)
	if !ok || !filepath.IsAbs(installationPath) || filepath.Base(npx) != "_npx" || filepath.Join(installationPath, binPath) != entryPoint {
		return NPMInstallation{}, fmt.Errorf("npm exec returned an unexpected entry point %q", entryPoint)
	}

	// npm may report the entry point through a symlink to the configured cache.
	entryCache, err := utils.ResolveAbsPath(filepath.Dir(npx))
	if err != nil {
		return NPMInstallation{}, fmt.Errorf("ResolveAbsPath(npm entry point cache): %w", err)
	}
	if entryCache != cache {
		return NPMInstallation{}, fmt.Errorf("npm entry point %s is outside cache %s", entryPoint, cache)
	}
	installation, err := utils.ResolveAbsPath(installationPath)
	if err != nil {
		return NPMInstallation{}, fmt.Errorf("ResolveAbsPath(npm installation): %w", err)
	}
	if installation != cache.Join("_npx").Join(filepath.Base(installationPath)) {
		return NPMInstallation{}, fmt.Errorf("npm exec installation %s must not be a symlink", installationPath)
	}
	root, err := installation.OpenRoot()
	if err != nil {
		return NPMInstallation{}, fmt.Errorf("OpenRoot(npm installation): %w", err)
	}
	defer root.Close()
	if info, err := root.Stat(binPath); err != nil {
		return NPMInstallation{}, fmt.Errorf("Stat(npm entry point): %w", err)
	} else if !info.Mode().IsRegular() {
		return NPMInstallation{}, fmt.Errorf("npm entry point must be a regular file")
	}
	return NPMInstallation{Directory: installation, EntryPoint: binPath}, nil
}

// resolveNPMRelease looks up the current release for an npm tag or version range.
func (t Tools) resolveNPMRelease(ctx context.Context, pkg NPMPackage, directory utils.AbsPath) (string, error) {
	spec := pkg.Name + "@" + pkg.Version.String()
	cmd := exec.CommandContext(ctx, t.NPM.String(), "view", "--prefix", directory.String(), "--global=false",
		"--json", "--prefer-online", "--", spec, "version")
	cmd.Dir = directory.String()
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("npm view(%s): %w\n%s", spec, err, strings.TrimSpace(diagnostics.String()))
	}
	var release string
	if err := json.Unmarshal(output, &release); err != nil {
		var releases []string
		if err := json.Unmarshal(output, &releases); err != nil {
			return "", fmt.Errorf("decode npm version for %s: %w", spec, err)
		}
		// npm returns matching releases in version order for a range.
		if len(releases) != 0 {
			release = releases[len(releases)-1]
		}
	}
	if !npmReleasePattern.MatchString(release) {
		return "", fmt.Errorf("npm returned no valid release for %q", spec)
	}
	return release, nil
}
