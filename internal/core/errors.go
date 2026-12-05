package core

import (
	"context"
	"errors"
	"net/http"
)

// Actions an error asks of the TV (contract §4).
const (
	ActionNone      = "none"
	ActionLogin     = "login"
	ActionProxy     = "proxy"
	ActionCompanion = "companion"
	ActionRetry     = "retry"
)

// Error is what the API answers when it fails: the envelope's code, message
// and action, and its HTTP status.
type Error struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Action  string `json:"action"`
}

func (e *Error) Error() string { return e.Message }

func errBadRequest(msg string) *Error {
	return &Error{Status: http.StatusBadRequest, Code: "bad_request", Message: msg, Action: ActionNone}
}

func errNotFound(msg string) *Error {
	return &Error{Status: http.StatusNotFound, Code: "not_found", Message: msg, Action: ActionNone}
}

// ErrUnsupported is what a mode answers for what it does not have.
func ErrUnsupported(msg string) *Error {
	return &Error{Status: http.StatusNotImplemented, Code: "unsupported", Message: msg, Action: ActionNone}
}

// ErrNeedLogin asks the TV to sign in to the mode.
func ErrNeedLogin(msg string) *Error {
	return &Error{Status: http.StatusUnauthorized, Code: "need_login", Message: msg, Action: ActionLogin}
}

// ErrNeedProxy asks the TV for an overseas proxy.
func ErrNeedProxy(msg string) *Error {
	return &Error{Status: http.StatusBadGateway, Code: "need_proxy", Message: msg, Action: ActionProxy}
}

// ErrNeedCompanion says the work needs a paired desktop companion or the
// TV's own WebView, and neither is there.
func ErrNeedCompanion(msg string) *Error {
	return &Error{Status: http.StatusServiceUnavailable, Code: "need_companion", Message: msg, Action: ActionCompanion}
}

// ErrUpstream wraps a site's failure: worth a retry.
func ErrUpstream(err error) *Error {
	return &Error{Status: http.StatusBadGateway, Code: "upstream", Message: err.Error(), Action: ActionRetry}
}

// asError turns any error into the envelope: an *Error as it is, a timeout
// as a retry, anything else as an upstream failure.
func asError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &Error{Status: http.StatusGatewayTimeout, Code: "timeout", Message: "请求超时", Action: ActionRetry}
	}
	return ErrUpstream(err)
}
