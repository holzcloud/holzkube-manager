// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package imagefactory_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/holzcloud/holzkube-manager/internal/imagefactory"
)

// fakeHost is the host:port half of the fake's URL, which is what an OCI
// reference derived from it must carry. Against the public Factory this is
// factory.talos.dev; deriving it from the client's own base URL is what makes
// a private Factory deployment produce references to itself.
func fakeHost(t *testing.T, url string) string {
	t.Helper()
	host := strings.TrimPrefix(strings.TrimPrefix(url, "http://"), "https://")
	if host == "" || host == url && strings.Contains(url, "://") {
		t.Fatalf("cannot derive a host from %q", url)
	}
	return host
}

func installerRequest(version string) imagefactory.AssetRequest {
	return imagefactory.AssetRequest{
		SchematicID: schematicA,
		Version:     version,
		Arch:        imagefactory.ArchAMD64,
		Platform:    imagefactory.PlatformMetal,
	}
}

// TestInstallerImageResolvesThePlatformPrefixedName is the happy path: the name
// is proven against the registry manifest, and the modern, platform prefixed
// repository is the one returned when it answers.
func TestInstallerImageResolvesThePlatformPrefixedName(t *testing.T) {
	fake := newFakeFactory(t)
	client := newClient(t, fake.URL)

	ref, _, err := client.InstallerImage(t.Context(), installerRequest(installerModernVersion))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := fakeHost(t, fake.URL) + "/metal-installer/" + schematicA + ":" + installerModernVersion
	if ref != want {
		t.Errorf("ref  = %s\nwant = %s", ref, want)
	}
	if n := fake.count("GET /v2/metal-installer/manifests/" + installerModernVersion); n != 1 {
		t.Errorf("platform-prefixed manifest requests = %d, want 1", n)
	}
}

// TestInstallerImageFallsBackToTheLegacyName covers the finding that the
// repository name is version-dependent, and a version where only the legacy
// name resolves must yield the legacy name rather than an error.
func TestInstallerImageFallsBackToTheLegacyName(t *testing.T) {
	fake := newFakeFactory(t)
	client := newClient(t, fake.URL)

	ref, _, err := client.InstallerImage(t.Context(), installerRequest(installerLegacyVersion))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := fakeHost(t, fake.URL) + "/installer/" + schematicA + ":" + installerLegacyVersion
	if ref != want {
		t.Errorf("ref  = %s\nwant = %s", ref, want)
	}
	if n := fake.count("GET /v2/metal-installer/manifests/" + installerLegacyVersion); n != 1 {
		t.Errorf("the platform-prefixed name was tried %d times, want 1 -- it must be tried first", n)
	}
	if n := fake.count("GET /v2/installer/manifests/" + installerLegacyVersion); n != 1 {
		t.Errorf("legacy manifest requests = %d, want 1", n)
	}
}

// TestInstallerImageRefusesWhenNeitherAnswers is the whole reason this function
// issues a request at all. The reference it returns is consumed by the upgrade
// RPC, and a guessed one produces an upgrade that reports success while
// dropping every system extension.
func TestInstallerImageRefusesWhenNeitherAnswers(t *testing.T) {
	fake := newFakeFactory(t)
	client := newClient(t, fake.URL)

	ref, _, err := client.InstallerImage(t.Context(), installerRequest(installerBrokenVersion))
	if err == nil {
		t.Fatalf("no error, and it produced the reference %q", ref)
	}
	if ref != "" {
		t.Errorf("a refusal still returned a reference: %q", ref)
	}
	if !errors.Is(err, imagefactory.ErrSchematicNotBuildable) {
		t.Errorf("error = %v, want ErrSchematicNotBuildable -- the registry answered and refused", err)
	}
	if !strings.Contains(err.Error(), "metal-installer") || !strings.Contains(err.Error(), "installer") {
		t.Errorf("the refusal does not name the repositories it tried: %v", err)
	}
}

// TestInstallerImageSeparatesAnUnreachableRegistryFromARefusal keeps the two
// verdicts apart for the same reason ProbeBuildable does: a registry that did
// not answer has said nothing about the schematic, and reporting it as a
// refusal sends an operator to fix something that is not broken.
func TestInstallerImageSeparatesAnUnreachableRegistryFromARefusal(t *testing.T) {
	fake := newFakeFactory(t)
	fake.setManifestStatus(500)
	client := newClient(t, fake.URL)

	_, _, err := client.InstallerImage(t.Context(), installerRequest(installerModernVersion))
	if !errors.Is(err, imagefactory.ErrUpstreamUnavailable) {
		t.Fatalf("error = %v, want ErrUpstreamUnavailable", err)
	}
	if errors.Is(err, imagefactory.ErrSchematicNotBuildable) {
		t.Error("a registry that did not answer was reported as a schematic that cannot be built")
	}
}

// TestInstallerImageCachesPerTalosVersion pins the cache: without it the
// resolver issues a registry request per asset request. The key is the Talos
// version because that is what the name depends on, so a second schematic at a
// resolved version costs nothing and a second version costs one request.
func TestInstallerImageCachesPerTalosVersion(t *testing.T) {
	fake := newFakeFactory(t)
	client := newClient(t, fake.URL)

	for range 2 {
		if _, _, err := client.InstallerImage(t.Context(), installerRequest(installerModernVersion)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if n := fake.count("GET /v2/metal-installer/manifests/" + installerModernVersion); n != 1 {
		t.Errorf("two calls at one version issued %d manifest requests, want 1", n)
	}

	if _, _, err := client.InstallerImage(t.Context(), installerRequest(installerLegacyVersion)); err != nil {
		t.Fatalf("second version: %v", err)
	}
	if n := fake.count("GET /v2/metal-installer/manifests/" + installerLegacyVersion); n != 1 {
		t.Errorf("a second version issued %d manifest requests, want 1", n)
	}
}

// TestInstallerImageDoesNotCacheAFailure keeps a transient registry outage from
// being remembered as a permanent verdict. The cache exists to spare requests,
// not to freeze an answer that was never obtained.
func TestInstallerImageDoesNotCacheAFailure(t *testing.T) {
	fake := newFakeFactory(t)
	fake.setManifestStatus(503)
	client := newClient(t, fake.URL)

	if _, _, err := client.InstallerImage(t.Context(), installerRequest(installerModernVersion)); err == nil {
		t.Fatal("the unreachable registry produced no error")
	}

	fake.setManifestStatus(0)
	ref, _, err := client.InstallerImage(t.Context(), installerRequest(installerModernVersion))
	if err != nil {
		t.Fatalf("after the registry recovered: %v", err)
	}
	if !strings.Contains(ref, "/metal-installer/") {
		t.Errorf("ref = %s, want the platform-prefixed repository", ref)
	}
}

// TestInstallerImageValidatesItsRequest stops an unchecked value reaching a
// registry path, for the reason client.go already argues about version and id
// segments: rejecting the shape is checkable, escaping at every call site is
// not.
func TestInstallerImageValidatesItsRequest(t *testing.T) {
	fake := newFakeFactory(t)
	client := newClient(t, fake.URL)

	cases := map[string]imagefactory.AssetRequest{
		"bad schematic id": {SchematicID: "../etc", Version: installerModernVersion, Arch: imagefactory.ArchAMD64, Platform: imagefactory.PlatformMetal},
		"bad version":      {SchematicID: schematicA, Version: "latest", Arch: imagefactory.ArchAMD64, Platform: imagefactory.PlatformMetal},
		"bad architecture": {SchematicID: schematicA, Version: installerModernVersion, Arch: imagefactory.Arch("riscv64"), Platform: imagefactory.PlatformMetal},
		"bad platform":     {SchematicID: schematicA, Version: installerModernVersion, Arch: imagefactory.ArchAMD64, Platform: imagefactory.Platform("toaster")},
	}

	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			if ref, _, err := client.InstallerImage(t.Context(), req); err == nil {
				t.Fatalf("accepted and produced %q", ref)
			}
		})
	}
	if n := fake.count("GET /v2/metal-installer/manifests/" + installerModernVersion); n != 0 {
		t.Errorf("an invalid request still reached the registry %d times", n)
	}
}

// secureBootInstallerRequest is installerRequest with the SecureBoot flag set,
// so the two variants differ in exactly the field under test and nothing else.
func secureBootInstallerRequest(version string) imagefactory.AssetRequest {
	r := installerRequest(version)
	r.SecureBoot = true
	return r
}

