package cli

import (
	"database/sql"
	"errors"
	"strings"

	"github.com/anonymous-corgi/sidera/internal/engine"
	"github.com/anonymous-corgi/sidera/pkg/memory"
)

// Distinct CLI exit codes (#132) so scripts and Guardian sessions can
// branch reliably without brittle stderr regex matching.
const (
	ExitOK        = 0
	ExitInternal  = 1
	ExitUsage     = 2
	ExitNotFound  = 3
	ExitForbidden = 4
	ExitConflict  = 5
)

// ExitCodeForError maps an error returned by the CLI command tree to a
// deterministic semantic exit code.
func ExitCodeForError(err error) int {
	if err == nil {
		return ExitOK
	}
	if errors.Is(err, memory.ErrForbidden) {
		return ExitForbidden
	}
	if errors.Is(err, memory.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
		return ExitNotFound
	}
	if errors.Is(err, memory.ErrConflict) || errors.Is(err, engine.ErrNeedsRebase) || errors.Is(err, engine.ErrSnapshotMirrorExists) {
		return ExitConflict
	}
	if errors.Is(err, memory.ErrInvalidInput) {
		return ExitUsage
	}
	// Cobra flag/arg/command validation errors map to ExitUsage (2).
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{
		"unknown flag:",
		"unknown shorthand flag:",
		"unknown command",
		"accepts ",
		"requires at least",
		"required flag",
		"flag needs an argument",
		"invalid argument",
		"is required",
		"specify at most one",
		"specify exactly one",
		"only valid with",
	} {
		if strings.Contains(msg, needle) {
			return ExitUsage
		}
	}
	return ExitInternal
}
