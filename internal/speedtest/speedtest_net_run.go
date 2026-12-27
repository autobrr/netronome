// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package speedtest

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"
)

const (
	speedtestNetRunLimit = 5 * time.Minute
	discoveryTimeout     = serverCatalogueFetchTimeout
)

var (
	errRunCancelled = failuref("the test was cancelled")
	errRunDeadline  = failuref("the test reached its overall time limit")
)

func runError(run context.Context, phaseErr error) error {
	deadline, limited := run.Deadline()
	switch err := run.Err(); {
	case errors.Is(err, context.DeadlineExceeded), err == nil && limited && !time.Now().Before(deadline):
		return errRunDeadline
	case err != nil:
		return errRunCancelled
	default:
		return phaseErr
	}
}

func phaseError(phase context.Context, timeout time.Duration, err error) error {
	if phase.Err() != nil {
		return failuref("timed out after %s", timeout)
	}
	return err
}

func captureUntilDone(phase context.Context, timeout time.Duration, capture func() error) error {
	captured := make(chan error, 1)
	go func() { captured <- capture() }()
	var err error
	select {
	case err = <-captured:
	case <-phase.Done():
	}
	return phaseError(phase, timeout, err)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type releasingBody struct {
	io.ReadCloser

	release func()
}

func (b releasingBody) Close() error {
	defer b.release()
	return b.ReadCloser.Close()
}

func cancelRequestsWith(phase context.Context, next http.RoundTripper) http.RoundTripper {
	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if err := phase.Err(); err != nil {
			return nil, err
		}
		ctx, cancel := context.WithCancel(req.Context())
		stop := context.AfterFunc(phase, cancel)
		release := func() {
			stop()
			cancel()
		}
		resp, err := next.RoundTrip(req.WithContext(ctx))
		if err != nil {
			release()
			return nil, err
		}
		resp.Body = releasingBody{ReadCloser: resp.Body, release: release}
		return resp, nil
	})
}
