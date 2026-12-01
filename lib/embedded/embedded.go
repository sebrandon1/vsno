// Package embedded reads the scripts compiled into the binary. Each package
// embeds its own files; this is the one way they read them.
package embedded

import "io/fs"

// Read returns the named asset. A missing asset is a build mistake, not a
// runtime condition — it was embedded at compile time — so Read panics.
func Read(fsys fs.FS, name string) string {
	b, err := fs.ReadFile(fsys, name)
	if err != nil {
		panic(err)
	}
	return string(b)
}
