package mteam

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

const (
	CodeAuth     = "auth"
	CodeBusiness = "business"
	CodeProtocol = "protocol"
	CodeNetwork  = "network"
	CodeTimeout  = "timeout"
)

// ValidationError is a local rejection before any request is sent.
type ValidationError struct {
	Message string
}

func (e ValidationError) Error() string { return e.Message }

// NotFoundError means search succeeded but returned no candidates. It is an
// answer, not a failure: callers fall back to JavDB magnets without treating
// it as an M-Team fault.
type NotFoundError struct {
	Number string
}

func (e NotFoundError) Error() string {
	return "M-Team 上搜不到 " + e.Number + " 的种子"
}

// Error is a classified M-Team failure. Detail never contains the API key.
type Error struct {
	Code   string
	Op     string
	Detail string
	Err    error
}

func (e *Error) Error() string {
	if e.Detail != "" {
		return e.Detail
	}
	if e.Err != nil {
		return fmt.Sprintf("m-team %s: %v", e.Op, e.Err)
	}
	return "m-team " + e.Op
}

func (e *Error) Unwrap() error { return e.Err }

// Classify returns a stable classification code for an M-Team error.
func Classify(err error) string {
	var invalid ValidationError
	if errors.As(err, &invalid) {
		return CodeBusiness
	}
	var notFound NotFoundError
	if errors.As(err, &notFound) {
		return CodeBusiness
	}
	var mteamErr *Error
	if errors.As(err, &mteamErr) {
		return mteamErr.Code
	}
	return CodeNetwork
}

// IsPermanent reports whether retrying the same call cannot succeed.
func IsPermanent(err error) bool {
	switch Classify(err) {
	case CodeAuth, CodeProtocol:
		return true
	default:
		return false
	}
}

// IsNotFound reports whether M-Team simply has no candidate for this number.
func IsNotFound(err error) bool {
	var notFound NotFoundError
	return errors.As(err, &notFound)
}

func authError(op, detail string, err error) error {
	return &Error{Code: CodeAuth, Op: op, Detail: detail, Err: err}
}

func protocolError(op, detail string, err error) error {
	return &Error{Code: CodeProtocol, Op: op, Detail: detail, Err: err}
}

func networkError(op, detail string, err error) error {
	return &Error{Code: CodeNetwork, Op: op, Detail: detail, Err: err}
}

func transportError(op string, ctxErr error, err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctxErr, context.DeadlineExceeded) || isTimeout(err) {
		return &Error{Code: CodeTimeout, Op: op, Detail: op + " 超时: " + err.Error(), Err: err}
	}
	return &Error{Code: CodeNetwork, Op: op, Detail: "连不上 M-Team（" + op + "）: " + err.Error(), Err: err}
}

func isTimeout(err error) bool {
	var timeout interface{ Timeout() bool }
	return errors.As(err, &timeout) && timeout.Timeout()
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