// TestInstallerImageResolvesTheSecureBootName closes the SecureBoot gap.
// SecureBoot is not a property the schematic carries into its installer: the
// repository name is the switch, and at v1.13.9 the same schematic resolves to
// two different image digests under the SecureBoot and the ordinary name.
func TestInstallerImageResolvesTheSecureBootName(t *testing.T) {
	fake := newFakeFactory(t)
	client := newClient(t, fake.URL)

	ref, _, err := client.InstallerImage(t.Context(), secureBootInstallerRequest(installerModernVersion))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := fakeHost(t, fake.URL) + "/metal-installer-secureboot/" + schematicA + ":" + installerModernVersion
	if ref != want {
		t.Errorf("ref  = %s\nwant = %s", ref, want)
	}
	if n := fake.count("GET /v2/metal-installer-secureboot/manifests/" + installerModernVersion); n != 1 {
		t.Errorf("platform-prefixed SecureBoot manifest requests = %d, want 1", n)
	}
	if n := fake.count("GET /v2/metal-installer/manifests/" + installerModernVersion); n != 0 {
		t.Errorf("a SecureBoot request asked the ordinary repository %d times, want 0", n)
	}
}

// TestInstallerImageFallsBackToTheLegacySecureBootName gives the SecureBoot
// pair the same ordered fallback the ordinary pair already has: upstream's
// registry frontend parses installer-secureboot as the legacy form of
// metal-installer-secureboot.
func TestInstallerImageFallsBackToTheLegacySecureBootName(t *testing.T) {
	fake := newFakeFactory(t)
	client := newClient(t, fake.URL)

	ref, _, err := client.InstallerImage(t.Context(), secureBootInstallerRequest(installerLegacyVersion))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := fakeHost(t, fake.URL) + "/installer-secureboot/" + schematicA + ":" + installerLegacyVersion
	if ref != want {
		t.Errorf("ref  = %s\nwant = %s", ref, want)
	}
	if n := fake.count("GET /v2/metal-installer-secureboot/manifests/" + installerLegacyVersion); n != 1 {
		t.Errorf("the platform-prefixed SecureBoot name was tried %d times, want 1 -- it must be tried first", n)
	}
	if n := fake.count("GET /v2/installer-secureboot/manifests/" + installerLegacyVersion); n != 1 {
		t.Errorf("legacy SecureBoot manifest requests = %d, want 1", n)
	}
}

// TestInstallerImageRefusesRatherThanSubstitutingTheOrdinaryInstaller is a
// deliberate behaviour. At a version where neither SecureBoot name answers the
// request is refused with no reference, because handing back the ordinary
// installer is exactly the ISO/installer drift this test exists to stop -- the
// ordinary installer does not produce a SecureBoot node.
func TestInstallerImageRefusesRatherThanSubstitutingTheOrdinaryInstaller(t *testing.T) {
	fake := newFakeFactory(t)
	client := newClient(t, fake.URL)

	ref, _, err := client.InstallerImage(t.Context(), secureBootInstallerRequest(installerNoSecureBootVersion))
	if err == nil {
		t.Fatalf("no error, and it produced the reference %q", ref)
	}
	if ref != "" {
		t.Errorf("a refusal still returned a reference: %q", ref)
	}
	if !errors.Is(err, imagefactory.ErrSchematicNotBuildable) {
		t.Errorf("error = %v, want ErrSchematicNotBuildable -- the registry answered and refused", err)
	}
	if !strings.Contains(err.Error(), "metal-installer-secureboot") || !strings.Contains(err.Error(), "installer-secureboot") {
		t.Errorf("the refusal does not name the SecureBoot repositories it tried: %v", err)
	}
	// The load-bearing half: the ordinary names were never even asked about, so
	// no later change can quietly reintroduce the substitution.
	for _, repo := range []string{"metal-installer", "installer"} {
		if n := fake.count("GET /v2/" + repo + "/manifests/" + installerNoSecureBootVersion); n != 0 {
			t.Errorf("a SecureBoot request fell back to %q %d times, want 0", repo, n)
		}
	}
}

// TestInstallerImageCachesSecureBootSeparately pins the cache key. It is what
// makes a second request a second question; without the SecureBoot selection in
// it, the second resolution returns the first one's answer and nothing else in
// the codebase would notice.
func TestInstallerImageCachesSecureBootSeparately(t *testing.T) {
	fake := newFakeFactory(t)
	client := newClient(t, fake.URL)

	plain, _, err := client.InstallerImage(t.Context(), installerRequest(installerModernVersion))
	if err != nil {
		t.Fatalf("without SecureBoot: %v", err)
	}
	secure, _, err := client.InstallerImage(t.Context(), secureBootInstallerRequest(installerModernVersion))
	if err != nil {
		t.Fatalf("with SecureBoot: %v", err)
	}

	if plain == secure {
		t.Fatalf("both requests resolved to %s; the SecureBoot flag is not in the cache key", plain)
	}
	if n := fake.count("GET /v2/metal-installer/manifests/" + installerModernVersion); n != 1 {
		t.Errorf("ordinary manifest resolutions = %d, want 1", n)
	}
	if n := fake.count("GET /v2/metal-installer-secureboot/manifests/" + installerModernVersion); n != 1 {
		t.Errorf("SecureBoot manifest resolutions = %d, want 1", n)
	}

	// And each variant still costs one resolution, not one per call.
	for range 2 {
		if _, _, err := client.InstallerImage(t.Context(), secureBootInstallerRequest(installerModernVersion)); err != nil {
			t.Fatalf("repeat SecureBoot resolution: %v", err)
		}
	}
	if n := fake.count("GET /v2/metal-installer-secureboot/manifests/" + installerModernVersion); n != 1 {
		t.Errorf("repeated SecureBoot requests issued %d manifest requests, want 1", n)
	}
}

// TestResolveInstallerRepoClassifiesEveryRegistryAnswer is the mirror of
// TestProbeBuildableClassifiesEveryRegistryAnswer, driven through the manifest
// answer rather than the ISO answer and asserted against the same table. The
// two are what keeps them agreeing: one taxonomy, stated once in probe.go,
// reached from both classification sites.
func TestResolveInstallerRepoClassifiesEveryRegistryAnswer(t *testing.T) {
	for _, answer := range registryAnswerTable {
		t.Run(answer.name(), func(t *testing.T) {
			fake := newFakeFactory(t)
			fake.setManifestStatus(answer.status)
			client := newClient(t, fake.URL)

			ref, _, err := client.InstallerImage(t.Context(), installerRequest(installerModernVersion))

			want := answer.wantErr()
			if want == nil {
				if err != nil {
					t.Fatalf("HTTP %d produced %v, want a resolved reference (%s)", answer.status, err, answer.why)
				}
				return
			}
			if !errors.Is(err, want) {
				t.Fatalf("HTTP %d produced %v, want %v (%s) -- the two classification sites disagree",
					answer.status, err, want, answer.why)
			}
			if ref != "" {
				t.Errorf("HTTP %d still produced the reference %q", answer.status, ref)
			}
			other := imagefactory.ErrUpstreamUnavailable
			if errors.Is(want, imagefactory.ErrUpstreamUnavailable) {
				other = imagefactory.ErrSchematicNotBuildable
			}
			if errors.Is(err, other) {
				t.Errorf("HTTP %d produced an error that is also %v", answer.status, other)
			}
			if !strings.Contains(err.Error(), answer.name()) {
				t.Errorf("the error does not carry the status the registry answered (%d): %v", answer.status, err)
			}
		})
	}
}

// TestInstallerImageTreatsAnAllBadRequestCandidateSetAsARefusal is the row the
// old classification made unreachable. Before the shared predicate, one non-404
// 4xx set refusedAll to false permanently, so a candidate set answering 400
// throughout produced ErrUpstreamUnavailable and told the operator to retry
// something that would never succeed.
func TestInstallerImageTreatsAnAllBadRequestCandidateSetAsARefusal(t *testing.T) {
	fake := newFakeFactory(t)
	fake.setManifestStatus(400)
	client := newClient(t, fake.URL)

	ref, _, err := client.InstallerImage(t.Context(), installerRequest(installerModernVersion))
	if !errors.Is(err, imagefactory.ErrSchematicNotBuildable) {
		t.Fatalf("err = %v, want ErrSchematicNotBuildable", err)
	}
	if ref != "" {
		t.Errorf("a refusal still returned a reference: %q", ref)
	}
	if !strings.Contains(err.Error(), "400") {
		t.Errorf("the refusal does not name what the candidates answered: %v", err)
	}
}

// The cases below cover the matrix cell that had never been coverable: the
// platform-prefixed candidate is silent at the transport level and the legacy
// candidate answers 2xx. Before fake_test.go's setRepoUnreachable knob the fake
// could only produce answers, and "the registry did not answer" is precisely
// the state this whole group is about.

