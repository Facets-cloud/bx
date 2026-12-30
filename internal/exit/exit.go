// Package exit defines bx's exit codes and an error type that carries one.
package exit

import (
	"errors"
	"fmt"
)

// Exit codes, as documented in `bx --help`.
const (
	OK         = 0
	User       = 1 // bad reference, missing tab, unknown profile
	Validation = 2 // bad flags or arguments
	Upstream   = 3 // the browser failed or is not reachable
	Permission = 4 // Full Disk Access missing or Allow refused
)

// Retry values say whether a command that failed can run again as it is.
const (
	// RetrySafe: nothing reached the page, or the command only reads or
	// sets something to a value, so running it twice ends the same way.
	RetrySafe = "safe"
	// RetryCheck: the command may have acted on the page before it failed,
	// such as clicked or typed. Running it again could do it twice: look at
	// the page first.
	RetryCheck = "check"
)

// Error is an error with an exit code.
type Error struct {
	Code int
	Msg  string
	// Retry is RetrySafe, RetryCheck or "" when not known.
	Retry string
}

func (e *Error) Error() string { return e.Msg }

// New returns an *Error with a formatted message.
func New(code int, format string, a ...any) *Error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, a...)}
}

// CodeOf returns the exit code carried by err, or Upstream for an error
// that carries none.
func CodeOf(err error) int {
	if err == nil {
		return OK
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return Upstream
}

// RetryOf returns whether the command that failed with err can run again
// as it is, or "" when that is not known. A validation error sent nothing.
func RetryOf(err error) string {
	var e *Error
	if !errors.As(err, &e) {
		return ""
	}
	if e.Retry == "" && e.Code == Validation {
		return RetrySafe
	}
	return e.Retry
}
