// Package ptr makes pointers to values, for the Kubernetes APIs that take
// them. It is a leaf so every package can use it.
package ptr

// Of returns a pointer to v.
func Of[T any](v T) *T { return &v }
