package port

import "context"

// Replay is the durable identity returned for one idempotent command. A row is
// claimed and completed in the same transaction for local database commands.
type Replay struct {
	Owner, Operation, Key, Fingerprint, Result string
}

// ReplayRepository stores per-principal command identities. A matching
// unfinished claim is ambiguous and must never be treated as permission to
// run a side effect again.
type ReplayRepository interface {
	Claim(context.Context, Replay) (existing Replay, claimed bool, err error)
	Complete(context.Context, Replay, string) error
	Discard(context.Context, Replay) error
}
