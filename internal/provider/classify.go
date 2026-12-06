package provider

// Shared classification helpers, so every HTTP-based adapter maps failures
// to the same Kinds (DESIGN.md §5.1).

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"
)

// StatusError turns a non-200 response into an *Error. The body is read only
// for our logs (it can hold provider internals, so it never reaches the
// client), and only up to a small cap. A Retry-After header is honoured for
// 429s; adapters whose provider reports the delay elsewhere set RetryAfter
// themselves.
func StatusError(providerID string, resp *http.Response) *Error {
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	Drain(resp.Body)
	e := &Error{
		Provider:   providerID,
		Kind:       KindForStatus(resp.StatusCode),
		StatusCode: resp.StatusCode,
		Err:        fmt.Errorf("upstream status %d: %s", resp.StatusCode, bytes.TrimSpace(snippet)),
	}
	if e.Kind == KindRateLimited {
		e.RetryAfter = ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	}
	return e
}

// Drain reads what is left of an upstream response body, up to a cap, so the
// connection can go back to the pool: Go reuses a connection only once its
// response has been read to the end. Call it before Close when the response
// ended normally. Without it every request opens a new TCP connection, and
// under load local ports run out (found with k6 in Stage 2).
func Drain(body io.Reader) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, maxDrainBytes))
}

// maxDrainBytes bounds Drain: past this, closing the connection is cheaper
// than reading on.
const maxDrainBytes = 64 << 10

// maxErrorBodyBytes caps how much of an upstream error body is kept for logs.
const maxErrorBodyBytes = 2 << 10

// TransportError classifies a failure where no usable response arrived:
// network errors, our deadline, the client leaving, or an unreadable body.
//
// The context's cause, not its Err, decides between timeout and departure:
// the gateway cancels streams with a cause that wraps
// context.DeadlineExceeded when one of its own timers fires (Err is then
// context.Canceled), while a client hanging up leaves context.Canceled.
func TransportError(ctx context.Context, providerID string, status int, err error) error {
	if ctx.Err() != nil {
		cause := context.Cause(ctx)
		if errors.Is(cause, context.DeadlineExceeded) {
			return &Error{Provider: providerID, Kind: KindTimeout, StatusCode: status,
				Err: fmt.Errorf("%w (%v)", err, cause)}
		}
		return context.Canceled // the client went away: not a provider failure
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return &Error{Provider: providerID, Kind: KindTimeout, StatusCode: status, Err: err}
	}
	// Connection refused or reset, or a body that isn't valid JSON: the
	// provider is unhealthy, and another attempt (or provider) may succeed.
	return &Error{Provider: providerID, Kind: KindTransient, StatusCode: status, Err: err}
}

// KindForStatus maps a non-200 upstream status to a Kind (DESIGN.md §5.1).
func KindForStatus(status int) Kind {
	switch {
	case status == http.StatusTooManyRequests:
		return KindRateLimited
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return KindFatal
	case status == http.StatusRequestTimeout:
		return KindTimeout
	case status >= 400 && status < 500:
		return KindClient
	default: // 5xx, and anything unexpected such as a 3xx
		return KindTransient
	}
}

// ParseRetryAfter reads a Retry-After header, which is either a number of
// seconds or an HTTP date. It returns 0 when the header is absent or invalid.
func ParseRetryAfter(v string, now time.Time) time.Duration {
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}