// TestInstallerImageWarnsWhenThePreferredNameWasNeverRuledOut is the silent
// fallback's core case. A transport failure on the preferred candidate is not a
// refusal: the name was unheard, not ruled out, so the reference reached past
// it is usable but provisional and must say so on the answer that carries it.
func TestInstallerImageWarnsWhenThePreferredNameWasNeverRuledOut(t *testing.T) {
	fake := newFakeFactory(t)
	fake.setRepoUnreachable("metal-installer")
	client := newClient(t, fake.URL)

	ref, warnings, err := client.InstallerImage(t.Context(), installerRequest(installerModernVersion))
	if err != nil {
		t.Fatalf("the fallback produced an error rather than a warning: %v", err)
	}

	want := fakeHost(t, fake.URL) + "/installer/" + schematicA + ":" + installerModernVersion
	if ref != want {
		t.Errorf("ref  = %s\nwant = %s", ref, want)
	}
	if len(warnings) != 1 {
		t.Fatalf("got %d warnings, want exactly 1: %+v", len(warnings), warnings)
	}

	w := warnings[0]
	if w.Code != imagefactory.WarningInstallerRepoFallbackUnverified {
		t.Errorf("code = %q, want %q", w.Code, imagefactory.WarningInstallerRepoFallbackUnverified)
	}
	if !strings.Contains(w.Detail, "metal-installer") {
		t.Errorf("the warning does not name the repository that never answered: %q", w.Detail)
	}
	if !strings.Contains(w.Detail, installerModernVersion) {
		t.Errorf("the warning does not name the version: %q", w.Detail)
	}
	// Why the registry did not answer, in words. Without it an operator reading
	// the warning cannot tell a throttled registry from a broken one.
	if !strings.Contains(w.Detail, "registry") {
		t.Errorf("the warning does not say why the preferred repository did not answer: %q", w.Detail)
	}

	// And not in Go's words. This detail is long-lived in a way an error
	// returned from a call is not: it rides every cached answer for this key
	// until the entry is re-questioned, so it is read long after the moment it
	// describes -- with a resolved IP address in it that stopped being true
	// somewhere in between.
	for _, leak := range []string{"dial tcp", "Get \"", "x509:", "*net."} {
		if strings.Contains(w.Detail, leak) {
			t.Errorf("the warning carries %q, which is net/http's account and not the operator's: %q",
				leak, w.Detail)
		}
	}
}

// TestRegistryReasonSaysWhyRatherThanHow covers the mapping itself.
//
// Going through InstallerImage for each of these would mean a fake registry
// that can fail in five different transport-level ways, which is a test about
// the fake. The function takes an error and returns a sentence, so it is asked
// directly.
func TestRegistryReasonSaysWhyRatherThanHow(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"refused": {
			err:  &url.Error{Op: "Get", URL: "https://ghcr.io/v2/x", Err: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}},
			want: "refused the connection",
		},
		"reset": {
			err:  &url.Error{Op: "Get", URL: "https://ghcr.io/v2/x", Err: &net.OpError{Op: "read", Err: syscall.ECONNRESET}},
			want: "closed the connection without replying",
		},
		"eof": {
			err:  &url.Error{Op: "Get", URL: "https://ghcr.io/v2/x", Err: io.EOF},
			want: "throttling",
		},
		"dns": {
			err:  &url.Error{Op: "Get", URL: "https://nope.example/v2/x", Err: &net.DNSError{Err: "no such host", Name: "nope.example"}},
			want: "host name could not be resolved",
		},
		"deadline": {
			err:  fmt.Errorf("Get %q: %w", "https://ghcr.io/v2/x", context.DeadlineExceeded),
			want: "ran out of time",
		},
		"tls": {
			err:  &url.Error{Op: "Get", URL: "https://ghcr.io/v2/x", Err: errors.New("tls: failed to verify certificate: x509: certificate signed by unknown authority")},
			want: "TLS certificate was not accepted",
		},
		"nothing recognisable": {
			err:  errors.New("something nobody has classified"),
			want: "connection to the registry failed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got := imagefactory.RegistryReason(tc.err)
			if !strings.Contains(got, tc.want) {
				t.Errorf("RegistryReason = %q, want it to contain %q", got, tc.want)
			}
			for _, leak := range []string{"dial tcp", "x509:", "Get \"", "syscall"} {
				if strings.Contains(got, leak) {
					t.Errorf("RegistryReason leaked %q into an operator-facing sentence: %q", leak, got)
				}
			}
		})
	}
}

// TestInstallerImageReQuestionsAProvisionalAnswer is the assertion that the
// answer is not frozen for the life of the process, which is the divergence
// once observed across two processes.
//
// Its second half is the load-bearing one: the re-question asks *only* the
// candidate that was never ruled out. The candidate that answered is already in
// hand, so re-asking it learns nothing -- and asking it anyway would put the 2
// x DefaultTimeout = 60.000s composition that equals writeTimeout onto the warm
// path once per interval, on a route that was answering from cache in 218us.
// That is the exact shape a 502 was once recorded at.
func TestInstallerImageReQuestionsAProvisionalAnswer(t *testing.T) {
	fake := newFakeFactory(t)
	fake.setRepoUnreachable("metal-installer")
	client := newClientWithRetryInterval(t, fake.URL, 0)
	req := installerRequest(installerModernVersion)

	if _, warnings, err := client.InstallerImage(t.Context(), req); err != nil || len(warnings) != 1 {
		t.Fatalf("first call: err = %v, warnings = %+v", err, warnings)
	}

	ref, warnings, err := client.InstallerImage(t.Context(), req)
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	if !strings.Contains(ref, "/installer/") {
		t.Errorf("ref = %s, want the legacy repository", ref)
	}
	if len(warnings) != 1 || warnings[0].Code != imagefactory.WarningInstallerRepoFallbackUnverified {
		t.Errorf("the answer served after a re-question dropped its warning: %+v", warnings)
	}

	if n := fake.count("GET /v2/metal-installer/manifests/" + installerModernVersion); n != 2 {
		t.Errorf("the never-ruled-out candidate was asked %d times across two calls, want 2 -- "+
			"a stale provisional entry must be re-questioned", n)
	}
	// The narrowing gate. If this reads 2 the re-question is walking the whole
	// candidate list and costs 2 x DefaultTimeout rather than 1.
	if n := fake.count("GET /v2/installer/manifests/" + installerModernVersion); n != 1 {
		t.Errorf("the candidate that already answered was asked %d times, want 1 -- "+
			"a re-question must ask only the candidates that were never ruled out, or it "+
			"composes to 2 x DefaultTimeout = 60.000s against a 60s writeTimeout", n)
	}
}

// TestInstallerImageServesAProvisionalAnswerFromTheCacheWithinTheInterval is
// the other half of the trade-off. The obvious remedy -- never remember a name
// reached past silence -- makes every subsequent request re-pay the silent
// candidate's client timeout on the one route whose worst case already equals
// the response budget, so the operator would see neither the reference nor the
// warning that exists to show them.
func TestInstallerImageServesAProvisionalAnswerFromTheCacheWithinTheInterval(t *testing.T) {
	fake := newFakeFactory(t)
	fake.setRepoUnreachable("metal-installer")
	client := newClient(t, fake.URL) // production interval
	req := installerRequest(installerModernVersion)

	for i := range 2 {
		_, warnings, err := client.InstallerImage(t.Context(), req)
		if err != nil {
			t.Fatalf("call %d: %v", i+1, err)
		}
		if len(warnings) != 1 {
			t.Fatalf("call %d served %d warnings, want 1 -- being remembered must not make a "+
				"provisional answer silent", i+1, len(warnings))
		}
	}

	if n := fake.count("GET /v2/metal-installer/manifests/" + installerModernVersion); n != 1 {
		t.Errorf("the silent candidate was asked %d times, want 1 -- inside the interval its "+
			"client timeout is paid once, not once per request", n)
	}
	if n := fake.count("GET /v2/installer/manifests/" + installerModernVersion); n != 1 {
		t.Errorf("the answering candidate was asked %d times, want 1", n)
	}
}

