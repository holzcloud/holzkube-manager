// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package audit

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// The JSON shape a permitted field is declared to have.
const (
	wantString  = "string"
	wantBool    = "bool"
	wantNumber  = "number"
	wantStrings = "list of strings"
	// wantNothing is a field that is named in the table and whose own shape is
	// a structure the table does not write down: whatever arrives is the marker.
	wantNothing = "structure"
)

// permittedShapes says, for every field the table permits, what the route that
// takes it decodes it into. It is written out here rather than read from the
// table, so that a wrong declaration there has something to disagree with.
var permittedShapes = map[string]map[string]string{
	"setup.create":           {"username": wantString},
	"auth.login":             {"username": wantString},
	"schematic.create":       {"name": wantString, "talos_version": wantString},
	"cluster.import":         {"name": wantString, "endpoint": wantString, "fingerprint": wantString},
	"cluster.fingerprint":    {"endpoint": wantString},
	"cluster.create":         {"name": wantString, "endpoint": wantString},
	"cluster.lock":           {"locked": wantBool},
	"user.create":            {"username": wantString, "role": wantString},
	"user.role":              {"role": wantString},
	"auth.oidc.login":        {"provider": wantString},
	"auth.oidc.sudo":         {"provider": wantString},
	"user.identity-link":     {"account": wantString, "account_username": wantString, "provider": wantString},
	"service-account.create": {"username": wantString, "role": wantString},
	"machine.labels":         {"labels": wantNothing},
	"machine-class.put":      {"name": wantString, "description": wantString, "selector": wantNothing},
	"machine.add":            {"cluster": wantString, "addr": wantString},
	"node.reboot":            {"cluster": wantString},
	"node.shutdown":          {"cluster": wantString},
	// The job parameters are a map of strings, so "true" is a string here.
	"node.reset": {
		"cluster": wantString, "params.mode": wantString, "params.graceful": wantString,
		"params.reboot": wantString, "params.disks": wantStrings,
	},
	"action.confirm": {
		"action": wantString, "params.mode": wantString,
		"params.graceful": wantString, "params.reboot": wantString,
	},
	"config.plan": {"cluster": wantString, "patch_ids": wantStrings},
	"config.apply": {
		"cluster": wantString, "mode": wantString, "patch_ids": wantStrings, "base_digest": wantString,
	},
	"patch.create":                      {"name": wantString},
	"provision.scan":                    {"cidr": wantString, "addrs": wantStrings},
	"provision.confirm":                 provisionShapes,
	"provision.plan":                    provisionShapes,
	"provision.apply":                   provisionShapes,
	"provision.inspect":                 {"addr": wantString, "fingerprint": wantString},
	"provision.bootstrap-resolve":       {"bootstrapped": wantBool, "note": wantString},
	"upgrade.plan":                      {"to": wantString},
	"upgrade.plan-kubernetes":           {"to": wantString},
	"upgrade.confirm":                   {"kind": wantString, "to": wantString},
	"upgrade.talos":                     {"to": wantString},
	"upgrade.kubernetes":                {"to": wantString},
	"cluster.kubernetes-overview":       {"namespace": wantString},
	"cluster.kubernetes-cordon":         {"unschedulable": wantBool},
	"node.drain":                        {"force": wantBool, "delete_local_data": wantBool},
	"cluster.kubernetes-scale":          {"replicas": wantNumber},
	"cluster.kubernetes-service-proxy":  {"port": wantString, "path": wantString},
	"cluster.kubernetes-object":         objectShapes,
	"cluster.kubernetes-set-identity":   {"user": wantString, "groups": wantNothing},
	"cluster.kubernetes-scale-workload": {"replicas": wantNumber},
	"cluster.kubernetes-delete-object":  objectShapes,
	"cluster.kubernetes-exec":           {"container": wantString, "command": wantNothing},
	"wall-link.create":                  {"label": wantString, "cluster": wantString},
	"cluster.kubernetes-sweep":          {"items": wantNothing},
	"cluster.backup-schedule":           {"interval": wantString, "keep": wantNumber},
	"config.drift-confirm":              {"digest": wantString},
	"alerting.configure":                {"enabled": wantBool, "disabled_kinds": wantStrings},
	"etcd.restore":                      {"skip_hash_check": wantBool},
	"etcd.restore-snapshot":             {"skip_hash_check": wantBool},
	"etcd.restore-plan":                 {"snapshot": wantString, "target": wantString},
	"etcd.restore-confirm":              {"snapshot": wantString, "target": wantString, "nodes": wantStrings, "acknowledged": wantStrings},
	"etcd.restore-run":                  {"snapshot": wantString, "target": wantString, "nodes": wantStrings, "acknowledged": wantStrings},
	"etcd.restore-snapshot-stored": {
		"cluster": wantString, "sha256": wantString, "belongs": wantString,
		"hashed": wantBool, "skip_hash_check": wantBool, "other_cluster": wantBool,
	},
	"machine.lock":             {"locked": wantBool, "reason": wantString},
	"node.remove-from-cluster": {"cluster": wantString},
}

