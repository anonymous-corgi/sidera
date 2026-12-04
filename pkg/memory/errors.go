package memory

import "errors"

// Typed sentinel errors mapped deterministically to HTTP status codes (#88)
// and CLI exit codes (#132) without fragile error-message string matching.
var (
	// ErrInvalidInput indicates malformed flags, invalid arguments, or schema validation failure (HTTP 400, CLI exit 2).
	ErrInvalidInput = errors.New("invalid input")
	// ErrNotFound indicates a requested entity (memory, proposal, root, source, target, snapshot) does not exist (HTTP 404, CLI exit 3).
	ErrNotFound = errors.New("not found")
	// ErrForbidden indicates a policy, tier, exclusion, or actor authorization refusal (HTTP 403, CLI exit 4).
	ErrForbidden = errors.New("forbidden")
	// ErrConflict indicates a retryable concurrent modification, CAS/rev/sha mismatch, lock contention, or rebase conflict (HTTP 409, CLI exit 5).
	ErrConflict = errors.New("conflict")
)