// TestInstallerImageRetainsAProvisionalAnswerWhenTheReQuestionFails is the case
// the cache exists to protect, and the obvious implementation regresses it.
// Evicting a provisional entry whose re-question fails turns a throttled
// registry into a 502 on the assets route one interval after the throttling
// starts, for an operator who was being served a usable reference a moment
// earlier -- the hard-error behaviour that was deliberately ruled out.
func TestInstallerImageRetainsAProvisionalAnswerWhenTheReQuestionFails(t *testing.T) {
	fake := newFakeFactory(t)
	fake.setRepoUnreachable("metal-installer")
	client := newClientWithRetryInterval(t, fake.URL, 0)
	req := installerRequest(installerModernVersion)

	if _, _, err := client.InstallerImage(t.Context(), req); err != nil {
		t.Fatalf("first call: %v", err)
	}
	before, ok := client.InstallerRepoEntryForTest(req)
	if !ok {
		t.Fatal("the provisional answer was not remembered at all")
	}

	// Over-provocation: the candidate that answered goes silent too. It must
	// not matter, because it is not asked.
	fake.setRepoUnreachable("installer")

	ref, warnings, err := client.InstallerImage(t.Context(), req)
	if err != nil {
		t.Fatalf("a failed re-question returned an error rather than the answer already in "+
			"hand: %v", err)
	}
	if !strings.Contains(ref, "/installer/") {
		t.Errorf("ref = %q, want the retained legacy reference", ref)
	}
	if len(warnings) != 1 || warnings[0].Code != imagefactory.WarningInstallerRepoFallbackUnverified {
		t.Errorf("the retained answer lost its warning: %+v", warnings)
	}
	if n := fake.count("GET /v2/installer/manifests/" + installerModernVersion); n != 1 {
		t.Errorf("the candidate that answered was asked %d times, want 1 -- it is not part of "+
			"a re-question", n)
	}

	// Re-stamped, not left stale: the cadence is one interval after the failed
	// re-question, not one interval after the original resolution. Asserted
	// through the entry itself, because at interval zero the re-stamped entry is
	// stale again immediately -- a third call re-questions candidate 1 by design
	// and its counter reads 3. The property under test is the cadence, not the
	// clock, and not a suppressed call.
	after, ok := client.InstallerRepoEntryForTest(req)
	if !ok {
		t.Fatal("the failed re-question evicted the entry")
	}
	if !after.WrittenAt.After(before.WrittenAt) {
		t.Errorf("the entry's timestamp was left at %s after a failed re-question completed; "+
			"leaving it stale makes every subsequent call re-question and re-pays the silent "+
			"candidate's timeout per request", before.WrittenAt)
	}
	if after.Repo != before.Repo {
		t.Errorf("repo = %q, want the retained %q", after.Repo, before.Repo)
	}
	if len(after.Unresolved) != 1 || after.Unresolved[0] != "metal-installer" {
		t.Errorf("unresolved = %v, want the same single name so the next re-question asks it "+
			"and nothing else", after.Unresolved)
	}
	if after.WarningCode != imagefactory.WarningInstallerRepoFallbackUnverified {
		t.Errorf("warning code = %q, want the original warning unchanged", after.WarningCode)
	}
}

// TestInstallerImagePromotesAProvisionalAnswerWhenTheReQuestionIsRefused is the
// question the warning asked, finally answered. A refusal rules the preferred
// name out, which is the one thing the warning ever claimed had not happened,
// so the entry keeps its name, drops its warning and stops expiring.
func TestInstallerImagePromotesAProvisionalAnswerWhenTheReQuestionIsRefused(t *testing.T) {
	fake := newFakeFactory(t)
	fake.setRepoUnreachable("metal-installer")
	client := newClientWithRetryInterval(t, fake.URL, 0)
	req := installerRequest(installerLegacyVersion)

	if _, warnings, err := client.InstallerImage(t.Context(), req); err != nil || len(warnings) != 1 {
		t.Fatalf("first call: err = %v, warnings = %+v", err, warnings)
	}

	// The registry comes back and says no: at installerLegacyVersion the
	// platform-prefixed name does not resolve, so it answers 404.
	fake.setRepoReachable("metal-installer")

	ref, warnings, err := client.InstallerImage(t.Context(), req)
	if err != nil {
		t.Fatalf("second call: %v", err)
	}
	want := fakeHost(t, fake.URL) + "/installer/" + schematicA + ":" + installerLegacyVersion
	if ref != want {
		t.Errorf("ref  = %s\nwant = %s", ref, want)
	}
	if len(warnings) != 0 {
		t.Errorf("the preferred name is now ruled out and the warning should be gone: %+v", warnings)
	}
	if warnings == nil {
		t.Error("warnings is nil, which encodes as null")
	}

	metal := fake.count("GET /v2/metal-installer/manifests/" + installerLegacyVersion)
	legacy := fake.count("GET /v2/installer/manifests/" + installerLegacyVersion)

	// A proven entry never expires, so a third call asks nothing at all -- even
	// at interval zero. This is the contrast with the retained-provisional case.
	if _, _, err := client.InstallerImage(t.Context(), req); err != nil {
		t.Fatalf("third call: %v", err)
	}
	if n := fake.count("GET /v2/metal-installer/manifests/" + installerLegacyVersion); n != metal {
		t.Errorf("a promoted entry was re-questioned: %d manifest requests, want %d", n, metal)
	}
	if n := fake.count("GET /v2/installer/manifests/" + installerLegacyVersion); n != legacy {
		t.Errorf("a promoted entry re-asked the answering candidate: %d requests, want %d", n, legacy)
	}
}

// TestInstallerImageDoesNotCacheAResolutionWithNothingToFallBackOn keeps the
// retention rule narrow. Retaining applies to an entry that already exists; a
// first resolution that finds every candidate silent has no usable answer to
// keep, so it still fails and still caches nothing.
func TestInstallerImageDoesNotCacheAResolutionWithNothingToFallBackOn(t *testing.T) {
	fake := newFakeFactory(t)
	fake.setRepoUnreachable("metal-installer")
	fake.setRepoUnreachable("installer")
	client := newClient(t, fake.URL)
	req := installerRequest(installerModernVersion)

	ref, warnings, err := client.InstallerImage(t.Context(), req)
	if err == nil {
		t.Fatalf("no error, and it produced the reference %q", ref)
	}
	if !errors.Is(err, imagefactory.ErrUpstreamUnavailable) {
		t.Errorf("err = %v, want ErrUpstreamUnavailable -- nothing answered", err)
	}
	if ref != "" {
		t.Errorf("a failed resolution still returned a reference: %q", ref)
	}
	if warnings == nil {
		t.Error("warnings is nil, which encodes as null")
	}
	if _, ok := client.InstallerRepoEntryForTest(req); ok {
		t.Error("a failed first resolution was cached")
	}

	// And the recovery path is unchanged: the registry comes back, the answer
	// is proven, and nothing was frozen in between.
	fake.setRepoReachable("metal-installer")
	fake.setRepoReachable("installer")
	ref, warnings, err = client.InstallerImage(t.Context(), req)
	if err != nil {
		t.Fatalf("after the registry recovered: %v", err)
	}
	if !strings.Contains(ref, "/metal-installer/") {
		t.Errorf("ref = %s, want the platform-prefixed repository", ref)
	}
	if len(warnings) != 0 {
		t.Errorf("a proven resolution carried warnings: %+v", warnings)
	}
}

