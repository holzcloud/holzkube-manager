// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"syscall"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/secretval"
)

// Class is how one attempt went, as one of a fixed set of words. It is what is
// stored and shown instead of an error: the errors of net/url and net/http
// quote the whole address, and the address carries the token.
type Class string

const (
	// ClassOK is a 2xx answer.
	ClassOK Class = "ok"

	// ClassTimeout is no answer within the attempt's time.
	ClassTimeout Class = "timeout"

	// ClassUnreachable is no connection, or one that broke.
	ClassUnreachable Class = "unreachable"

	// ClassTLS is a certificate that is not trusted, or no TLS at all.
	ClassTLS Class = "tls"

	// ClassRefused is a 4xx other than 408, 425 and 429.
	ClassRefused Class = "refused-by-endpoint"

	// ClassRateLimited is 425 or 429.
	ClassRateLimited Class = "rate-limited"

	// ClassServer is 408, 5xx and any other odd status.
	ClassServer Class = "server-error"

	// ClassRedirect is a 3xx, which is never followed.
	ClassRedirect Class = "redirect"

	// ClassBadAddress is an address no request could be made from.
	ClassBadAddress Class = "bad-address"

	// ClassCancelled is an attempt the caller gave up, because the daemon is
	// stopping. It says nothing about the other end and is never recorded.
	ClassCancelled Class = "cancelled"

	// ClassDryRun is a document a dry run did not send. Send never returns it.
	ClassDryRun Class = "dry-run"
)

const (
	// AttemptTimeout bounds one attempt: connect, TLS, send and answer.
	AttemptTimeout = 10 * time.Second

	// ResponseLimit is how many bytes of an answer are read. They are thrown
	// away.
	ResponseLimit = 4 << 10

	// MaxRetryAfter is the longest wait the other end can ask for.
	MaxRetryAfter = 5 * time.Minute
)

// Result is how an attempt went. No field of it may carry a text of the other
// end, of an error or of the address: it is logged, stored and sent to the
// browser.
type Result struct {
	Class Class

	// Status is the HTTP status, or 0 when there was no answer.
	Status int

	// RetryAfter is what the other end asked for, at most MaxRetryAfter.
	RetryAfter time.Duration
}

// OK says the other end took the document.
func (r Result) OK() bool { return r.Class == ClassOK }

// Retryable says the same attempt may succeed later. What the other end refused
// or what is wrong with the address or its certificate needs the operator.
func (r Result) Retryable() bool {
	switch r.Class {
	case ClassTimeout, ClassUnreachable, ClassRateLimited, ClassServer:
		return true
	}
	return false
}

// Sender puts one document on the wire. It makes one attempt, retries nothing
// and logs nothing.
//
// Certificates are always verified and there is no way to switch that off. A
// service on the LAN with a self-signed certificate is therefore reached over
// http:// or through a certificate authority this machine trusts; pinning a
// fingerprint would be the way to add the third.
type Sender struct {
	// Client is for tests. Nil means one that follows no redirect and has no
	// timeout of its own, which is also what NewSender sets.
	Client *http.Client

	// Timeout bounds one attempt. Zero means AttemptTimeout.
	Timeout time.Duration
}

// NewSender is the sender the daemon uses.
func NewSender() *Sender { return &Sender{Client: newClient()} }

// newClient has the default transport, so the proxy of the environment applies.
// It has no Client.Timeout: every attempt gets a deadline on its context.
//
// A redirect is handed back as the answer. Following one would send the
// document, and with a Location the other end chose, to somebody the operator
// never named.
func newClient() *http.Client {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		base = &http.Transport{Proxy: http.ProxyFromEnvironment}
	}
	transport := base.Clone()
	transport.DialContext = (&net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   refuseMetadataRanges,
	}).DialContext
	return &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

var defaultClient = newClient()

