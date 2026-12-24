// Package filegen renders the sandbox's embedded filesystem templates.
package filegen

import (
	"bytes"
	"embed"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"text/template"

	"github.com/pompon0/pompon0-qwen/utils"
	"github.com/pompon0/pompon0-qwen/utils/tcp"
)

//go:embed data
var templates embed.FS

// Params supplies the destination root and values for the embedded templates.
type Params struct {
	Root  utils.AbsPath
	Home  utils.AbsPath
	UID   int
	GID   int
	Hosts map[tcp.Host][]netip.Addr
}

// Generate renders each template to the same relative path under Root.
func (p Params) Generate() error {
	data, err := fs.Sub(templates, "data")
	if err != nil {
		return fmt.Errorf("Sub(data): %w", err)
	}
	return fs.WalkDir(data, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("WalkDir(%s): %w", path, err)
		}
		destination := p.Root.Join(path)
		if entry.IsDir() {
			if _, err := destination.MkdirAll(0o700); err != nil {
				return fmt.Errorf("MkdirAll(%s): %w", destination, err)
			}
			return nil
		}
		source, err := fs.ReadFile(data, path)
		if err != nil {
			return fmt.Errorf("ReadFile(%s): %w", path, err)
		}
		tmpl, err := template.New(path).Parse(string(source))
		if err != nil {
			return fmt.Errorf("Parse(%s): %w", path, err)
		}
		var content bytes.Buffer
		if err := tmpl.Execute(&content, p); err != nil {
			return fmt.Errorf("Execute(%s): %w", path, err)
		}
		if err := os.WriteFile(destination.String(), content.Bytes(), 0o600); err != nil {
			return fmt.Errorf("WriteFile(%s): %w", destination, err)
		}
		return nil
	})
}