// TestInstallerImageProvenNameCarriesNoWarning is the mirror: when the
// preferred candidate answers, nothing was left unheard, so there is nothing to
// say and the slice is empty rather than nil.
func TestInstallerImageProvenNameCarriesNoWarning(t *testing.T) {
	fake := newFakeFactory(t)
	client := newClient(t, fake.URL)
	req := installerRequest(installerModernVersion)

	_, warnings, err := client.InstallerImage(t.Context(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if warnings == nil {
		t.Fatal("warnings is nil, which encodes as null -- that reads as 'the server did not check'")
	}
	if len(warnings) != 0 {
		t.Fatalf("a proven name produced %+v", warnings)
	}

	encoded, err := json.Marshal(warnings)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if string(encoded) != "[]" {
		t.Errorf("encoded as %s, want []", encoded)
	}

	entry, ok := client.InstallerRepoEntryForTest(req)
	if !ok {
		t.Fatal("the proven answer was not cached")
	}
	if len(entry.Unresolved) != 0 {
		t.Errorf("a proven entry records unresolved candidates %v, so it would expire", entry.Unresolved)
	}
}

// TestWithInstallerRepoRetryIntervalRejectsANegativeValue follows the register
// WithTimeout already uses. Zero is legal here and means "re-question on every
// call", which is what makes both branches drivable without a fake clock; a
// negative interval is not a shorter one, it is a mistake.
func TestWithInstallerRepoRetryIntervalRejectsANegativeValue(t *testing.T) {
	if _, err := imagefactory.New("https://factory.example",
		imagefactory.WithInstallerRepoRetryInterval(-time.Second)); err == nil {
		t.Fatal("a negative re-question interval was accepted")
	}
	if _, err := imagefactory.New("https://factory.example",
		imagefactory.WithInstallerRepoRetryInterval(0)); err != nil {
		t.Fatalf("zero must be legal: %v", err)
	}
}

// newClientWithRetryInterval builds a client whose provisional installer-repo
// entries expire after d. Options apply at construction, so a test that needs
// two different intervals needs two clients -- and a second client has a cold
// cache and cannot see the first one's entries.
func newClientWithRetryInterval(t *testing.T, baseURL string, d time.Duration) *imagefactory.Client {
	t.Helper()
	c, err := imagefactory.New(baseURL,
		imagefactory.WithInstallerRepoRetryInterval(d),
		imagefactory.WithTimeout(testBudget),
		imagefactory.WithProbeTimeout(testBudget),
		imagefactory.WithManifestTimeout(testBudget))
	if err != nil {
		t.Fatalf("New(%q): %v", baseURL, err)
	}
	return c
}

// candidateLatency is the per-candidate manifest latency the two cases below
// give the fake.
//
// The value is chosen against two opposite failure modes and it is worth saying
// which one each end avoids, because both would make the timing case a test that
// proves nothing.
//
// Too small and scheduling noise dominates the comparison: at a few
// milliseconds, goroutine start-up, the loopback round trip and the -race
// instrumentation are the same order of magnitude as the quantity under test, so
// a serial walk and a concurrent fan-out are separated by less than the run-to-run
// spread and the assertion becomes a coin toss.
//
// Too large and the package's test suite pays for it on every run for no extra
// signal -- the ratio being asserted is scale-free, so a second buys nothing a
// third of a second does not.
//
// 300ms is three orders of magnitude above the loopback round trip and well
// inside testBudget (5s), so neither the manifest budget nor the test's own
// runtime is a factor in what these cases measure.
const candidateLatency = 300 * time.Millisecond

// TestInstallerImageAsksEveryCandidateAtOnce is the timing half: a cold
// resolution behind a candidate that does not answer 2xx used to cost that
// candidate's whole wait before the second question was even asked.
//
// installerLegacyVersion is the version where the platform-prefixed name 404s
// and the legacy one answers, so the preferred candidate is genuinely walked
// past rather than short-circuited on. Both are given the same latency, so a
// serial walk costs two of them and a concurrent fan-out costs one.
//
// The assertion is a ratio and not a duration. A scheduler is not a stopwatch,
// so pinning an absolute elapsed time would make this flaky on a loaded machine;
// below 1.5 candidates' worth is unreachable for a serial walk (which needs 2.0)
// and generous for a concurrent one (which needs 1.0) at any machine speed.
func TestInstallerImageAsksEveryCandidateAtOnce(t *testing.T) {
	fake := newFakeFactory(t)
	fake.answerManifestAfter("metal-installer", candidateLatency)
	fake.answerManifestAfter("installer", candidateLatency)
	client := newClient(t, fake.URL)

	start := time.Now()
	ref, _, err := client.InstallerImage(t.Context(), installerRequest(installerLegacyVersion))
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(ref, "/installer/") {
		t.Fatalf("ref = %s, want the legacy repository -- this case rests on the preferred "+
			"candidate being walked past rather than answering", ref)
	}

	if limit := candidateLatency * 3 / 2; elapsed >= limit {
		t.Errorf("a two-candidate cold resolution took %s, want under %s.\n"+
			"Each candidate answers after %s, so %s is one candidate's wait plus half of "+
			"another; a serial walk costs two of them (%s) and cannot fit. The candidates "+
			"must be asked at the same time.",
			elapsed, limit, candidateLatency, limit, 2*candidateLatency)
	}
	t.Logf("two candidates at %s each resolved in %s", candidateLatency, elapsed)

	// The fan-out asks, it does not skip: both names were still questioned once.
	for _, repo := range []string{"metal-installer", "installer"} {
		if n := fake.count("GET /v2/" + repo + "/manifests/" + installerLegacyVersion); n != 1 {
			t.Errorf("%s was asked %d times, want 1 -- the speed-up must come from asking at "+
				"once, never from asking less", repo, n)
		}
	}
}

// TestInstallerImagePrefersTheDeclaredOrderOverTheFastestAnswer is the assertion
// that matters more than the one above, and it exists to catch exactly one
// mistake: turning the fan-out into a first-result-wins race.
//
// Both candidates answer 2xx here, and the legacy one answers instantly while
// the preferred one takes candidateLatency. Under the serial walk this passes for
// free, because the preferred name is asked first and nothing else is asked at
// all. Under a concurrent fan-out that returns whichever result arrives first it
// fails, and it is the only thing standing between this change and a silent
// substitution.
//
// installerCandidates' own comment says what that substitution costs: a
// SecureBoot request handed the image the preferred name would not have
// selected, or an installer reference that drives an upgrade reporting success
// while dropping every system extension the node was built with. Neither is
// visible after the fact. The requests are concurrent; the *decision* is
// sequential over the declared candidate order, and this test is the guard on
// the second half.
func TestInstallerImagePrefersTheDeclaredOrderOverTheFastestAnswer(t *testing.T) {
	fake := newFakeFactory(t)
	// installerModernVersion is the version where both names answer 200, so the
	// only thing that can decide between them is the declared order.
	fake.answerManifestAfter("metal-installer", candidateLatency)
	client := newClient(t, fake.URL)

	ref, warnings, err := client.InstallerImage(t.Context(), installerRequest(installerModernVersion))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := fakeHost(t, fake.URL) + "/metal-installer/" + schematicA + ":" + installerModernVersion
	if ref != want {
		t.Fatalf("ref  = %s\nwant = %s\n"+
			"The legacy candidate answered first because it is faster, and it was taken. "+
			"Concurrency changes when the candidates are asked, never which answer is used: "+
			"the first 2xx *in installerCandidates' declared order* wins. A first-to-answer "+
			"race here is a silent installer substitution that nothing downstream can detect.",
			ref, want)
	}
	if len(warnings) != 0 {
		t.Errorf("a candidate that answered 2xx produced %+v, want no warning -- nothing was "+
			"left unheard", warnings)
	}
}

// concurrentProbeDelay is how long the fake takes to go silent in the cases
// below. It has to outlast an entire competing resolution against the same fake
// -- a 200 over loopback, plus the cache write -- which is microseconds here, so
// it is generous by three orders of magnitude and still leaves the test well
// under a second. It is what turns "these two goroutines might interleave badly"
// into "this goroutine writes second, every run".
const concurrentProbeDelay = 250 * time.Millisecond

// installerImageConcurrently calls InstallerImage n times at once for one
// request and returns the reference each call was served.
//
// It asserts on the way out that no call carried a warning, which is not
// incidental: in both cases below the registry proves the preferred name to at
// least one goroutine, so a provisional answer coming back to any caller means a
// proven one was either discarded at the write or not adopted by the caller that
// lost the race.
func installerImageConcurrently(
	t *testing.T,
	client *imagefactory.Client,
	r imagefactory.AssetRequest,
	n int,
) []string {
	t.Helper()

	ctx := t.Context()
	refs := make([]string, n)
	warningCounts := make([]int, n)
	errs := make([]error, n)

	// Released all at once rather than being raced from the loop, so the calls
	// overlap instead of starting a goroutine-creation apart.
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ref, warnings, err := client.InstallerImage(ctx, r)
			refs[i], warningCounts[i], errs[i] = ref, len(warnings), err
		}()
	}
	close(start)
	wg.Wait()

	// After the join, never inside the goroutines: t.Fatalf from a goroutine
	// other than the test's own does not stop the test.
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("concurrent call %d: %v", i, errs[i])
		}
		if warningCounts[i] != 0 {
			t.Errorf("concurrent call %d was served %d warnings, want 0 -- the preferred name "+
				"was proven during this window, so every caller must end up with the proven "+
				"answer rather than a provisional one", i, warningCounts[i])
		}
	}
	return refs
}

// assertProvenInstallerEntry fails unless the cache holds repo as a proven
// entry: every candidate accounted for, and therefore no warning and no expiry.
func assertProvenInstallerEntry(
	t *testing.T,
	client *imagefactory.Client,
	r imagefactory.AssetRequest,
	repo string,
) {
	t.Helper()

	entry, ok := client.InstallerRepoEntryForTest(r)
	if !ok {
		t.Fatal("the resolved name was not remembered at all")
	}
	if entry.Repo != repo {
		t.Errorf("the cache holds %q, want the proven %q -- a slower resolver overwrote a "+
			"proven entry with what it had learned before that entry existed", entry.Repo, repo)
	}
	if len(entry.Unresolved) != 0 {
		t.Errorf("the cached entry still lists %v as never ruled out, so it is provisional and "+
			"will be re-questioned; a proven entry was demoted", entry.Unresolved)
	}
	if entry.WarningCode != "" {
		t.Errorf("the cached entry carries the warning %q after the preferred name was proven",
			entry.WarningCode)
	}
}

