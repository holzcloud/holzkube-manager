// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package alerting_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/alerting"
	"github.com/holzcloud/holzkube-manager/internal/secretval"
)

// received is one request as the other end saw it.
type received struct {
	method, uri, contentType, userAgent, user, password string
	body                                                []byte
}

type receiver struct {
	*httptest.Server
	mu   sync.Mutex
	seen []received
}

// newReceiver is a real HTTP server that records what arrives and then lets
// answer write the response; nil answers 200.
func newReceiver(t *testing.T, answer http.HandlerFunc) *receiver {
	t.Helper()
	rc := &receiver{}
	rc.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		user, password, _ := r.BasicAuth()
		rc.mu.Lock()
		rc.seen = append(rc.seen, received{
			method: r.Method, uri: r.RequestURI, contentType: r.Header.Get("Content-Type"),
			userAgent: r.Header.Get("User-Agent"), user: user, password: password, body: body,
		})
		rc.mu.Unlock()
		if answer != nil {
			answer(w, r)
		}
	}))
	t.Cleanup(rc.Close)
	return rc
}

func (rc *receiver) requests() []received {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return append([]received(nil), rc.seen...)
}

func status(code int, header ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for i := 0; i+1 < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		w.WriteHeader(code)
	}
}

// send runs one attempt on a context without a deadline, which is what the
// daemon's own loop has.
func send(address string) alerting.Result {
	return alerting.NewSender().Send(context.Background(), secretval.New(address), []byte(`{"version":1}`))
}

func TestASenderPostsTheDocument(t *testing.T) {
	rc := newReceiver(t, status(http.StatusNoContent))
	body := []byte(`{"version":1,"message":"a & b <c> \"d\""}`)
	path := "/holzkube?tpl=yes&t={{.title}}&m={{.message}}&token=" + tokenMark
	address := strings.Replace(rc.URL, "http://", "http://user:pass@", 1) + path

	got := alerting.NewSender().Send(context.Background(), secretval.New(address), body)
	if got != (alerting.Result{Class: alerting.ClassOK, Status: http.StatusNoContent}) || !got.OK() || got.Retryable() {
		t.Fatalf("result %+v, ok=%t retryable=%t", got, got.OK(), got.Retryable())
	}
	seen := rc.requests()
	if len(seen) != 1 {
		t.Fatalf("%d requests, want 1", len(seen))
	}
	r := seen[0]
	if r.method != http.MethodPost || r.contentType != "application/json" || r.userAgent != "holzkube-manager" {
		t.Errorf("method %q, content type %q, user agent %q", r.method, r.contentType, r.userAgent)
	}
	if !bytes.Equal(r.body, body) {
		t.Errorf("body %s, want %s", r.body, body)
	}
	if r.uri != path {
		t.Errorf("request URI %q, want %q", r.uri, path)
	}
	if r.user != "user" || r.password != "pass" {
		t.Errorf("the user part of the address did not arrive as basic auth: %q %q", r.user, r.password)
	}
}

func TestStatusClasses(t *testing.T) {
	for _, c := range []struct {
		status    int
		class     alerting.Class
		retryable bool
	}{
		{200, alerting.ClassOK, false},
		{204, alerting.ClassOK, false},
		{301, alerting.ClassRedirect, false},
		{307, alerting.ClassRedirect, false},
		{400, alerting.ClassRefused, false},
		{401, alerting.ClassRefused, false},
		{404, alerting.ClassRefused, false},
		{408, alerting.ClassServer, true},
		{425, alerting.ClassRateLimited, true},
		{429, alerting.ClassRateLimited, true},
		{500, alerting.ClassServer, true},
		{503, alerting.ClassServer, true},
		{599, alerting.ClassServer, true},
	} {
		t.Run(strconv.Itoa(c.status), func(t *testing.T) {
			var header []string
			if c.status >= 300 && c.status < 400 {
				header = []string{"Location", "/elsewhere"}
			}
			rc := newReceiver(t, status(c.status, header...))
			got := send(rc.URL + "/hook")
			if got.Class != c.class || got.Status != c.status {
				t.Errorf("class %q status %d, want %q %d", got.Class, got.Status, c.class, c.status)
			}
			if got.Retryable() != c.retryable || got.OK() != (c.class == alerting.ClassOK) {
				t.Errorf("retryable=%t ok=%t, want retryable=%t", got.Retryable(), got.OK(), c.retryable)
			}
			if n := len(rc.requests()); n != 1 {
				t.Errorf("%d requests, want 1", n)
			}
		})
	}
}

func TestARedirectIsNotFollowed(t *testing.T) {
	third := newReceiver(t, nil)
	rc := newReceiver(t, status(http.StatusTemporaryRedirect, "Location", third.URL+"/x?token="+tokenMark))

	got := send(rc.URL + "/hook?token=" + tokenMark)
	if got.Class != alerting.ClassRedirect || got.Retryable() {
		t.Errorf("class %q retryable=%t, want %q and no retry", got.Class, got.Retryable(), alerting.ClassRedirect)
	}
	if n := len(third.requests()); n != 0 {
		t.Errorf("the third party saw %d requests, want none", n)
	}

	// A Sender somebody built by hand follows nothing either.
	got = (&alerting.Sender{}).Send(context.Background(), secretval.New(rc.URL+"/hook"), []byte(`{}`))
	if got.Class != alerting.ClassRedirect || len(third.requests()) != 0 {
		t.Errorf("zero Sender: class %q, third party saw %d requests", got.Class, len(third.requests()))
	}
}

