// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package speedtest

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
)

type measurementError struct {
	summary string
	cause   error
}

func (f *measurementError) Error() string {
	if f.cause == nil {
		return f.summary
	}
	return fmt.Sprintf("%s: %v", f.summary, f.cause)
}

func (f *measurementError) Unwrap() error {
	return f.cause
}

func failuref(format string, args ...any) error {
	return &measurementError{summary: fmt.Sprintf(format, args...)}
}

type httpStatusError struct {
	code   int
	status string
}

func (e *httpStatusError) Error() string {
	return "HTTP " + e.status
}

// alertReason describes err for notification channels. It never returns text that a
// remote server, a proxy, a resolver or the database wrote. The log has the full error.
func alertReason(err error) string {
	if failure, ok := errors.AsType[*measurementError](err); ok {
		if failure.cause == nil {
			return failure.summary
		}
		return failure.summary + ": " + alertReason(failure.cause)
	}
	if response, ok := errors.AsType[*httpStatusError](err); ok {
		return strings.TrimSpace(fmt.Sprintf("HTTP %d %s", response.code, http.StatusText(response.code)))
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return "server name lookup failed"
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return "TLS certificate check failed"
	}
	if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
		return "connection timed out"
	}
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection reset"
	case errors.Is(err, syscall.ENETUNREACH), errors.Is(err, syscall.EHOSTUNREACH):
		return "network is unreachable"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "server closed the connection"
	default:
		return "see the Netronome log"
	}
}