// TestInstallerImageNeverRevertsAProvenNameUnderConcurrentResolution is the
// regression for the lost update storeInstallerRepo exists to prevent, and it is
// the first concurrency case in this file at all.
//
// Both resolution paths hold no lock while they ask the registry, so two
// requests on one key can be in flight with observations made a full client
// timeout apart. When the slower one's write is unconditional it lands on top of
// the faster one's, and the entry left behind is the less certain of the two --
// so the cache itself ends up holding a provisional name after a concurrent
// resolution had already proven the preferred one. That is the lost update this
// test pins, and InstallerImage's doc comment records what a wrong name costs:
// an upgrade that reports success and drops every system extension the node was
// built with.
//
// The interleaving is forced rather than hoped for. The fake hands the silence
// to whichever request arrives first and delays it, so the goroutine holding the
// stale observation is always the one that writes last. Run under -race, this
// also covers the map access itself.
//
// One thing this test does NOT establish, stated here so nobody reads more into
// a green run than it earns: "slower" is the fake's doing, not a property of the
// code. A provisional resolution is not generally the slow one --
// resolveInstallerRepo pushes a candidate into unresolved on any transport error
// and on any non-2xx that is not a refusal, so a reset, a 429 or a 503 all
// produce a provisional answer instantly.
//
// The cold half of this test used to live here and has moved, because the cold
// path no longer has this shape at all: it is single-flighted, so two concurrent
// cold resolutions on one key cannot happen and there is no write for the guard
// below to lose. What replaced it is
// TestOneColdKeyCostsTheRegistryOneResolution, which states the stronger
// property single-flight buys and this guard never could -- that the two callers
// are served the same reference in EVERY ordering, including the mirror one this
// test's earlier comment had to concede.
//
// The stale path below is deliberately not single-flighted (see installerFlight)
// so the write guard is still the only thing standing between a slow resolver
// and a demoted proven entry, and this is still its regression.
func TestInstallerImageNeverRevertsAProvenNameUnderConcurrentResolution(t *testing.T) {
	// The re-question path: a stale provisional entry, one re-question that
	// proves the preferred name and one that hears nothing.
	t.Run("stale provisional entry", func(t *testing.T) {
		fake := newFakeFactory(t)
		fake.setRepoUnreachable("metal-installer")
		client := newClientWithRetryInterval(t, fake.URL, 0)
		req := installerRequest(installerModernVersion)

		if _, warnings, err := client.InstallerImage(t.Context(), req); err != nil || len(warnings) != 1 {
			t.Fatalf("seeding the provisional entry: err = %v, warnings = %+v", err, warnings)
		}

		// The registry comes back, but not for the request that is already
		// asking: that one still hears nothing, and hears it slowly.
		fake.setRepoReachable("metal-installer")
		fake.setRepoSilentForNext("metal-installer", 1, concurrentProbeDelay)

		want := fakeHost(t, fake.URL) + "/metal-installer/" + schematicA + ":" + installerModernVersion
		for i, ref := range installerImageConcurrently(t, client, req, 2) {
			if ref != want {
				t.Errorf("concurrent call %d was served\n  %s\nwant\n  %s\n"+
					"a re-question that learned nothing must not revert the one that proved "+
					"the preferred name", i, ref, want)
			}
		}
		assertProvenInstallerEntry(t, client, req, "metal-installer")

		// The narrowing gate again, under concurrency: a re-question asks only
		// the candidate that was never ruled out, so the name that already
		// answered is asked once in the whole test -- during the seeding call.
		// Two concurrent re-questions walking the full list would read 3 here,
		// and each would cost 2 x DefaultTimeout.
		if n := fake.count("GET /v2/installer/manifests/" + installerModernVersion); n != 1 {
			t.Errorf("the candidate that already answered was asked %d times, want 1 -- "+
				"a re-question must ask only the candidates that were never ruled out", n)
		}
	})
}

// TestInstallerImageDoesNotReStampAReQuestionItsCallerAbandoned separates the
// registry being silent from nobody having listened.
//
// Every error out of probeStatus is wrapped as ErrUpstreamUnavailable, so a
// cancelled inbound request -- the operator closed the asset panel, the browser
// aborted the fetch -- arrives at the re-question's default branch looking
// exactly like a throttled registry. Re-stamping there moves the next
// re-question a full interval out for a question that was never asked, and a UI
// that retries can keep a provisional entry from ever being promoted. The whole
// point of the entry is that the preferred name gets asked again.
func TestInstallerImageDoesNotReStampAReQuestionItsCallerAbandoned(t *testing.T) {
	fake := newFakeFactory(t)
	fake.setRepoUnreachable("metal-installer")
	client := newClientWithRetryInterval(t, fake.URL, 0)
	req := installerRequest(installerModernVersion)

	if _, warnings, err := client.InstallerImage(t.Context(), req); err != nil || len(warnings) != 1 {
		t.Fatalf("seeding the provisional entry: err = %v, warnings = %+v", err, warnings)
	}
	before, ok := client.InstallerRepoEntryForTest(req)
	if !ok {
		t.Fatal("the provisional answer was not remembered at all")
	}
	asked := fake.count("GET /v2/metal-installer/manifests/" + installerModernVersion)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	// Prohibition #3 still holds for a cancelled caller: the retained answer is
	// served with its warning rather than becoming an error.
	ref, warnings, err := client.InstallerImage(ctx, req)
	if err != nil {
		t.Fatalf("a cancelled re-question returned an error rather than the answer already in "+
			"hand: %v", err)
	}
	if !strings.Contains(ref, "/installer/") {
		t.Errorf("ref = %q, want the retained legacy reference", ref)
	}
	if len(warnings) != 1 || warnings[0].Code != imagefactory.WarningInstallerRepoFallbackUnverified {
		t.Errorf("the retained answer lost its warning: %+v", warnings)
	}

	after, ok := client.InstallerRepoEntryForTest(req)
	if !ok {
		t.Fatal("the cancelled re-question evicted the entry")
	}
	if !after.WrittenAt.Equal(before.WrittenAt) {
		t.Errorf("the entry was re-stamped from %s to %s by a request that was cancelled before "+
			"the registry answered; the cadence must only move when something was actually "+
			"learned, or a retrying UI can hold a provisional entry away from promotion",
			before.WrittenAt, after.WrittenAt)
	}
	// The other half of the same statement: the registry was not asked, so
	// there is nothing for the timestamp to have recorded.
	if n := fake.count("GET /v2/metal-installer/manifests/" + installerModernVersion); n != asked {
		t.Errorf("the never-ruled-out candidate was asked %d times, want %d -- a cancelled "+
			"context does not reach the registry", n, asked)
	}
}

