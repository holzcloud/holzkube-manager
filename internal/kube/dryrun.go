// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package kube

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Dry-run enforcement for the Kubernetes API.
//
// The Talos half of --dry-run is a gRPC interceptor, which never sees a call to
// an API server. This is its counterpart, and it sits in the same place: on the
// transport every request of a client goes through, the typed, the dynamic and
// the exec one alike, so that no method has to remember it.
//
// What passes is named; everything else is refused. A write added later is
// refused without anybody listing it.

// ErrDryRun reports that a request which would change the cluster was not sent,
// because the process runs with --dry-run.
var ErrDryRun = errors.New("kube: this instance runs with --dry-run, so nothing was " +
	"changed in the cluster; restart holzkube-managerd without --dry-run to do this")

// Writable is nil when this client may change the cluster, and ErrDryRun when
// it may not. The transport refuses either way; this is for a caller that has
// something of its own to write first, or that would report the refusal as
// something else.
func (c *Client) Writable() error {
	if c.dryRun {
		return ErrDryRun
	}
	return nil
}

type dryRunTransport struct{ next http.RoundTripper }

func (t dryRunTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if changesNothing(req) {
		return t.next.RoundTrip(req)
	}
	// A RoundTripper owns the body, refused or not.
	if req.Body != nil {
		_ = req.Body.Close()
	}
	return nil, ErrDryRun
}

// reviews are the resources whose POST asks a question and stores nothing.
var reviews = []string{
	"selfsubjectaccessreviews",
	"selfsubjectrulesreviews",
	"selfsubjectreviews",
	"subjectaccessreviews",
	"localsubjectaccessreviews",
}

func changesNothing(req *http.Request) bool {
	parts := strings.Split(strings.Trim(req.URL.Path, "/"), "/")
	last := parts[len(parts)-1]

	// A stream into a container, whatever the method: the websocket form of
	// exec is a GET, and the upgrade headers are added inside this transport,
	// so the path is what there is to go by.
	if len(parts) >= 3 && parts[len(parts)-3] == "pods" &&
		(last == "exec" || last == "attach" || last == "portforward") {
		return false
	}
	if req.Header.Get("Upgrade") != "" {
		return false
	}

	asked := slices.Equal(req.URL.Query()["dryRun"], []string{metav1.DryRunAll})

	switch req.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	case http.MethodPost:
		if slices.Contains(reviews, last) &&
			(strings.HasPrefix(req.URL.Path, "/apis/authorization.k8s.io/") ||
				strings.HasPrefix(req.URL.Path, "/apis/authentication.k8s.io/")) {
			return true
		}
		if last == "eviction" {
			// An eviction carries its options in the body.
			dryRun, _ := bodyDryRun(req, true)
			return asked || dryRun
		}
		return asked
	case http.MethodDelete:
		// The server reads a delete's options from the body when there is one
		// and ignores the query then, so the body decides.
		dryRun, empty := bodyDryRun(req, false)
		if empty {
			return asked
		}
		return dryRun
	default:
		return asked
	}
}

// bodyDryRun reports whether the DeleteOptions in the body -- on their own, or
// inside an eviction -- ask for DryRun=All, and whether there is no body at
// all. It reads a copy, so the request can still be sent. A body it cannot read
// does not ask.
func bodyDryRun(req *http.Request, eviction bool) (dryRun, empty bool) {
	if req.Body == nil || req.Body == http.NoBody {
		return false, true
	}
	if req.GetBody == nil {
		return false, false
	}
	body, err := req.GetBody()
	if err != nil {
		return false, false
	}
	defer body.Close() //nolint:errcheck // a copy that was only read
	raw, err := io.ReadAll(body)
	if err != nil {
		return false, false
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return false, true
	}

	var options metav1.DeleteOptions
	if eviction {
		var wrapper struct {
			DeleteOptions *metav1.DeleteOptions `json:"deleteOptions"`
		}
		if json.Unmarshal(raw, &wrapper) != nil || wrapper.DeleteOptions == nil {
			return false, false
		}
		options = *wrapper.DeleteOptions
	} else if json.Unmarshal(raw, &options) != nil {
		return false, false
	}
	return slices.Equal(options.DryRun, []string{metav1.DryRunAll}), false
}
