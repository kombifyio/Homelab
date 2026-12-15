// Package oidcretry runs OIDC control-plane requests (discovery, JWKS,
// token exchange) with bounded retries: at most 3 attempts, full-jitter
// backoff and a total deadline, retrying only transport/timeout failures
// and 5xx answers. A 4xx answer is final and returned unchanged; permanent
// failures (invalid URL, parse or configuration errors, deterministic TLS
// causes, caller cancellation) are final after one attempt, while a
// recoverable TLS internal-error alert retries. A retryable answer's body
// is drained and closed before the next attempt, and the budget context
// is cancelled only on error paths or when the returned body is closed,
// never while the caller still owns it. Writes outside these token and
// discovery requests must not use this package. The semantics mirror the
// shared go-common oidcclient retry (rank 11, platform-6knp3g).
package oidcretry

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"
)

const (
	maxAttempts    = 3
	defaultTimeout = 10 * time.Second
	// roundTripBudget bounds the attempts of one transport-level fetch
	// (the JWKS cache client); callers with their own budget pass it to Do.
	roundTripBudget = 15 * time.Second
)

// Do sends makeRequest (a fresh request per attempt, so a body replays)
// through client under budget. Exhaustion of transport retries returns a
// non-nil error; a final HTTP answer, 5xx included, is returned for the
// caller to own.
func Do(ctx context.Context, client *http.Client, budget time.Duration, makeRequest func(context.Context) (*http.Request, error)) (*http.Response, error) {
	if client == nil {
		client = &http.Client{Timeout: defaultTimeout}
	}
	// The effective budget is the caller's remaining deadline when that is
	// tighter (e.g. a client whose whole call is capped at 1.5s): attempt
	// deadlines derive from it, so a stalled first attempt cannot consume
	// the retries the remaining attempts would have used.
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining > 0 && remaining < budget {
			budget = remaining
		}
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	attemptBudget := budget / maxAttempts
	if attemptBudget < 250*time.Millisecond {
		attemptBudget = budget
	}
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			if ctx.Err() != nil {
				break
			}
			timer := time.NewTimer(backoff(attempt))
			select {
			case <-ctx.Done():
				timer.Stop()
				cancel()
				return nil, lastErr
			case <-timer.C:
			}
		}
		// Each attempt gets its own deadline inside the total budget, so a
		// stalled first attempt cannot consume the retries of the rest.
		attemptCtx, cancelAttempt := context.WithTimeout(ctx, attemptBudget)
		req, err := makeRequest(attemptCtx)
		if err != nil {
			cancelAttempt()
			cancel()
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			cancelAttempt()
			lastErr = err
			if ctx.Err() != nil || !retryableTransportError(err) {
				cancel()
				return nil, err
			}
			continue
		}
		if resp.StatusCode >= 500 && attempt < maxAttempts-1 {
			lastErr = &statusError{status: resp.StatusCode}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			cancelAttempt()
			continue
		}
		resp.Body = &cancelOnCloseBody{ReadCloser: resp.Body, cancel: func() {
			cancelAttempt()
			cancel()
		}}
		return resp, nil
	}
	cancel()
	if lastErr == nil {
		lastErr = ctx.Err()
	}
	return nil, lastErr
}

type statusError struct{ status int }

func (e *statusError) Error() string { return "status " + http.StatusText(e.status) }

// Client returns a copy of client (or a default 10s client) whose transport
// retries through Do, for library-driven fetches such as the JWKS cache.
func Client(client *http.Client) *http.Client {
	if client == nil {
		client = &http.Client{Timeout: defaultTimeout}
	}
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	wrapped := *client
	wrapped.Transport = &retryTransport{base: base}
	return &wrapped
}

type retryTransport struct{ base http.RoundTripper }

