package core

import "fmt"

// Conflict identifies one path that could not be merged automatically.
type Conflict struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Error is the typed error returned by the core layer. HTTP maps Status and
// Code directly; FUSE maps Code to errno values.
type Error struct {
	Status      int
	Code        string
	Message     string
	CurrentETag string
	Conflicts   []Conflict `json:"-"`
}

func (e *Error) Error() string { return e.Message }

func errf(status int, code, format string, args ...any) *Error {
	return &Error{Status: status, Code: code, Message: fmt.Sprintf(format, args...)}
}

func errInvalidPath(format string, args ...any) *Error {
	return errf(400, "invalid_path", format, args...)
}

func errNotFound(format string, args ...any) *Error {
	return errf(404, "not_found", format, args...)
}

func errReadonly(format string, args ...any) *Error {
	return errf(403, "readonly_prefix", format, args...)
}

func errIsDir(format string, args ...any) *Error {
	return errf(400, "is_dir", format, args...)
}

func errNotDir(format string, args ...any) *Error {
	return errf(400, "not_a_dir", format, args...)
}

func errAlreadyExists(format string, args ...any) *Error {
	return errf(409, "already_exists", format, args...)
}

func errConflict(current string) *Error {
	return &Error{
		Status:      409,
		Code:        "precondition_failed",
		Message:     "precondition failed",
		CurrentETag: current,
	}
}

func errStateConflict(current string) *Error {
	return &Error{
		Status:      409,
		Code:        "state_conflict",
		Message:     "agent state changed since it was read",
		CurrentETag: current,
	}
}

func errTooLarge(format string, args ...any) *Error {
	return errf(413, "too_large", format, args...)
}

func errBadRequest(format string, args ...any) *Error {
	return errf(400, "bad_request", format, args...)
}

func errInternal(format string, args ...any) *Error {
	return errf(500, "internal_error", format, args...)
}
