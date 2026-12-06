// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package imagefactory

import (
	"context"
	"fmt"
	"net/http"
)

// ProbeBuildable reports whether a created schematic can actually be built for
// a specific Talos version and architecture.
//
// It exists because creation is not validation: the Factory accepts a schematic
// referencing an extension that does not exist, assigns it an id, and only
// refuses when an image is asked for. Verified against the live Factory -- a
// schematic naming a non-existent extension returns 400 on its ISO URL while a
// well-formed one returns 200.
//
// A nil error is the only thing that may be reported to an operator as
// "usable". ErrSchematicNotBuildable means the Factory answered and refused;
// ErrUpstreamUnavailable means it did not answer, which is not the same
// statement and must not be shown as a bad schematic.
func (c *Client) ProbeBuildable(ctx context.Context, id, talosVersion string, arch Arch) error {
	// The ISO is probed rather than the installer because the ISO receives the
	// full customization -- kernel arguments and META included -- so it is the
	// asset whose failure covers the most of a schematic. The URL comes from
	// ISOURL rather than being built here, so the probe cannot address a
	// different asset than the one the operator is later handed, and the
	// request validation is the same one in both places.
	u, err := ISOURL(c.BaseURL(), AssetRequest{
		SchematicID: id,
		Version:     talosVersion,
		Arch:        arch,
		Platform:    PlatformMetal,
	})
	if err != nil {
		return err
	}

	// classProbe, named here rather than chosen inside probeStatus: this
	// request makes the Factory build a ~335MB image synchronously and is
	// bounded by ProbeTimeout, while the same helper's other caller asks a
	// registry for a manifest and is bounded by ManifestTimeout. A helper that
	// picked one of them would be deciding which workload it was serving.
	status, err := c.probeStatus(ctx, http.MethodHead, u, nil, classProbe)
	if err != nil {
		return err
	}
	if status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented {
		// Some caches in front of a Factory answer HEAD with a refusal. A
		// single-byte ranged GET asks the same question without downloading an
		// ISO to find out.
		//
		// It takes a fresh probe budget rather than sharing the first one,
		// because it is a second question and the first one was answered
		// quickly by construction: this branch is reached only on a 405 or a
		// 501, which is an answer, never a budget expiring. The route deadline
		// above is what bounds the pair; see CreateRouteBudget.
		status, err = c.probeStatus(ctx, http.MethodGet, u, http.Header{"Range": []string{"bytes=0-0"}}, classProbe)
		if err != nil {
			return err
		}
	}

	switch {
	case status/100 == 2:
		return nil
	case registryRefused(status):
		// The Factory answered and refused. That is a statement about the
		// schematic, and it is the only thing that may be reported as one.
		return fmt.Errorf("%w: %s at %s/%s answered HTTP %d", ErrSchematicNotBuildable, id, talosVersion, arch, status)
	default:
		// The Factory did not answer the question that was asked. That says
		// nothing about the schematic, and showing it as a bad schematic would
		// send an operator to fix something that is not broken.
		return fmt.Errorf("%w: probing %s at %s/%s answered HTTP %d", ErrUpstreamUnavailable, id, talosVersion, arch, status)
	}
}

// registryRefused reports whether a status is the Factory or the registry
// answering *about this schematic* rather than declining to answer *us*. It is
// this package's only statement of that taxonomy; both classification sites
// call it rather than restating it, because restating it is how they once came
// to classify the same status differently.
//
// 400 and 404 are answers. A 404 is "no manifest under that name", and a 400 is
// what the Factory returns when an extension the schematic names is not
// available at the requested version -- observed live against factory.talos.dev
// for both an all-zeros schematic id (404) and a nonsense repository name (400).
// Both are reproducible and neither is changed by asking again, so they are the
// only two statuses that may be reported to an operator as a bad schematic.
//
// Everything else is the upstream declining. A 401 is an authentication
// challenge, a 403 a policy refusal and a 429 a rate limit; all three are about
// the caller, and 5xx is about the upstream. factory.talos.dev is known to
// throttle -- it has been seen doing so without an HTTP response at all -- and
// the probe verdict is written once at creation with no re-probe path, so a 429
// filed as ErrSchematicNotBuildable becomes a permanent, unclearable accusation
// against a schematic nothing found fault with.
//
// The cost of putting those statuses on the retryable side is that fewer
// answers stamp a verdict, so more records end creation unprobed. That is the
// correct classification, and the size of the resulting unprobed population is
// an open question of its own (there is no re-probe yet) -- not a reason to
// widen what counts as a refusal.
func registryRefused(status int) bool {
	return status == http.StatusBadRequest || status == http.StatusNotFound
}

// probeStatus issues one request and returns its status code, discarding the
// body. The body of an image asset is an ISO; nothing here wants it.
//
// The budget class is a parameter and never a choice made in here. This helper
// serves two workloads with two different derivations -- ProbeBuildable's ISO
// probe and resolveInstallerRepo's registry manifest GET -- so the caller that
// knows which one it means is the one that says so.
func (c *Client) probeStatus(ctx context.Context, method, u string, header http.Header, class budgetClass) (int, error) {
	callCtx, cancel := c.withBudget(ctx, class)
	defer cancel()

	req, err := http.NewRequestWithContext(callCtx, method, u, nil)
	if err != nil {
		return 0, fmt.Errorf("imagefactory: build request: %w", err)
	}
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}

	// The other of the two places in this package that reach http.Client.Do.
	// Checked on callCtx rather than on req.Context(): the two are the same
	// value -- NewRequestWithContext stores exactly what it is given -- and
	// contextcheck reads the accessor as a context appearing from nowhere.
	if err := requireDeadline(callCtx); err != nil {
		return 0, fmt.Errorf("%w: %s %s", err, method, req.URL.Path)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%w: %s %s: %w", ErrUpstreamUnavailable, method, req.URL.Path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode, nil
}