func TestAHugeAnswerIsNotReadWhole(t *testing.T) {
	const total, enough = 256 << 20, 16 << 20
	var written atomic.Int64
	done := make(chan struct{})
	rc := newReceiver(t, func(w http.ResponseWriter, _ *http.Request) {
		defer close(done)
		chunk := make([]byte, 64<<10)
		for written.Load() < total {
			n, err := w.Write(chunk)
			written.Add(int64(n))
			if err != nil {
				return
			}
		}
	})

	start := time.Now()
	got := send(rc.URL + "/hook")
	took := time.Since(start)

	if got.Class != alerting.ClassOK {
		t.Errorf("class %q, want %q", got.Class, alerting.ClassOK)
	}
	if took > 5*time.Second {
		t.Errorf("Send took %s", took)
	}
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the server is still writing")
	}
	if n := written.Load(); n >= enough {
		t.Errorf("the server got rid of %d bytes, want fewer than %d", n, enough)
	}
}

func TestAHangingEndpointEndsAsTimeout(t *testing.T) {
	release := make(chan struct{})
	rc := newReceiver(t, func(http.ResponseWriter, *http.Request) { <-release })
	// Registered after the server's own cleanup, so it runs before the server
	// is closed and waits for its handlers.
	t.Cleanup(func() { close(release) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := alerting.NewSender()
	s.Timeout = 200 * time.Millisecond

	result := make(chan alerting.Result, 1)
	go func() { result <- s.Send(ctx, secretval.New(rc.URL+"/hook"), []byte(`{}`)) }()

	select {
	case got := <-result:
		if got.Class != alerting.ClassTimeout || !got.Retryable() {
			t.Errorf("class %q retryable=%t, want %q and a retry", got.Class, got.Retryable(), alerting.ClassTimeout)
		}
	case <-time.After(2 * time.Second):
		cancel()
		<-result
		t.Fatal("Send was still waiting after 2s on an endpoint that never answers")
	}

	// A deadline of the caller's own that runs out is a timeout as well, and
	// not the daemon stopping.
	short, stop := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer stop()
	if got := alerting.NewSender().Send(short, secretval.New(rc.URL+"/hook"), []byte(`{}`)); got.Class != alerting.ClassTimeout {
		t.Errorf("caller's deadline: class %q, want %q", got.Class, alerting.ClassTimeout)
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestEveryAttemptCarriesADeadline(t *testing.T) {
	var deadline time.Time
	var has bool
	s := &alerting.Sender{Client: &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		deadline, has = r.Context().Deadline()
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: r}, nil
	})}}

	got := s.Send(context.Background(), secretval.New("https://ntfy.example.com/holzkube"), []byte(`{}`))
	if !got.OK() {
		t.Fatalf("result %+v", got)
	}
	if !has {
		t.Fatal("the request carried no deadline")
	}
	if ahead := time.Until(deadline); ahead > alerting.AttemptTimeout || ahead < alerting.AttemptTimeout-2*time.Second {
		t.Errorf("the deadline is %s ahead, want %s", ahead, alerting.AttemptTimeout)
	}
}

// untrusted is a TLS server whose certificate nobody on this machine signed.
func untrusted(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(status(http.StatusNoContent))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func TestAnUntrustedCertificateFails(t *testing.T) {
	got := send(untrusted(t).URL + "/hook")
	if got.Class != alerting.ClassTLS || got.Retryable() {
		t.Errorf("class %q retryable=%t, want %q and no retry", got.Class, got.Retryable(), alerting.ClassTLS)
	}

	// https against a server that speaks plain HTTP is the same kind of fault.
	rc := newReceiver(t, nil)
	if got := send(strings.Replace(rc.URL, "http://", "https://", 1)); got.Class != alerting.ClassTLS {
		t.Errorf("https to a plain server: class %q, want %q", got.Class, alerting.ClassTLS)
	}
}

// closedPort is an address nothing listens on.
func closedPort(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	l, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return address
}

func TestARefusedConnectionIsUnreachable(t *testing.T) {
	got := send("http://" + closedPort(t) + "/hook")
	if got.Class != alerting.ClassUnreachable || !got.Retryable() || got.Status != 0 {
		t.Errorf("result %+v retryable=%t, want %q and a retry", got, got.Retryable(), alerting.ClassUnreachable)
	}
}

func TestRetryAfterIsHonouredAndCapped(t *testing.T) {
	at := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(http.TimeFormat) }
	for _, c := range []struct {
		name     string
		status   int
		header   string
		min, max time.Duration
	}{
		{"seconds", 429, "120", 2 * time.Minute, 2 * time.Minute},
		{"too long", 429, "9999", 5 * time.Minute, 5 * time.Minute},
		{"too long for a duration", 429, "99999999999999999999", 5 * time.Minute, 5 * time.Minute},
		{"a date ahead", 429, at(3 * time.Minute), 2*time.Minute + 50*time.Second, 3 * time.Minute},
		{"a date far ahead", 503, at(time.Hour), 5 * time.Minute, 5 * time.Minute},
		{"a date gone by", 429, at(-time.Hour), 0, 0},
		{"negative", 429, "-30", 0, 0},
		{"nonsense", 429, "soon", 0, 0},
		{"on 503", 503, "120", 2 * time.Minute, 2 * time.Minute},
		{"on 425", 425, "120", 2 * time.Minute, 2 * time.Minute},
		{"not on 500", 500, "120", 0, 0},
		{"not on 404", 404, "120", 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			rc := newReceiver(t, status(c.status, "Retry-After", c.header))
			got := send(rc.URL + "/hook")
			if got.RetryAfter < c.min || got.RetryAfter > c.max {
				t.Errorf("Retry-After %q on %d: %s, want %s to %s", c.header, c.status, got.RetryAfter, c.min, c.max)
			}
		})
	}
}

