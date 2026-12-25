// Package rootfs renders the sandbox's embedded filesystem templates.
package rootfs

import (
	"bytes"
	"embed"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path"
	"strings"
	"text/template"

	"github.com/pompon0/pompon0-qwen/tools"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/tcp"
)

//go:embed all:data
var templates embed.FS

// Params supplies the destination root and values for the embedded templates.
type Params struct {
	Root  utils.AbsPath
	Home  utils.AbsPath
	UID   uint32
	GID   uint32
	Hosts map[tcp.Host][]netip.Addr
}

// Generate assembles a rootfs skeleton and returns its static bind mounts.
// It creates empty directories and symlinks from .empty and .symlink markers
// and renders .tmpl files under Root with the suffix removed.
// crun overlays writable tmpfs mounts on /tmp and /run.
func (p Params) Generate() (map[utils.AbsPath]tools.Mount, error) {
	// Executables and libraries come from read-only host mounts. Writes to the
	// project, cache, and shared Qwen state persist.
	if _, err := p.Root.Join(p.Home.String()).MkdirAll(0o700); err != nil {
		return nil, fmt.Errorf("MkdirAll(%s): %w", p.Home, err)
	}
	data, err := fs.Sub(templates, "data")
	if err != nil {
		return nil, fmt.Errorf("Sub(data): %w", err)
	}
	mounts := make(map[utils.AbsPath]tools.Mount)
	err = fs.WalkDir(data, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("WalkDir(%s): %w", name, err)
		}
		if entry.IsDir() {
			destination := p.Root.Join(name)
			if _, err := destination.MkdirAll(0o700); err != nil {
				return fmt.Errorf("MkdirAll(%s): %w", destination, err)
			}
			return nil
		}
		extension := path.Ext(name)
		if extension == ".empty" {
			directory := p.Root.Join(strings.TrimSuffix(name, extension))
			if _, err := directory.MkdirAll(0o700); err != nil {
				return fmt.Errorf("MkdirAll(%s): %w", directory, err)
			}
			return nil
		}
		source, err := fs.ReadFile(data, name)
		if err != nil {
			return fmt.Errorf("ReadFile(%s): %w", name, err)
		}
		switch extension {
		case ".read", ".write":
			target := utils.AbsPath("/" + strings.TrimSuffix(name, extension))
			// Optional markers share the host CA trust material when present.
			// The other /etc inputs are generated to avoid exposing host configuration.
			switch strings.TrimSpace(string(source)) {
			case "optional":
				if _, err := os.Stat(target.String()); os.IsNotExist(err) {
					return nil
				} else if err != nil {
					return fmt.Errorf("Stat(%s): %w", target, err)
				}
			case "":
			default:
				return fmt.Errorf("invalid mount marker %q", name)
			}
			if _, exists := mounts[target]; exists {
				return fmt.Errorf("duplicate mount destination %q", target)
			}
			mounts[target] = tools.Mount{Host: target, Writable: extension == ".write"}
			return nil
		case ".symlink":
			link := p.Root.Join(strings.TrimSuffix(name, extension))
			if err := os.Symlink(strings.TrimSpace(string(source)), link.String()); err != nil {
				return fmt.Errorf("Symlink(%s): %w", link, err)
			}
			return nil
		}
		tmpl, err := template.New(name).Parse(string(source))
		if err != nil {
			return fmt.Errorf("Parse(%s): %w", name, err)
		}
		var content bytes.Buffer
		if err := tmpl.Execute(&content, p); err != nil {
			return fmt.Errorf("Execute(%s): %w", name, err)
		}
		destination := p.Root.Join(strings.TrimSuffix(name, ".tmpl"))
		if err := os.WriteFile(destination.String(), content.Bytes(), 0o600); err != nil {
			return fmt.Errorf("WriteFile(%s): %w", destination, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return mounts, nil
}
