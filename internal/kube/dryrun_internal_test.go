// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package kube

import (
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/tools/remotecommand"

	"github.com/holzcloud/holzkube-manager/internal/kubesim"
)

type passed struct{ bodies []string }

func (p *passed) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
	}
	p.bodies = append(p.bodies, string(body))
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

func TestWhatADryRunLetsThrough(t *testing.T) {
	t.Parallel()

	const pod = "/api/v1/namespaces/default/pods/web-1"
	const dry = `{"dryRun":["All"]}`
	for _, tc := range []struct {
		method, target, body string
		pass                 bool
	}{
		{"GET", pod, "", true},
		{"GET", "/api/v1/namespaces/default/configmaps/exec", "", true},
		{"HEAD", "/version", "", true},
		{"POST", "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews", "{}", true},
		{"POST", "/apis/authentication.k8s.io/v1/selfsubjectreviews", "{}", true},
		{"POST", "/api/v1/namespaces/default/configmaps?dryRun=All", "{}", true},
		{"PATCH", "/api/v1/nodes/w-1?dryRun=All", "{}", true},
		{"POST", pod + "/eviction", `{"deleteOptions":` + dry + `}`, true},
		{"DELETE", pod, dry, true},
		{"DELETE", pod + "?dryRun=All", "", true},

		{"POST", "/api/v1/namespaces/default/configmaps", "{}", false},
		{"POST", "/api/v1/namespaces/default/selfsubjectreviews", "{}", false},
		{"PUT", pod, "{}", false},
		{"PATCH", "/api/v1/nodes/w-1", "{}", false},
		{"PATCH", "/api/v1/nodes/w-1?dryRun=Some", "{}", false},
		{"DELETE", pod, "", false},
		{"DELETE", pod, `{"propagationPolicy":"Background"}`, false},
		// The body is what the server reads, whatever the query says.
		{"DELETE", pod + "?dryRun=All", `{"gracePeriodSeconds":0}`, false},
		{"POST", pod + "/eviction", `{"deleteOptions":{}}`, false},
		{"POST", pod + "/eviction", `{}`, false},
		{"POST", pod + "/exec?dryRun=All", "", false},
		{"GET", pod + "/exec", "", false},
		{"GET", pod + "/attach", "", false},
		{"POST", pod + "/portforward", "", false},
	} {
		var body io.Reader
		if tc.body != "" {
			body = strings.NewReader(tc.body)
		}
		req, err := http.NewRequestWithContext(context.Background(), tc.method, "https://homeserver:6443"+tc.target, body)
		if err != nil {
			t.Fatal(err)
		}
		next := &passed{}
		_, err = dryRunTransport{next: next}.RoundTrip(req)

		if got := len(next.bodies) == 1; got != tc.pass {
			t.Errorf("%s %s %s: sent = %v, want %v", tc.method, tc.target, tc.body, got, tc.pass)
		}
		if tc.pass && len(next.bodies) == 1 && next.bodies[0] != tc.body {
			t.Errorf("%s %s: the body arrived as %q, want %q", tc.method, tc.target, next.bodies[0], tc.body)
		}
		if !tc.pass && !errors.Is(err, ErrDryRun) {
			t.Errorf("%s %s: err = %v, want ErrDryRun", tc.method, tc.target, err)
		}
	}
}

// Exec refuses before it builds a stream; this is the transport underneath,
// which is what holds for a stream somebody adds later.
func TestAnExecStreamIsRefusedByTheTransport(t *testing.T) {
	t.Parallel()

	var reached int
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached++ }))
	defer srv.Close()

	client := dryRunClientFor(t, srv)
	target, err := url.Parse(srv.URL + "/api/v1/namespaces/default/pods/web-1/exec")
	if err != nil {
		t.Fatal(err)
	}
	executor, err := remotecommand.NewSPDYExecutor(client.cfg, "POST", target)
	if err != nil {
		t.Fatal(err)
	}
	err = executor.StreamWithContext(t.Context(), remotecommand.StreamOptions{Stdout: io.Discard})
	if err == nil || !strings.Contains(err.Error(), ErrDryRun.Error()) {
		t.Errorf("err = %v, want the dry-run refusal", err)
	}
	if reached != 0 {
		t.Errorf("%d requests reached the server", reached)
	}
}

func dryRunClientFor(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	caCrt, caKey := testAuthority(t)
	creds, err := MintCreds(srv.URL, caCrt, caKey, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	creds.CACrt = ca
	creds.DryRun = true
	client, err := New(creds)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func testAuthority(t *testing.T) (crt, key []byte) {
	t.Helper()
	sim, err := kubesim.New(kubesim.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sim.Close)
	return sim.AuthorityPEM()
}
