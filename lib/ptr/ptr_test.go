package ptr

import "testing"

func TestOf(t *testing.T) {
	n := Of(int32(7))
	if n == nil || *n != 7 {
		t.Fatalf("Of(int32(7)) = %v, want 7", n)
	}
	s := Of("x")
	if s == nil || *s != "x" {
		t.Fatalf("Of(\"x\") = %v, want x", s)
	}
}