func TestABadAddressIsAClassAndNotAnError(t *testing.T) {
	// Nothing leaves for a bad address, and should that ever break, it does not
	// leave this process either.
	s := &alerting.Sender{Client: &http.Client{Transport: roundTripper(func(*http.Request) (*http.Response, error) {
		t.Error("a request was made for a bad address")
		return nil, errors.New("not sent")
	})}}
	for _, address := range append(rejectedAddresses(), "") {
		got := s.Send(context.Background(), secretval.New(address), []byte(`{}`))
		if got != (alerting.Result{Class: alerting.ClassBadAddress}) || got.Retryable() {
			t.Errorf("%q: result %+v retryable=%t, want %q", address, got, got.Retryable(), alerting.ClassBadAddress)
		}
	}
}

func TestACancelledContextIsCancelled(t *testing.T) {
	rc := newReceiver(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got := alerting.NewSender().Send(ctx, secretval.New(rc.URL+"/hook"), []byte(`{}`))
	if got.Class != alerting.ClassCancelled || got.Retryable() || got.OK() {
		t.Errorf("result %+v, want %q", got, alerting.ClassCancelled)
	}
}

// captureLogs collects everything the process logs, through slog or the log
// package, until the test ends.
func captureLogs(t *testing.T) func() string {
	t.Helper()
	var mu sync.Mutex
	var buf bytes.Buffer
	locked := writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	})
	previous, out, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(locked, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(previous)
		log.SetOutput(out)
		log.SetFlags(flags)
	})
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestTheTokenAppearsNowhereButTheRequest(t *testing.T) {
	release := make(chan struct{})
	hanging := newReceiver(t, func(http.ResponseWriter, *http.Request) { <-release })
	t.Cleanup(func() { close(release) })
	ok := newReceiver(t, nil)
	redirect := newReceiver(t, status(http.StatusFound, "Location", "http://elsewhere.invalid/x?token="+tokenMark))
	// An answer that echoes the address, as some error pages do.
	refused := newReceiver(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", tokenMark)
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "no such hook: "+r.RequestURI)
	})
	unparsable := newReceiver(t, status(http.StatusFound, "Location", "http://[::1/"+tokenMark))
	query := "/hook/" + tokenMark + "?token=" + tokenMark
	tlsServer := untrusted(t)
	dead := "http://" + closedPort(t) + query

	logged := captureLogs(t)

	s := alerting.NewSender()
	s.Timeout = 200 * time.Millisecond
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	for _, c := range []struct {
		ctx     context.Context
		address string
		class   alerting.Class
	}{
		{context.Background(), ok.URL + query, alerting.ClassOK},
		{context.Background(), hanging.URL + query, alerting.ClassTimeout},
		{context.Background(), dead, alerting.ClassUnreachable},
		{context.Background(), tlsServer.URL + query, alerting.ClassTLS},
		{context.Background(), redirect.URL + query, alerting.ClassRedirect},
		{context.Background(), refused.URL + query, alerting.ClassRefused},
		{context.Background(), "https://example.com/%zz?token=" + tokenMark, alerting.ClassBadAddress},
		{cancelled, ok.URL + query, alerting.ClassCancelled},
		// A Location nobody can parse fails inside the client, with an error
		// that quotes it.
		{context.Background(), unparsable.URL + query, alerting.ClassUnreachable},
	} {
		got := s.Send(c.ctx, secretval.New(c.address), []byte(`{}`))
		if got.Class != c.class {
			t.Errorf("%s: class %q, want it", c.class, got.Class)
		}
		marshalled, err := json.Marshal(got)
		if err != nil {
			t.Fatal(err)
		}
		if said := fmt.Sprintf("%v %+v %#v %s", got, got, got, marshalled); strings.Contains(said, tokenMark) {
			t.Errorf("%s: the result carries the token: %s", c.class, said)
		}
	}
	if out := logged(); out != "" {
		t.Errorf("the sender logged: %s", out)
	}
}
