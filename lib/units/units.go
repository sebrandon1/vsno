// Package units renders the sizes and quantities the commands show. It is a
// leaf: it imports nothing from vsno, so every command and library can use it
// without a dependency in the other direction.
package units

import "fmt"

// Bytes renders a size in GiB or MiB: one decimal of a GiB once it reaches
// one, whole MiB rounded up below that (a partial MiB still takes the space),
// and "-" when there is nothing to show.
func Bytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1fGi", float64(n)/(1<<30))
	case n > 0:
		return fmt.Sprintf("%dMi", (n+(1<<20)-1)>>20)
	}
	return "-"
}
