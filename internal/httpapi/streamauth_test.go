// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package httpapi_test

// A stream is authorised when it is opened and then stays open for hours. What
// it was opened with can stop being valid in the meantime.

import (
	"bufio"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"
)

const streamTopic = "?topic=dmesg:00000000-0000-4000-8000-000000000001"

// closesWithin reports whether the server ends the stream.
func closesWithin(body *bufio.Reader, within time.Duration) bool {
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, body)
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(within):
		return false
	}
}

func TestAnOpenStreamEndsWithWhatItWasOpenedWith(t *testing.T) {
	sudo := func(t *testing.T, h *harness) {
		t.Helper()
		if resp, raw := h.do(t, http.MethodPost, "/api/v1/auth/sudo",
			map[string]string{"password": testPass}); resp.StatusCode != http.StatusNoContent {
			t.Fatalf("sudo: %d (%s)", resp.StatusCode, raw)
		}
	}
	// machine creates a reader service account and answers its id and token.
	machine := func(t *testing.T, h *harness) (string, string) {
		t.Helper()
		sudo(t, h)
		resp, raw := h.do(t, http.MethodPost, "/api/v1/service-accounts",
			map[string]string{"username": "watcher", "role": "reader"})
		var created struct {
			Token   string `json:"token"`
			Account struct {
				ID string `json:"id"`
			} `json:"account"`
		}
		if err := json.Unmarshal(raw, &created); err != nil || resp.StatusCode != http.StatusCreated {
			t.Fatalf("service account: %d (%s)", resp.StatusCode, raw)
		}
		return created.Account.ID, created.Token
	}
	open := func(t *testing.T, h *harness, client *http.Client, token string) *bufio.Reader {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, h.srv.URL+"/api/v1/stream"+streamTopic, nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("stream: %d", resp.StatusCode)
		}
		return bufio.NewReader(resp.Body)
	}
	bare := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // test server uses an ephemeral cert
	}}

	for name, run := range map[string]func(t *testing.T, h *harness) (*bufio.Reader, func()){
		"logout": func(t *testing.T, h *harness) (*bufio.Reader, func()) {
			return open(t, h, h.client, ""), func() {
				h.do(t, http.MethodPost, "/api/v1/auth/logout", map[string]string{})
			}
		},
		"token rotation": func(t *testing.T, h *harness) (*bufio.Reader, func()) {
			id, token := machine(t, h)
			return open(t, h, bare, token), func() {
				resp, raw := h.do(t, http.MethodPost, "/api/v1/service-accounts/"+id+"/token", map[string]string{})
				if resp.StatusCode >= 300 {
					t.Fatalf("rotate: %d (%s)", resp.StatusCode, raw)
				}
			}
		},
		"account deletion": func(t *testing.T, h *harness) (*bufio.Reader, func()) {
			id, token := machine(t, h)
			return open(t, h, bare, token), func() {
				resp, raw := h.do(t, http.MethodDelete, "/api/v1/users/"+id, map[string]string{})
				if resp.StatusCode >= 300 {
					t.Fatalf("delete: %d (%s)", resp.StatusCode, raw)
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, withStreaming(), withStreamKeepAlive(50*time.Millisecond))
			h.setupAndLogin(t)
			body, end := run(t, h)

			// Still valid: a few checks go by and the stream stays.
			for range 3 {
				if _, err := body.ReadString('\n'); err != nil {
					t.Fatalf("the stream ended while its credential was good: %v", err)
				}
			}
			end()
			if !closesWithin(body, 5*time.Second) {
				t.Fatal("the stream is still open")
			}
		})
	}
}
