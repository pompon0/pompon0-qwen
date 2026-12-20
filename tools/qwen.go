package tools

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// QwenInstallPath is where the prepared package is mounted in the sandbox.
const QwenInstallPath = "/opt/qwen-code"

const qwenEntryPoint = "node_modules/.bin/qwen"

// QwenVersion selects a published npm version or dist-tag, never another package
// or a local/Git dependency. npm handles resolving tags and caching installations.
type QwenVersion string

var qwenVersionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)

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

// PrepareQwen installs the selected package into a private directory before the sandbox starts.
func (t Tools) PrepareQwen(ctx context.Context, version QwenVersion, directory, cache string) error {
	if err := os.Mkdir(directory, 0o700); err != nil {
		return fmt.Errorf("Mkdir(Qwen installation): %w", err)
	}
	// Fetch from outside the project and skip package lifecycle scripts on the host.
	cmd := exec.CommandContext(ctx, t.NPM, "install", "--prefix", directory, "--cache", cache,
		"--global=false", "--bin-links", "--ignore-scripts", "--no-audit", "--no-fund", "--no-save",
		"--prefer-online", "--", "@qwen-code/qwen-code@"+version.String())
	cmd.Dir = directory
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("npm install(Qwen %s): %w\n%s", version, err, strings.TrimSpace(string(output)))
	}
	if _, err := os.Stat(filepath.Join(directory, qwenEntryPoint)); err != nil {
		return fmt.Errorf("Stat(Qwen entry point): %w", err)
	}
	return nil
}

// QwenCommand invokes the installed CLI directly and forwards its arguments.
func (t Tools) QwenCommand(arguments []string) []string {
	return append([]string{t.Node, QwenInstallPath + "/" + qwenEntryPoint}, arguments...)
}
