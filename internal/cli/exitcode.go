package cli

import (
	"database/sql"
	"errors"
	"strings"

	"github.com/anonymous-corgi/sidera/internal/backup"
	"github.com/anonymous-corgi/sidera/internal/config"
	"github.com/anonymous-corgi/sidera/internal/index"
)

const (
	ExitOK       = 0
	ExitInternal = 1
	ExitUsage    = 2
	ExitNotFound = 3
	ExitTempFail = 75
)

func ExitCodeForError(err error) int {
	switch {
	case err == nil:
		return ExitOK
	case errors.Is(err, index.ErrAborted):
		return ExitTempFail
	case errors.Is(err, index.ErrNotFound), errors.Is(err, backup.ErrNotFound), errors.Is(err, sql.ErrNoRows):
		return ExitNotFound
	case errors.Is(err, config.ErrInvalidConfig), errors.Is(err, index.ErrInvalidInput), errors.Is(err, backup.ErrInvalidInput):
		return ExitUsage
	}
	msg := strings.ToLower(err.Error())
	for _, needle := range []string{"unknown flag:", "unknown shorthand flag:", "unknown command", "accepts ", "requires at least", "required flag", "flag needs an argument", "invalid argument", "is required"} {
		if strings.Contains(msg, needle) {
			return ExitUsage
		}
	}
	return ExitInternal
}
