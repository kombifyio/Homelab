package oidcclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"syscall"
	"time"
)

// Bounded retry for OIDC control-plane fetches (discovery, JWKS, token
// exchange): at most oidcMaxAttempts attempts within a total deadline
// (enforced with a budget context derived from the caller's, so every
// attempt and the waits between them stop at the deadline), full-jitter
// exponential backoff, retrying only transport/timeout errors and 5xx
// answers. A 4xx answer is final and is returned to the caller unchanged,
// and a cancelled context stops immediately. Permanent request errors
// (configuration, cancellation, non-transport client errors) are never
// retried. Writes outside these read-token requests are never replayed
// through this helper.
const (
	oidcMaxAttempts     = 3
	oidcDiscoveryBudget = 15 * time.Second
	oidcExchangeBudget  = 20 * time.Second
)

// doOIDCRequest runs makeRequest (a fresh request per attempt, so a body
// can be replayed) through client under budget. On a retryable 5xx the
// response body is drained and closed before the next attempt; the final
// response, when one was received, is returned for the caller to own.
// Exhaustion always returns a non-nil error. The budget context is
// cancelled on every error path here, and on success it is cancelled by
// the returned body's Close — never while the caller still owns the body.
func doOIDCRequest(ctx context.Context, client *http.Client, budget time.Duration, makeRequest func(context.Context) (*http.Request, error)) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, budget)
	var lastErr error
	for attempt := 0; attempt < oidcMaxAttempts; attempt++ {
		if attempt > 0 {
			if ctx.Err() != nil {
				break
			}
			timer := time.NewTimer(oidcBackoff(attempt))
			select {
			case <-ctx.Done():
				timer.Stop()
				cancel()
				return nil, lastErr
			case <-timer.C:
			}
		}
		req, err := makeRequest(ctx)
		if err != nil {
			cancel()
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil || !retryableTransportError(err) {
				cancel()
				return nil, err
			}
			continue
		}
		if resp.StatusCode >= 500 && attempt < oidcMaxAttempts-1 {
			lastErr = fmt.Errorf("status %d", resp.StatusCode)
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			continue
		}
		resp.Body = &cancelOnCloseBody{ReadCloser: resp.Body, cancel: cancel}
		return resp, nil
	}
	cancel()
	if lastErr == nil {
		lastErr = ctx.Err()
	}
	return nil, lastErr
}

// cancelOnCloseBody releases the budget context when the caller closes
// the response body, so cancellation never fires while the body is owned.
type cancelOnCloseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnCloseBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

// retryableTransportError reports whether err is a transport or timeout
// failure worth another attempt: io.EOF / io.ErrUnexpectedEOF (a peer that
// drops mid-response), a net.Error (including timeouts), a *url.Error
// wrapping one, or a transient syscall errno (connection refused/reset/
// aborted, timed out, broken pipe). Cancellation, configuration and other
// permanent errors are not retryable; the budget context bounds the total
// wait regardless.
func retryableTransportError(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	// http.Client wraps RoundTripper failures in *url.Error, which itself
	// satisfies net.Error; classify by the wrapped cause, not the wrapper.
	for {
		var urlErr *url.Error
		if !errors.As(err, &urlErr) {
			break
		}
		if urlErr.Timeout() {
			return true
		}
		err = urlErr.Err
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	for _, errno := range []error{
		syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.ECONNABORTED,
		syscall.ETIMEDOUT, syscall.EPIPE,
	} {
		if errors.Is(err, errno) {
			return true
		}
	}
	return false
}

func oidcBackoff(attempt int) time.Duration {
	// #nosec G404 -- jitter for retry pacing, not security-sensitive.
	ceiling := 200 * time.Millisecond << (attempt - 1)
	if ceiling > 2*time.Second {
		ceiling = 2 * time.Second
	}
	// Full jitter: uniform in [0, ceiling], no floor clamp.
	return time.Duration(rand.Int63n(int64(ceiling) + 1))
}