// TestInstallerNameCheckDoesNotReadAFallbackAsAnObservation is the offline
// proof that the live installer-name check cannot be fooled by a fallback, and
// the reason checkInstallerName is a named helper rather than four lines inside
// a live subtest.
//
// The defect it pins down is a test that passes when it should fail.
// resolveInstallerRepo returns ErrUpstreamUnavailable only when *no* candidate
// answered 2xx, so a partial throttle -- the preferred name silent, the legacy
// one answering -- produces a nil error, a usable reference and a warning. The
// live drift guard tested errors.Is(err, ErrUpstreamUnavailable), which never
// fires in that state, and then asserted only that the two references differ
// and that the SecureBoot one names a SecureBoot repository. Both hold for the
// fallback. Nothing asserted which name resolved, and the one edit that would
// have closed it went the other way: `plain, err :=` became `plain, _, err :=`.
//
// A guard whose failure mode nobody has reproduced is not a guard, so this
// reproduces it: setRepoUnreachable makes the preferred candidate silent at the
// transport level, which is the offline shape of the throttle factory.talos.dev
// has shown. No network is touched.
func TestInstallerNameCheckDoesNotReadAFallbackAsAnObservation(t *testing.T) {
	t.Run("a name reached past a silent candidate is not an observation", func(t *testing.T) {
		fake := newFakeFactory(t)
		fake.setRepoUnreachable(preferredInstallerRepo)
		client := newClient(t, fake.URL)

		ref, warnings, err := client.InstallerImage(t.Context(), installerRequest(installerModernVersion))
		if err != nil {
			t.Fatalf("the fallback produced an error rather than a warning: %v", err)
		}

		got := checkInstallerName(ref, warnings, preferredInstallerRepo)
		if got.outcome != installerNameNotObserved {
			t.Errorf("checkInstallerName reported outcome %d for the reference %q, want "+
				"installerNameNotObserved (%d).\nThe preferred candidate was never heard from, so "+
				"this answer says which name was reachable and not which name the registry serves. "+
				"Reporting it as anything else reads a fallback as an observation.\nreason: %s",
				got.outcome, ref, installerNameNotObserved, got.reason)
		}
		if !strings.Contains(got.reason, imagefactory.WarningInstallerRepoFallbackUnverified) {
			t.Errorf("the non-observation does not name the warning code that produced it: %q", got.reason)
		}
	})

	t.Run("the same answer served from the cache is still not an observation", func(t *testing.T) {
		// storeInstallerRepo keeps the warning on the cached entry, so a guard
		// that is only honest on the cold path is honest once per process.
		fake := newFakeFactory(t)
		fake.setRepoUnreachable(preferredInstallerRepo)
		client := newClient(t, fake.URL)
		req := installerRequest(installerModernVersion)

		if _, _, err := client.InstallerImage(t.Context(), req); err != nil {
			t.Fatalf("seeding the provisional entry: %v", err)
		}
		ref, warnings, err := client.InstallerImage(t.Context(), req)
		if err != nil {
			t.Fatalf("the cached answer produced an error: %v", err)
		}
		if n := fake.count("GET /v2/" + preferredInstallerRepo + "/manifests/" + installerModernVersion); n != 1 {
			t.Fatalf("the never-ruled-out candidate was asked %d times, want 1 -- the second "+
				"answer was not served from the cache, so this subtest did not test what it says", n)
		}

		got := checkInstallerName(ref, warnings, preferredInstallerRepo)
		if got.outcome != installerNameNotObserved {
			t.Errorf("a cached provisional answer reported outcome %d, want installerNameNotObserved "+
				"(%d): %s", got.outcome, installerNameNotObserved, got.reason)
		}
	})

	t.Run("a proven answer is an observation", func(t *testing.T) {
		fake := newFakeFactory(t)
		fake.setRepoUnreachable(preferredInstallerRepo)
		client := newClientWithRetryInterval(t, fake.URL, 0)
		req := installerRequest(installerModernVersion)

		if _, warnings, err := client.InstallerImage(t.Context(), req); err != nil || len(warnings) != 1 {
			t.Fatalf("seeding the provisional entry: err = %v, warnings = %+v", err, warnings)
		}

		// The registry comes back and the stale provisional entry is
		// re-questioned, which promotes it: every candidate is now accounted
		// for and the answer carries nothing.
		fake.setRepoReachable(preferredInstallerRepo)
		ref, warnings, err := client.InstallerImage(t.Context(), req)
		if err != nil {
			t.Fatalf("the re-question returned an error: %v", err)
		}

		got := checkInstallerName(ref, warnings, preferredInstallerRepo)
		if got.outcome != installerNameResolved {
			t.Errorf("a proven answer reported outcome %d, want installerNameResolved (%d): %s",
				got.outcome, installerNameResolved, got.reason)
		}
		if got.repo != preferredInstallerRepo {
			t.Errorf("repo = %q, want %q", got.repo, preferredInstallerRepo)
		}
	})

	t.Run("the legacy SecureBoot name is not the preferred SecureBoot name", func(t *testing.T) {
		// The assertion this helper replaces was strings.Contains(secure,
		// "-secureboot/"), which "installer-secureboot" satisfies exactly as
		// well as "metal-installer-secureboot" does. That is a hole of its own,
		// and it is worth a subtest of its own because the two names are two
		// different images, not two spellings of one.
		ref := "factory.talos.dev/installer-secureboot/" + schematicA + ":" + installerModernVersion

		got := checkInstallerName(ref, nil, preferredSecureBootInstallerRepo)
		if got.outcome != installerNameDrifted {
			t.Errorf("the legacy SecureBoot name reported outcome %d against the preferred one, "+
				"want installerNameDrifted (%d): %s", got.outcome, installerNameDrifted, got.reason)
		}
		if !strings.Contains(got.reason, preferredSecureBootInstallerRepo) ||
			!strings.Contains(got.reason, "installer-secureboot") {
			t.Errorf("the drift message does not name both the expected and the actual "+
				"repository: %q", got.reason)
		}
	})
}

// TestInstallerImageLabelsASecureBootFallbackAsADifferentImage is a decision
// made with the measurement in hand.
//
// An early measurement recorded installer-secureboot as a legacy alias of
// metal-installer-secureboot, and that recording is why the SecureBoot fallback
// was treated as harmless when installerCandidates was written. The two names
// were measured resolving to different images at the pinned version on
// 2026-08-30 and to the same image on 2026-09-14 -- and that the answer moves
// is exactly why the fallback cannot be treated as harmless. The generic
// provenance warning, which says only that the preferred name was unheard, is
// not the sentence an operator needs.
//
// This test asserts the durable half and not the measurement. It used to
// require the phrase "different images", which tied it to one observation:
// when that observation stopped reproducing, the honest wording stopped
// satisfying the test. What has to be true is that the warning tells an
// operator the image may not be the one the preferred name selects.
//
// The fallback is kept: both candidates are SecureBoot installers, so the drift
// the refusal exists to prevent cannot occur through this path, and dropping it
// would turn the throttle it was built for into a 502. What changes is the
// label.
func TestInstallerImageLabelsASecureBootFallbackAsADifferentImage(t *testing.T) {
	fake := newFakeFactory(t)
	fake.setRepoUnreachable(preferredSecureBootInstallerRepo)
	client := newClient(t, fake.URL)

	ref, warnings, err := client.InstallerImage(t.Context(), secureBootInstallerRequest(installerModernVersion))
	if err != nil {
		t.Fatalf("the SecureBoot fallback produced an error rather than a warning: %v", err)
	}

	want := fakeHost(t, fake.URL) + "/installer-secureboot/" + schematicA + ":" + installerModernVersion
	if ref != want {
		t.Errorf("ref  = %s\nwant = %s", ref, want)
	}
	if len(warnings) != 1 {
		t.Fatalf("got %d warnings, want exactly 1: %+v", len(warnings), warnings)
	}

	w := warnings[0]
	if w.Code != imagefactory.WarningInstallerSecureBootRepoFallbackUnverified {
		t.Errorf("code = %q, want %q -- a SecureBoot fallback is not merely provisional, it may be "+
			"a different image, and the generic code cannot say so",
			w.Code, imagefactory.WarningInstallerSecureBootRepoFallbackUnverified)
	}
	if !strings.Contains(w.Detail, "may not be the image the preferred name selects") {
		t.Errorf("the warning does not say the image may not be the preferred name's: %q", w.Detail)
	}
	if !strings.Contains(w.Detail, "not something to rely on") {
		t.Errorf("the warning presents the relationship between the two names as settled: %q", w.Detail)
	}
	if !strings.Contains(w.Detail, preferredSecureBootInstallerRepo) {
		t.Errorf("the warning does not name the repository that never answered: %q", w.Detail)
	}

	// The no-guessing rule is untouched: the ordinary names were never asked,
	// so nothing here can answer a SecureBoot request with an ordinary
	// installer.
	for _, repo := range []string{"metal-installer", "installer"} {
		if n := fake.count("GET /v2/" + repo + "/manifests/" + installerModernVersion); n != 0 {
			t.Errorf("a SecureBoot request asked the ordinary repository %s %d times, want 0", repo, n)
		}
	}
}

// TestInstallerImageSecureBootFallbackWordingFollowsTheTalosVersion: from
// v1.14 the public Factory serves one signed installer under both names, so the
// warning may not tell an operator the images differ there.
func TestInstallerImageSecureBootFallbackWordingFollowsTheTalosVersion(t *testing.T) {
	fake := newFakeFactory(t)
	fake.setRepoUnreachable(preferredSecureBootInstallerRepo)
	client := newClient(t, fake.URL)

	_, warnings, err := client.InstallerImage(t.Context(), secureBootInstallerRequest(installerUnifiedVersion))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(warnings) != 1 {
		t.Fatalf("got %d warnings, want exactly 1: %+v", len(warnings), warnings)
	}

	detail := warnings[0].Detail
	if !strings.Contains(detail, "one signed installer under both names") {
		t.Errorf("the warning does not say the public Factory serves one image from v1.14: %q", detail)
	}
	if !strings.Contains(detail, "self-hosted Factory may") {
		t.Errorf("the warning does not say a self-hosted Factory may differ: %q", detail)
	}
	if strings.Contains(detail, "may not be the image the preferred name selects") {
		t.Errorf("the warning claims for v1.14 what was measured before it: %q", detail)
	}
}

// TestInstallerImageKeepsTheGenericCodeForAnOrdinaryFallback is the other half
// of the same statement: the new code is specific to the SecureBoot pair, and
// an ordinary fallback -- where the two names were measured resolving to one
// image -- keeps the code the UI and docs/api-contract.md already know.
func TestInstallerImageKeepsTheGenericCodeForAnOrdinaryFallback(t *testing.T) {
	fake := newFakeFactory(t)
	fake.setRepoUnreachable(preferredInstallerRepo)
	client := newClient(t, fake.URL)

	_, warnings, err := client.InstallerImage(t.Context(), installerRequest(installerModernVersion))
	if err != nil {
		t.Fatalf("the fallback produced an error rather than a warning: %v", err)
	}
	if len(warnings) != 1 || warnings[0].Code != imagefactory.WarningInstallerRepoFallbackUnverified {
		t.Errorf("an ordinary fallback carries %+v, want the generic %q",
			warnings, imagefactory.WarningInstallerRepoFallbackUnverified)
	}
	if strings.Contains(warnings[0].Detail, "different images") {
		t.Errorf("the ordinary fallback claims a difference that was not measured of its pair: %q",
			warnings[0].Detail)
	}
}

