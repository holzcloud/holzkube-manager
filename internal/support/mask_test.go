// SPDX-FileCopyrightText: 2027 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package support_test

import (
	"strings"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/machineconfig"
	"github.com/holzcloud/holzkube-manager/internal/support"
	"github.com/holzcloud/holzkube-manager/internal/talossim"
)

// TestTheBundleHidesWhatNoSchemaCallsASecret: passwords and tokens end up in
// files, environment variables, manifests and URLs, and a bundle is made to be
// handed to somebody else.
func TestTheBundleHidesWhatNoSchemaCallsASecret(t *testing.T) {
	t.Parallel()

	cl, err := talossim.NewCluster("bundle", "https://192.168.1.10:6443")
	if err != nil {
		t.Fatalf("NewCluster: %v", err)
	}
	raw, err := machineconfig.ApplyPatches(cl.ControlPlaneConfig, []string{`
machine:
  files:
    - content: planted-file-password
      path: /var/etc/app.conf
      permissions: 420
      op: create
  env:
    APP_PIN: planted-env-password
    https_proxy: http://user:planted-proxy-password@proxy.example.com:3128
`, `
cluster:
  extraManifestHeaders:
    X-Auth: planted-header-value
  extraManifests:
    - https://example.com/m.yaml?sig=planted-url-signature
  inlineManifests:
    - name: app-secret
      contents: |
        kind: Secret
        stringData:
          password: planted-manifest-password
`, `
apiVersion: v1alpha1
kind: ExtensionServiceConfig
name: vpn
environment:
  - AUTHKEY=planted-extension-value
configFiles:
  - content: planted-extension-file
    mountPath: /etc/vpn.conf
`})
	if err != nil {
		t.Fatalf("ApplyPatches: %v", err)
	}

	out, reason := support.ConfigForBundle(raw)
	if reason != "" {
		t.Fatalf("the configuration was left out: %s", reason)
	}
	for _, planted := range []string{
		"planted-file-password", "planted-env-password", "planted-proxy-password",
		"planted-header-value", "planted-url-signature", "planted-manifest-password",
		"planted-extension-value", "planted-extension-file",
	} {
		if !strings.Contains(string(raw), planted) {
			t.Fatalf("precondition: %s is not in the input", planted)
		}
		if strings.Contains(string(out), planted) {
			t.Errorf("the bundle carries %s", planted)
		}
	}
	// What a reader of the bundle is there for stays.
	for _, kept := range []string{"/var/etc/app.conf", "name: app-secret", "name: vpn", "192.168.1.10:6443"} {
		if !strings.Contains(string(out), kept) {
			t.Errorf("the bundle lost %q", kept)
		}
	}
}