var provisionShapes = map[string]string{
	"cluster": wantString, "addr": wantString, "uuid": wantString, "control_plane": wantBool,
	"install_disk": wantString, "schematic_id": wantString, "talos_version": wantString,
	"fingerprint": wantString, "hostname": wantString, "patch_ids": wantStrings,
}

var objectShapes = map[string]string{
	"api_version": wantString, "kind": wantString, "namespace": wantString, "name": wantString,
}

// TestRedactEveryPermittedFieldHasADeclaredShape keeps the table above and the
// allowlist naming the same fields, so that a field added later cannot skip the
// question of what it may carry.
func TestRedactEveryPermittedFieldHasADeclaredShape(t *testing.T) {
	named := map[string]bool{}
	for action, fields := range allowlist {
		for _, f := range fields {
			path, _, _ := strings.Cut(f, ":")
			path = strings.TrimSuffix(path, "[]")
			named[action+" "+path] = true
			if _, ok := permittedShapes[action][path]; !ok {
				t.Errorf("%s permits %q and this test does not say what shape it has", action, path)
			}
		}
	}
	for action, fields := range permittedShapes {
		for path := range fields {
			if !named[action+" "+path] {
				t.Errorf("%s: %q is expected here and is not in the allowlist", action, path)
			}
		}
	}
}

// TestRedactReplacesAValueOfTheWrongShape: a permitted name is not enough, the
// value has to be what the field holds. A client that puts a secret into the
// wrong field is refused by the route, and the record of the refused request is
// kept forever all the same.
func TestRedactReplacesAValueOfTheWrongShape(t *testing.T) {
	const mark = "SECRETTOKEN-3f9c0a6e51b24f08"
	const digits = "918273645546372819"
	address := "https://ntfy.example.com/" + mark

	probes := []struct {
		name  string
		shape string // the shape this probe is a value of, "" for none
		value any
	}{
		{"a string", wantString, address},
		{"a bool", wantBool, true},
		{"a number", wantNumber, json.Number(digits)},
		{"a list of strings", wantStrings, []any{address}},
		{"an empty list", wantStrings, []any{}},
		{"a list of numbers", "", []any{json.Number(digits)}},
		{"a list of bools", "", []any{true}},
		{"a list with one wrong element", "", []any{"a", json.Number(digits)}},
		{"a list of lists", "", []any{[]any{address}}},
		{"a list of objects", "", []any{map[string]any{address: address}}},
		{"an object", "", map[string]any{"url": address}},
		{"a nested object", "", map[string]any{"a": map[string]any{"b": []any{address}}}},
	}

	for action, fields := range permittedShapes {
		for path, shape := range fields {
			for _, probe := range probes {
				t.Run(action+"/"+path+"/"+probe.name, func(t *testing.T) {
					got := valueAt(t, Params(action, bodyWith(path, probe.value)), path)

					var want any = RedactedMarker
					if probe.shape == shape {
						want = probe.value
					}
					if !reflect.DeepEqual(got, want) {
						t.Errorf("declared %s, sent %s: recorded %#v, want %#v", shape, probe.name, got, want)
					}
				})
			}
			// Nothing was sent, and nothing is what the record says.
			if got := valueAt(t, Params(action, bodyWith(path, nil)), path); got != nil {
				t.Errorf("%s %s: null recorded as %#v", action, path, got)
			}
		}
	}
}

// TestRedactChecksShapesOfADecodedBody takes the body the way the middleware
// does, with numbers kept as written.
func TestRedactChecksShapesOfADecodedBody(t *testing.T) {
	dec := json.NewDecoder(strings.NewReader(
		`{"interval":918273645546372819,"keep":"SECRETTOKEN-3f9c0a6e51b24f08"}`))
	dec.UseNumber()
	var raw map[string]any
	if err := dec.Decode(&raw); err != nil {
		t.Fatalf("decode: %v", err)
	}

	got := Params("cluster.backup-schedule", raw)
	for _, key := range []string{"interval", "keep"} {
		if got[key] != RedactedMarker {
			t.Errorf("%s = %#v, want %q", key, got[key], RedactedMarker)
		}
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, secret := range []string{"918273645546372819", "SECRETTOKEN"} {
		if bytes.Contains(encoded, []byte(secret)) {
			t.Errorf("the record holds %s: %s", secret, encoded)
		}
	}
}

// bodyWith builds the request body that carries v at the dotted path.
func bodyWith(path string, v any) map[string]any {
	head, rest, nested := strings.Cut(path, ".")
	if nested {
		return map[string]any{head: bodyWith(rest, v)}
	}
	return map[string]any{head: v}
}

// valueAt reads the dotted path out of redacted params.
func valueAt(t *testing.T, params map[string]any, path string) any {
	t.Helper()
	head, rest, nested := strings.Cut(path, ".")
	if !nested {
		return params[head]
	}
	child, ok := params[head].(map[string]any)
	if !ok {
		t.Fatalf("%s = %#v, want the object to be walked", head, params[head])
	}
	return valueAt(t, child, rest)
}