// TestOneColdKeyCostsTheRegistryOneResolution is two claims rather than one.
//
// The load claim is the obvious one: every concurrent caller on a cold key used
// to issue its own registry resolution, so a fleet screen that derives assets
// for eight schematics at one version made eight identical walks of the
// candidate list against a third party that throttles. The key does not include
// the schematic precisely so that they share an answer, and they shared the
// answer while still each paying for it.
//
// The correctness claim is the one that matters more, and storeInstallerRepo's
// doc comment has named it since the write guard was written: the guard makes
// the CACHE converge on the proven name in every ordering, and does not make two
// concurrent CALLERS agree. In the mirror ordering the provisional resolver
// reaches the mutex first, is served its own entry, and the proven resolver
// overwrites afterwards -- so two callers are handed two different repository
// references for one schematic at one version, milliseconds apart. Nothing about
// that ordering is exotic; a reset, a 429 or a 503 produces a provisional answer
// instantly, so provisional routinely finishes first. Single-flighting the whole
// resolution is what the comment said would close it, and this is that test.
//
// The delay is what makes the calls overlap; without it the first would finish
// before the rest arrive and the test would pass against no mechanism at all.
// The count assertion is what makes it mean anything.
func TestOneColdKeyCostsTheRegistryOneResolution(t *testing.T) {
	fake := newFakeFactory(t)
	// Slow enough that all eight are certainly inside the resolution, applied to
	// the preferred candidate so the resolution being shared is a real walk of
	// the list and not a single instant request.
	fake.answerManifestAfter("metal-installer", concurrentProbeDelay)
	client := newClient(t, fake.URL)
	req := installerRequest(installerModernVersion)

	refs := installerImageConcurrently(t, client, req, 8)

	// Every caller was served the same reference. Stated as "all equal" rather
	// than "all equal to the expected string" as well, because the failure this
	// is about is disagreement, and a test that only checked the value would
	// report eight separate failures for one of them.
	for i, ref := range refs {
		if ref != refs[0] {
			t.Errorf("caller %d was served\n  %s\ncaller 0 was served\n  %s\n"+
				"two concurrent callers must not be handed two repository names for one "+
				"schematic at one version", i, ref, refs[0])
		}
	}
	want := fakeHost(t, fake.URL) + "/metal-installer/" + schematicA + ":" + installerModernVersion
	if refs[0] != want {
		t.Errorf("ref  = %s\nwant = %s", refs[0], want)
	}

	if n := fake.count("GET /v2/metal-installer/manifests/" + installerModernVersion); n != 1 {
		t.Errorf("the registry saw %d manifest requests for one cold key, want 1: eight "+
			"concurrent callers each resolved for themselves", n)
	}
}

// TestAColdFlightServesEveryWaiterTheSameFailure is the other half of sharing a
// resolution, and it is worth its own test because the temptation is to share
// only the good outcome.
//
// A registry that refuses every candidate refuses them for every caller, so the
// failure is as shareable as the answer -- and not sharing it would mean the
// herd this exists to collapse re-forms the moment the registry is unhappy,
// which is exactly when it can least afford it.
func TestAColdFlightServesEveryWaiterTheSameFailure(t *testing.T) {
	fake := newFakeFactory(t)
	fake.answerManifestAfter("metal-installer", concurrentProbeDelay)
	client := newClient(t, fake.URL)

	// A version no candidate carries: every name is asked and every name
	// refuses, which is ErrSchematicNotBuildable rather than an outage.
	req := installerRequest(installerBrokenVersion)

	errs := installerImageErrorsConcurrently(t, client, req, 6)
	for i, err := range errs {
		if !errors.Is(err, imagefactory.ErrSchematicNotBuildable) {
			t.Errorf("caller %d got %v, want ErrSchematicNotBuildable", i, err)
		}
	}

	if n := fake.count("GET /v2/metal-installer/manifests/" + installerBrokenVersion); n != 1 {
		t.Errorf("the registry saw %d manifest requests for one cold failing key, want 1", n)
	}

	// A failed resolution is still not cached -- that rule predates this one and
	// is not weakened by it. The next caller asks again.
	if _, _, err := client.InstallerImage(t.Context(), req); err == nil {
		t.Fatal("a second call after a shared failure succeeded")
	}
	if n := fake.count("GET /v2/metal-installer/manifests/" + installerBrokenVersion); n != 2 {
		t.Errorf("the registry saw %d manifest requests after a later call, want 2: the "+
			"failure was cached", n)
	}
}

// installerImageErrorsConcurrently is installerImageConcurrently for the cases
// where the call is expected to fail: the same simultaneous release, returning
// the errors instead of asserting there were none.
func installerImageErrorsConcurrently(
	t *testing.T,
	client *imagefactory.Client,
	r imagefactory.AssetRequest,
	n int,
) []error {
	t.Helper()

	ctx := t.Context()
	errs := make([]error, n)

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, _, errs[i] = client.InstallerImage(ctx, r)
		}()
	}
	close(start)
	wg.Wait()

	return errs
}

// TestAWaiterDoesNotInheritTheLeadersCancellation covers the one branch where a
// follower refuses what the flight came back with.
//
// Sharing a resolution means sharing its failure, and that is right for every
// failure the registry produced -- a refusal refuses everyone, an outage is
// everyone's outage. It is wrong for exactly one: the leader's own caller going
// away. That is a statement about a browser tab, not about factory.talos.dev,
// and inheriting it would turn one operator closing a panel into a 502 for
// everybody else who happened to ask at the same moment. The single-flight
// mechanism would then have invented a failure mode the code it replaced did
// not have, which is the way a cache makes things worse.
//
// The discriminator is the leader's own context, and specifically Canceled
// rather than any non-nil ctx.Err() -- the same distinction requestionInstallerRepo
// argues for at length: a deadline expiring is a real observation of a silent
// registry and must be shared; a cancellation is the caller leaving.
func TestAWaiterDoesNotInheritTheLeadersCancellation(t *testing.T) {
	fake := newFakeFactory(t)

	// Both candidates have to be unanswerable for the leader, or its resolution
	// succeeds and there is no cancellation to inherit. That took two knobs and
	// two wrong turns worth recording, because each one made the test pass
	// while measuring nothing.
	//
	// The first version used answerManifestAfter, whose handler abandons its
	// wait on cancellation and returns -- writing an implicit 200 at exactly the
	// moment the leader is cancelled. Whether the leader saw a cancelled request
	// or a proven name was then a race. The silent knob hijacks the connection
	// and writes nothing at all, so a cancelled leader always gets a transport
	// error.
	//
	// The second version silenced only the preferred name, and the leader still
	// succeeded -- on the legacy one, which had already answered. That is the
	// resolution asking its candidates concurrently rather than walking them,
	// which is a property of the code this test had quietly assumed away.
	// Silencing the legacy name too is what leaves the leader with nothing.
	fake.setRepoUnreachable("installer")
	fake.setRepoSilentForNext("metal-installer", 1, concurrentProbeDelay)
	client := newClient(t, fake.URL)
	req := installerRequest(installerModernVersion)

	leaderCtx, cancelLeader := context.WithCancel(t.Context())

	var wg sync.WaitGroup
	var leaderErr error
	var followerRef string
	var followerErr error

	leading := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		close(leading)
		_, _, leaderErr = client.InstallerImage(leaderCtx, req)
	}()

	<-leading
	// The follower has to be inside followInstallerFlight before the leader is
	// cancelled, or this test measures two independent calls. A fraction of the
	// manifest delay is enough and is well short of it.
	time.Sleep(concurrentProbeDelay / 5)
	wg.Add(1)
	go func() {
		defer wg.Done()
		followerRef, _, followerErr = client.InstallerImage(t.Context(), req)
	}()
	time.Sleep(concurrentProbeDelay / 5)
	cancelLeader()

	wg.Wait()

	// The leader gets what its own cancellation earned it. Asserted so that a
	// future change that quietly makes the leader succeed does not leave this
	// test passing for the wrong reason: the whole point is a follower that
	// survives a leader that did not.
	if leaderErr == nil {
		t.Fatal("the cancelled leader succeeded; this test no longer exercises its branch")
	}

	if followerErr != nil {
		t.Fatalf("the follower inherited the leader's cancellation: %v", followerErr)
	}
	want := fakeHost(t, fake.URL) + "/metal-installer/" + schematicA + ":" + installerModernVersion
	if followerRef != want {
		t.Errorf("follower ref  = %s\nwant          = %s", followerRef, want)
	}
}
