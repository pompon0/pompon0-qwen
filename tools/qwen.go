package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// QwenInstallPath is the sandbox path for the read-only Qwen installation.
const QwenInstallPath = "/opt/qwen-code"
const qwenEntryPoint = "node_modules/.bin/qwen"
const qwenPackage = "@qwen-code/qwen-code"

// QwenVersion selects a published npm version or dist-tag, never another package
// or a local/Git dependency. npm handles resolving tags and caching installations.
type QwenVersion string

var qwenVersionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)
var qwenReleasePattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-[A-Za-z0-9.-]+)?(?:\+[A-Za-z0-9.-]+)?$`)

func (v *QwenVersion) Set(value string) error {
	if !qwenVersionPattern.MatchString(value) {
		return fmt.Errorf("invalid Qwen version %q: use an npm version or dist-tag", value)
	}
	*v = QwenVersion(value)
	return nil
}

func (v QwenVersion) String() string {
	if v == "" {
		return "latest"
	}
	return string(v)
}

func (QwenVersion) Type() string { return "version" }

// NPMCache returns the host npm cache as configured outside the workspace.
func (t Tools) NPMCache(ctx context.Context, directory string) (string, error) {
	cmd := exec.CommandContext(ctx, t.NPM, "config", "get", "cache", "--global=false", "--prefix", directory)
	cmd.Dir = directory
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("npm config get(cache): %w", err)
	}
	cache := strings.TrimSpace(string(output))
	if !filepath.IsAbs(cache) {
		return "", fmt.Errorf("npm cache path %q must be absolute", cache)
	}
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return "", fmt.Errorf("MkdirAll(host npm cache): %w", err)
	}
	resolved, err := filepath.EvalSymlinks(cache)
	if err != nil {
		return "", fmt.Errorf("EvalSymlinks(host npm cache): %w", err)
	}
	return resolved, nil
}

// PrepareQwen returns the selected installation in the host npm exec cache.
func (t Tools) PrepareQwen(ctx context.Context, version QwenVersion, directory, cache string) (string, error) {
	release := version.String()
	if !qwenVersionPattern.MatchString(release) {
		return "", fmt.Errorf("invalid Qwen version %q: use an npm version or dist-tag", release)
	}
	if !qwenReleasePattern.MatchString(release) {
		var err error
		release, err = t.resolveQwenRelease(ctx, version, directory, cache)
		if err != nil {
			return "", err
		}
	}

	// Ask npm which executable it installed without running Qwen on the host.
	// The empty per-run prefix keeps npm from selecting a project dependency.
	cmd := exec.CommandContext(ctx, t.NPM, "exec", "--cache", cache, "--prefix", directory,
		"--global=false", "--ignore-scripts", "--yes", "--prefer-offline",
		"--package", qwenPackage+"@"+release, "--call", "command -v qwen")
	cmd.Dir = directory
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("npm exec(prepare Qwen %s): %w\n%s", release, err, strings.TrimSpace(diagnostics.String()))
	}
	return qwenInstallationFromEntryPoint(cache, strings.TrimSpace(string(output)))
}

// qwenInstallationFromEntryPoint identifies the single npm exec installation to mount.
func qwenInstallationFromEntryPoint(cache, entryPoint string) (string, error) {
	installation := filepath.Dir(filepath.Dir(filepath.Dir(entryPoint)))
	if filepath.Dir(installation) != filepath.Join(cache, "_npx") ||
		filepath.Join(installation, qwenEntryPoint) != entryPoint {
		return "", fmt.Errorf("npm exec returned an unexpected Qwen entry point %q", entryPoint)
	}

	resolved, err := filepath.EvalSymlinks(installation)
	if err != nil {
		return "", fmt.Errorf("EvalSymlinks(Qwen installation): %w", err)
	}
	if resolved != installation {
		return "", fmt.Errorf("npm exec installation %s must not be a symlink", installation)
	}
	root, err := os.OpenRoot(installation)
	if err != nil {
		return "", fmt.Errorf("OpenRoot(Qwen installation): %w", err)
	}
	defer root.Close()
	if info, err := root.Stat(qwenEntryPoint); err != nil {
		return "", fmt.Errorf("Stat(Qwen entry point): %w", err)
	} else if !info.Mode().IsRegular() {
		return "", fmt.Errorf("Qwen entry point must be a regular file")
	}
	return installation, nil
}

// resolveQwenRelease looks up the current release for an npm tag or version range.
func (t Tools) resolveQwenRelease(ctx context.Context, version QwenVersion, directory, cache string) (string, error) {
	cmd := exec.CommandContext(ctx, t.NPM, "view", "--prefix", directory, "--cache", cache,
		"--json", "--prefer-online", "--", qwenPackage+"@"+version.String(), "version")
	cmd.Dir = directory
	var diagnostics bytes.Buffer
	cmd.Stderr = &diagnostics
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("npm view(Qwen %s): %w\n%s", version, err, strings.TrimSpace(diagnostics.String()))
	}
	var release string
	if err := json.Unmarshal(output, &release); err != nil {
		var releases []string
		if err := json.Unmarshal(output, &releases); err != nil {
			return "", fmt.Errorf("decode npm version for Qwen %s: %w", version, err)
		}
		// npm returns matching releases in version order for a range.
		if len(releases) != 0 {
			release = releases[len(releases)-1]
		}
	}
	if !qwenReleasePattern.MatchString(release) {
		return "", fmt.Errorf("npm returned no valid Qwen release for %q", version)
	}
	return release, nil
}

// QwenCommand invokes the installed CLI directly and forwards its arguments.
func (t Tools) QwenCommand(arguments []string) []string {
	return append([]string{t.Node, QwenInstallPath + "/" + qwenEntryPoint}, arguments...)
}