func (t *retryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil && req.Body != http.NoBody && req.GetBody == nil {
		// The body cannot be replayed; one attempt only.
		return t.base.RoundTrip(req)
	}
	// The inner client must not follow redirects itself: the 3xx answer
	// goes back to the outer client, whose redirect policy stays in charge.
	if req.Body != nil && req.Body != http.NoBody {
		// Attempts replay via GetBody copies; the incoming body handed to
		// RoundTrip is ours to close (the transport contract), exactly once.
		defer func() { _ = req.Body.Close() }()
	}
	client := &http.Client{Transport: t.base, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return Do(req.Context(), client, roundTripBudget, func(ctx context.Context) (*http.Request, error) {
		clone := req.Clone(ctx)
		if clone.GetBody != nil {
			body, err := clone.GetBody()
			if err != nil {
				return nil, err
			}
			clone.Body = body
		}
		return clone, nil
	})
}

// cancelOnCloseBody releases the budget context when the caller closes the
// response body, so cancellation never fires while the body is owned.
type cancelOnCloseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnCloseBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

var permanentText = []string{
	"certificate has expired", "certificate is not trusted",
	"certificate signed by unknown authority", "self-signed certificate",
	"tls: handshake failure", "protocol version not supported",
	"unsupported protocol", "no supported cipher", "cipher suite",
	"tls: first record does not look like a tls handshake",
	"tls: no application protocol", "no supported versions",
	"tls: certificate required",
	"unsupported protocol scheme", "invalid url", "invalid port",
	"too many redirects", "stopped after", "redirect refused", "redirect denied",
}

// retryableTransportError reports whether err is a transport or timeout
// failure worth another attempt: io.EOF / io.ErrUnexpectedEOF (a peer that
// drops mid-response), a net.Error (including timeouts), a *url.Error
// wrapping one, a recoverable TLS internal-error alert, or a transient
// syscall errno. Cancellation, deterministic TLS/configuration causes and
// other permanent errors are not retryable.
func retryableTransportError(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	var certInvalid x509.CertificateInvalidError
	var hostErr x509.HostnameError
	var unknownAuthority x509.UnknownAuthorityError
	var recordHeader tls.RecordHeaderError
	if errors.As(err, &certInvalid) || errors.As(err, &hostErr) ||
		errors.As(err, &unknownAuthority) || errors.As(err, &recordHeader) {
		return false
	}
	// Classify on the innermost cause, never on the *url.Error text, which
	// embeds the request URL and would let a hostname containing a phrase
	// like "redirect" suppress or permit retries.
	inner := err
	for {
		var urlErr *url.Error
		if !errors.As(inner, &urlErr) {
			break
		}
		inner = urlErr.Err
	}
	var dnsErr *net.DNSError
	if errors.As(inner, &dnsErr) {
		return dnsErr.IsTemporary || dnsErr.IsTimeout
	}
	text := strings.ToLower(inner.Error())
	for _, phrase := range permanentText {
		if strings.Contains(text, phrase) {
			return false
		}
	}
	if strings.Contains(text, "alert(internal error") {
		return true
	}
	if strings.Contains(text, "tls: alert(") {
		// Every other TLS alert (handshake failure, protocol version, bad
		// certificate, ...) is deterministic for an identical request.
		return false
	}
	if strings.Contains(text, "tls: ") {
		// Go's alertError text is "tls: <alert name>" (bad certificate,
		// illegal parameter, ...). The internal-error alert above is the
		// recoverable one; the rest refuse this exact ClientHello again.
		for _, alert := range []string{
			"close notify", "unexpected message", "bad record mac",
			"decryption failed", "record overflow", "decompression failure",
			"handshake failure", "bad certificate", "unsupported certificate",
			"revoked certificate", "expired certificate", "unknown certificate",
			"illegal parameter", "unknown certificate authority", "access denied",
			"error decoding message", "error decrypting message",
			"export restriction", "protocol version not supported",
			"insufficient security level", "inappropriate fallback",
			"user canceled", "no renegotiation", "missing extension",
			"unsupported extension", "certificate unobtainable",
			"unrecognized name", "bad certificate status response",
			"bad certificate hash value", "unknown psk identity",
			"certificate required", "no application protocol",
			"encrypted client hello required", "no certificate",
		} {
			if strings.Contains(text, alert) {
				return false
			}
		}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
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
		syscall.ETIMEDOUT, syscall.EPIPE, syscall.EHOSTUNREACH, syscall.ENETUNREACH,
	} {
		if errors.Is(err, errno) {
			return true
		}
	}
	return false
}

func backoff(attempt int) time.Duration {
	// #nosec G404 -- jitter for retry pacing, not security-sensitive.
	ceiling := 200 * time.Millisecond << (attempt - 1)
	if ceiling > 2*time.Second {
		ceiling = 2 * time.Second
	}
	return time.Duration(rand.Int63n(int64(ceiling) + 1))
}