// Send posts body to address and says how that went.
//
// It returns no error, and the errors it meets are neither logged nor wrapped:
// each is turned into a Class and dropped.
//
// The attempt carries its own deadline whatever ctx has. net/http asks for
// none, and without one an endpoint that accepts and then says nothing holds
// the sender for as long as the daemon runs.
func (s *Sender) Send(ctx context.Context, address secretval.Secret, body []byte) Result {
	if _, err := ParseTarget(address); err != nil {
		return Result{Class: ClassBadAddress}
	}

	timeout := s.Timeout
	if timeout <= 0 {
		timeout = AttemptTimeout
	}
	attempt, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(attempt, http.MethodPost, address.Reveal(), bytes.NewReader(body))
	if err != nil {
		return Result{Class: ClassBadAddress}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "holzkube-manager")

	client := s.Client
	if client == nil {
		client = defaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return Result{Class: classify(ctx, err)}
	}
	defer func() { _ = resp.Body.Close() }()
	// Read so that a short answer leaves the connection usable, and no further:
	// the other end decides how much it writes.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, ResponseLimit))

	return answered(resp, time.Now())
}

// classify turns the error of a request without an answer into a word. ctx is
// the caller's, not the attempt's.
func classify(ctx context.Context, err error) Class {
	var (
		network      net.Error
		verification *tls.CertificateVerificationError
		unknown      x509.UnknownAuthorityError
		hostname     x509.HostnameError
		invalid      x509.CertificateInvalidError
		header       tls.RecordHeaderError
	)
	switch {
	// Only a cancel is the daemon stopping. A deadline of the caller's that ran
	// out is the other end being too slow, like our own.
	case errors.Is(ctx.Err(), context.Canceled):
		return ClassCancelled
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &network) && network.Timeout():
		return ClassTimeout
	case errors.As(err, &verification), errors.As(err, &unknown), errors.As(err, &hostname),
		errors.As(err, &invalid), errors.As(err, &header), errors.Is(err, http.ErrSchemeMismatch):
		return ClassTLS
	}
	return ClassUnreachable
}

func answered(resp *http.Response, now time.Time) Result {
	r := Result{Status: resp.StatusCode}
	switch code := resp.StatusCode; {
	case code >= 200 && code < 300:
		r.Class = ClassOK
	case code >= 300 && code < 400:
		r.Class = ClassRedirect
	case code == http.StatusTooEarly, code == http.StatusTooManyRequests:
		r.Class = ClassRateLimited
	case code == http.StatusRequestTimeout:
		r.Class = ClassServer
	case code >= 400 && code < 500:
		r.Class = ClassRefused
	default:
		r.Class = ClassServer
	}
	switch resp.StatusCode {
	case http.StatusTooEarly, http.StatusTooManyRequests, http.StatusServiceUnavailable:
		r.RetryAfter = retryAfter(resp.Header.Get("Retry-After"), now)
	}
	return r
}

// retryAfter reads the header, seconds or a date, into 0 to MaxRetryAfter.
func retryAfter(value string, now time.Time) time.Duration {
	// Out of range comes back as the largest number there is, with an error:
	// that is "very long", not "nothing".
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		return time.Duration(max(0, min(seconds, int64(MaxRetryAfter/time.Second)))) * time.Second
	}
	at, err := http.ParseTime(value)
	if err != nil {
		return 0
	}
	return max(0, min(at.Sub(now), MaxRetryAfter))
}

// errBlockedTarget is what a refused dial reports. The sender turns every
// error into a Class and drops it, so the text is for tests.
var errBlockedTarget = errors.New("alerting: the address is link-local or unspecified")

// refuseMetadataRanges runs after name resolution, on the address about to be
// dialled, so a host name that resolves into the range -- or is rebound to it
// between the check and the call -- is refused as well.
//
// Link-local is where cloud metadata services live (169.254.169.254) and where
// a device's own unauthenticated services sit; a webhook has no business
// there. The LAN and loopback stay reachable: a receiver on the home network is
// the ordinary case.
func refuseMetadataRanges(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return errBlockedTarget
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return errBlockedTarget
	}
	ip = ip.Unmap()
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
		return errBlockedTarget
	}
	return nil
}
