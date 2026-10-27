// Package berthsdk exposes the SDK sources used in generated worker bundles.
package berthsdk

import (
	"embed"
	"io/fs"
)

//go:embed src/*.ts src/documents/*.ts
var sources embed.FS

// SourceFiles returns a fresh map so callers can assemble isolated bundles.
func SourceFiles() map[string]string {
	files := make(map[string]string)
	_ = fs.WalkDir(sources, "src", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			data, readErr := sources.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			files[path] = string(data)
		}
		return nil
	})
	return files
}
