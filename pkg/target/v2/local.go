package targetv2

import "context"

type localRootKey struct{}

// WithRoot sets the base directory for a local target to resolve relative sources.
// The directory is local to this process and is never serialized.
func WithRoot(ctx context.Context, root string) context.Context {
	if root == "" {
		return ctx
	}
	return context.WithValue(ctx, localRootKey{}, root)
}

// LocalRoot returns the configured base directory, or the empty string.
func LocalRoot(ctx context.Context) string {
	root, _ := ctx.Value(localRootKey{}).(string)
	return root
}
