package registration

import (
	"crypto/sha256"
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Include __init__.py files as well as normal module files. The binary owns
// this source; it never imports or executes files in the original project.
//
//go:embed all:python
var source embed.FS

func Prepare(data string) (string, error) {
	hash := sha256.New()
	err := fs.WalkDir(source, "python", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := source.ReadFile(path)
		if err == nil {
			_, _ = hash.Write([]byte(path))
			_, _ = hash.Write(content)
		}
		return err
	})
	if err != nil {
		return "", err
	}
	root, err := filepath.Abs(filepath.Join(data, "runtime", fmt.Sprintf("registration-%x", hash.Sum(nil)[:8])))
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(root, ".ready")); err == nil {
		return root, nil
	}
	err = fs.WalkDir(source, "python", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		target := filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(path, "python/")))
		if path == "python" {
			target = root
		}
		if entry.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		content, err := source.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, content, 0600)
	})
	if err == nil {
		err = os.WriteFile(filepath.Join(root, ".ready"), nil, 0600)
	}
	return root, err
}
