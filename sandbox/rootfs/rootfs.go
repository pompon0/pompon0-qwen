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

	"github.com/pompon0/pompon0-qwen/crun"
	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/ns"
	"github.com/pompon0/pompon0-qwen/utils/tcp"
)

//go:embed all:data
var templates embed.FS

// Params supplies values for the embedded templates.
type Params struct {
	Home      utils.AbsPath // Home path rendered in /etc/passwd.
	User      ns.User
	Username  ns.Username
	Hosts     map[tcp.Host][]netip.Addr
	PublicDNS []netip.Addr // Public fallback nameservers, in resolver order.
}

// Generate describes the rootfs and its static bind mounts.
// It collects directories and symlinks from .empty and .symlink markers
// and renders .tmpl files into inline files with the suffix removed.
func (p Params) Generate() (map[utils.AbsPath]crun.Mount, error) {
	if err := p.Username.Verify(); err != nil {
		return nil, err
	}
	data, err := fs.Sub(templates, "data")
	if err != nil {
		return nil, fmt.Errorf("Sub(data): %w", err)
	}
	mounts := make(map[utils.AbsPath]crun.Mount)
	add := func(target utils.AbsPath, mount crun.Mount) error {
		if _, exists := mounts[target]; exists {
			return fmt.Errorf("duplicate mount destination %q", target)
		}
		mounts[target] = mount
		return nil
	}
	err = fs.WalkDir(data, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("WalkDir(%s): %w", name, err)
		}
		if name == "." {
			return nil
		}
		if entry.IsDir() {
			return add(utils.AbsPath("/"+name), crun.Mount{})
		}
		extension := path.Ext(name)
		target := utils.AbsPath("/" + strings.TrimSuffix(name, extension))
		if extension == ".empty" {
			return add(target, crun.Mount{})
		}
		source, err := fs.ReadFile(data, name)
		if err != nil {
			return fmt.Errorf("ReadFile(%s): %w", name, err)
		}
		switch extension {
		case ".read", ".write":
			// Optional markers share host CA trust material and devices when present.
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
			return add(target, crun.Mount{Host: utils.Some(target), Writable: extension == ".write"})
		case ".symlink":
			linkTarget := utils.AbsPath(strings.TrimSpace(string(source)))
			return add(target, crun.Mount{Symlink: utils.Some(linkTarget)})
		}
		tmpl, err := template.New(name).Parse(string(source))
		if err != nil {
			return fmt.Errorf("Parse(%s): %w", name, err)
		}
		var content bytes.Buffer
		if err := tmpl.Execute(&content, p); err != nil {
			return fmt.Errorf("Execute(%s): %w", name, err)
		}
		return add(utils.AbsPath("/"+strings.TrimSuffix(name, ".tmpl")), crun.Mount{File: utils.Some(content.Bytes())})
	})
	if err != nil {
		return nil, err
	}
	return mounts, nil
}
