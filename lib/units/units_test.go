package units

import "testing"

func TestBytes(t *testing.T) {
	cases := []struct {
		n    int64
		want string
	}{
		{0, "-"},
		{-1, "-"},
		{1, "1Mi"},         // a partial MiB rounds up
		{1<<20 - 1, "1Mi"}, // still a partial MiB
		{1 << 20, "1Mi"},   // exactly one
		{1<<20 + 1, "2Mi"}, // just over, rounds up
		{3 << 20, "3Mi"},
		{1<<30 - 1, "1024Mi"}, // the last MiB below the GiB cut-off
		{1 << 30, "1.0Gi"},
		{3 * (1 << 30) / 2, "1.5Gi"}, // one decimal
		{10 << 30, "10.0Gi"},
	}
	for _, c := range cases {
		if got := Bytes(c.n); got != c.want {
			t.Errorf("Bytes(%d) = %q, want %q", c.n, got, c.want)
		}
	}
}
