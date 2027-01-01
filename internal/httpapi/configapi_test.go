// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package httpapi_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/holzcloud/holzkube-manager/internal/httpapi"
	"github.com/holzcloud/holzkube-manager/internal/inventory"
	"github.com/holzcloud/holzkube-manager/internal/machineconfig"
	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/store"
	"github.com/holzcloud/holzkube-manager/internal/store/fsstore"
	"github.com/holzcloud/holzkube-manager/internal/talos"
	"github.com/holzcloud/holzkube-manager/internal/talossim"
)

func newConfigHarness(t *testing.T) *inventoryHarness {
	t.Helper()

	cl, err := talossim.NewCluster("homelab", "https://192.168.1.41:6443")
	if err != nil {
		t.Fatalf("NewCluster: %v", err)
	}
	sim, err := talossim.New(talossim.Options{Hostname: "cp-1", Cluster: cl, ControlPlane: true})
	if err != nil {
		t.Fatalf("talossim.New: %v", err)
	}
	t.Cleanup(func() { _ = sim.Close() })

	h := newHarness(t,
		withInventory(func(st *fsstore.Store) *inventory.Service {
			return inventory.New(inventory.Deps{
				Store:  st,
				Dialer: talos.NewDirectDialer(sim.Port()),
				Logger: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})),
			})
		}),
		withConfig(),
	)

	resp, raw := h.do(t, http.MethodPost, "/api/v1/setup", map[string]string{
		"username": testUser, "password": testPass,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("setup: %d (%s)", resp.StatusCode, raw)
	}
	resp, raw = h.do(t, http.MethodPost, "/api/v1/auth/login", map[string]string{
		"username": testUser, "password": testPass,
	})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("login: %d (%s)", resp.StatusCode, raw)
	}

	return &inventoryHarness{harness: h, sim: sim, cluster: cl}
}

// TestTheConfigViewCarriesNoSecret: the configuration view shows the raw and
// the rendered form, and neither may carry a secret. The view is the leak, so
// the redaction has to be in front of it rather than applied by whoever
// remembers.
func TestTheConfigViewCarriesNoSecret(t *testing.T) {
	h := newConfigHarness(t)
	id := h.adoptedMachine(t)

	resp, raw := h.do(t, http.MethodGet, "/api/v1/machines/"+string(id)+"/config", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("config: %d (%s)", resp.StatusCode, raw)
	}

	var view struct {
		Raw      string `json:"raw"`
		Rendered string `json:"rendered"`
	}
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatalf("decode view: %v", err)
	}
	if view.Raw == "" || view.Rendered == "" {
		t.Fatal("the view is empty; it must carry both the raw and the rendered form")
	}

	secrets := map[string]string{
		"the Talos CA private key":   string(h.cluster.Secrets.Certs.OS.Key),
		"the cluster secret":         h.cluster.Secrets.Cluster.Secret,
		"the machine (trustd) token": h.cluster.Secrets.TrustdInfo.Token,
	}
	for name, secret := range secrets {
		if secret == "" {
			continue
		}
		if strings.Contains(string(raw), secret) {
			t.Errorf("the config response leaks %s", name)
		}
	}
	if machineconfig.ContainsPrivateKey(raw) {
		t.Error("the config response still contains a PEM private key")
	}
	if !strings.Contains(view.Raw, machineconfig.RedactedMarker) {
		t.Error("nothing in the view is marked as redacted, which suggests nothing was")
	}
}

// TestThePlanShowsTheDiffTheModeAndTheIdempotence checks the diff, the apply
// mode and the idempotence in one call, because that is how an operator meets
// them: one screen before the apply.
func TestThePlanShowsTheDiffTheModeAndTheIdempotence(t *testing.T) {
	h := newConfigHarness(t)
	id := h.adoptedMachine(t)

	resp, raw := h.do(t, http.MethodPost, "/api/v1/machines/"+string(id)+"/config/plan",
		map[string]any{
			// Appends to a list, so the plan must report it as not idempotent
			// and as a list that grew.
			"patches": []string{"machine:\n  certSANs:\n    - 10.0.0.9\n"},
		})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("plan: %d (%s)", resp.StatusCode, raw)
	}

	var preview struct {
		Diff struct {
			Changes []struct {
				Path      string `json:"path"`
				Kind      string `json:"kind"`
				LenBefore int    `json:"len_before"`
				LenAfter  int    `json:"len_after"`
			} `json:"changes"`
		} `json:"diff"`
		Verdict struct {
			Mode      string   `json:"mode"`
			Sentences []string `json:"sentences"`
		} `json:"verdict"`
		Idempotent bool   `json:"idempotent"`
		Valid      bool   `json:"valid"`
		Result     string `json:"result"`
	}
	if err := json.Unmarshal(raw, &preview); err != nil {
		t.Fatalf("decode preview: %v (%s)", err, raw)
	}

	if len(preview.Diff.Changes) == 0 {
		t.Fatal("the plan reports no changes for a patch that adds a certSAN")
	}
	if preview.Idempotent {
		t.Error("a patch that appends to a list was reported as idempotent")
	}
	if preview.Verdict.Mode == "" || len(preview.Verdict.Sentences) == 0 {
		t.Error("the plan does not say which apply mode this needs, or why")
	}

	// And the preview's own result is redacted: it is the fourth exit.
	if machineconfig.ContainsPrivateKey([]byte(preview.Result)) {
		t.Error("the plan's result still contains a PEM private key")
	}
}

// TestAJSONPatchIsRefusedWithItsOwnCode pins the exclusion of JSON patches at
// the boundary, so a client can tell "fix this patch" from "use the other form".
func TestAJSONPatchIsRefusedWithItsOwnCode(t *testing.T) {
	h := newConfigHarness(t)

	resp, raw := h.do(t, http.MethodPost, "/api/v1/patches", map[string]any{
		"name": "by index",
		"body": "- op: replace\n  path: /machine/certSANs/0\n  value: 10.0.0.9\n",
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a JSON patch: %d (%s), want 400", resp.StatusCode, raw)
	}
	p := decodeProblem(t, resp, raw)
	if p.Code != httpapi.CodePatchNotStrategic {
		t.Fatalf("code = %q, want %q", p.Code, httpapi.CodePatchNotStrategic)
	}
}

// TestAMaskedPatchIsNotSavedOrApplied: what an operator is shown has the
// secrets replaced. Saved or applied again, the placeholder would become the
// value on the node.
func TestAMaskedPatchIsNotSavedOrApplied(t *testing.T) {
	h := newConfigHarness(t)
	id := h.adoptedMachine(t)
	masked := "machine:\n  env:\n    http_proxy: \"" + machineconfig.RedactedMarker + "\"\n"

	resp, raw := h.do(t, http.MethodPost, "/api/v1/patches", map[string]any{"name": "proxy", "body": masked})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("save: %d (%s), want 400", resp.StatusCode, raw)
	}
	resp, raw = h.do(t, http.MethodPost, "/api/v1/machines/"+string(id)+"/config/plan",
		map[string]any{"patches": []string{masked}})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("plan: %d (%s), want 400", resp.StatusCode, raw)
	}
}

// TestEditingAPatchWritesANewVersion: patches are append-only.
//
// The old version stays readable. That is the whole point: "what exactly was
// applied to this node in March" only has an answer if the thing applied still
// exists.
func TestEditingAPatchWritesANewVersion(t *testing.T) {
	h := newConfigHarness(t)

	resp, raw := h.do(t, http.MethodPost, "/api/v1/patches", map[string]any{
		"name": "hostname",
		"body": "machine:\n  network:\n    hostname: node-1\n",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d (%s)", resp.StatusCode, raw)
	}
	var first model.Patch
	if err := json.Unmarshal(raw, &first); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if first.Version != 1 {
		t.Errorf("a new patch is version %d, want 1", first.Version)
	}

	resp, raw = h.do(t, http.MethodPost, "/api/v1/patches", map[string]any{
		"name":   "hostname",
		"body":   "machine:\n  network:\n    hostname: node-2\n",
		"parent": string(first.ID),
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("edit: %d (%s)", resp.StatusCode, raw)
	}
	var second model.Patch
	if err := json.Unmarshal(raw, &second); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if second.Version != 2 || second.Parent != first.ID {
		t.Errorf("the edit is version %d with parent %q", second.Version, second.Parent)
	}
	if second.ID == first.ID {
		t.Fatal("the edit rewrote the first version rather than writing a new one")
	}

	// The old one is still there, marked rather than gone.
	resp, raw = h.do(t, http.MethodGet, "/api/v1/patches/"+string(first.ID), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the superseded version is no longer readable: %d (%s)", resp.StatusCode, raw)
	}
	var stored model.Patch
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !stored.Superseded {
		t.Error("the old version is not marked superseded")
	}
	if stored.Body != "machine:\n  network:\n    hostname: node-1\n" {
		t.Error("the old version's body changed")
	}
}

// TestTheAuditArchiveNeverGetsAPatchBody is the other side of the redaction
// claim, in the one place a leak is permanent.
func TestTheAuditArchiveNeverGetsAPatchBody(t *testing.T) {
	h := newConfigHarness(t)
	id := h.adoptedMachine(t)

	const marker = "a-value-that-should-not-be-archived"
	resp, raw := h.do(t, http.MethodPost, "/api/v1/machines/"+string(id)+"/config/plan",
		map[string]any{
			"patches": []string{"machine:\n  network:\n    hostname: " + marker + "\n"},
		})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("plan: %d (%s)", resp.StatusCode, raw)
	}

	records := h.auditPage(t, "?limit=100")
	body, err := json.Marshal(records.Items)
	if err != nil {
		t.Fatalf("marshal records: %v", err)
	}
	if strings.Contains(string(body), marker) {
		t.Fatal("a patch body reached the audit archive, which has no deletion path")
	}
	if !hasAction(records.Items, "config.plan") {
		t.Error("the plan is not in the archive at all")
	}
}

// supersedeRace is a store that lets somebody else write the parent patch
// between the handler's read of it and its write.
//
// The window is real and narrow: createPatch reads the parent, sets
// Superseded, and writes it back. Two operators editing the same patch at once
// land in it. A real store offers no way to ask for that moment, so the
// decorator chooses it.
type supersedeRace struct {
	store.Store
	patches *racingPatches
}

func (s supersedeRace) Patches() store.PatchStore { return s.patches }

type racingPatches struct {
	store.PatchStore

	mu    sync.Mutex
	armed bool
}

// arm makes the next read of a patch the one that gets overtaken.
//
// Inert until asked for, because the create path writes and reads patches
// before the test has anything to say about it.
func (p *racingPatches) arm() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.armed = true
}

func (p *racingPatches) Get(ctx context.Context, id model.PatchID) (model.Patch, error) {
	rec, err := p.PatchStore.Get(ctx, id)
	if err != nil {
		return rec, err
	}

	p.mu.Lock()
	fire := p.armed
	p.armed = false
	p.mu.Unlock()

	if fire {
		// The competing writer: it touches the same record, which moves its
		// Rev. The handler is now holding the version it read a moment ago,
		// which is exactly the state a second operator's request produces.
		other := rec
		other.Description = "written by somebody else"
		// p.Put and not p.PatchStore.Put: Put is not overridden here, so the
		// qualifier would say something that is not true of this type.
		if _, err := p.Put(ctx, other); err != nil {
			return rec, err
		}
	}
	return rec, nil
}

// TestTwoOperatorsEditingOnePatchGetAConflictAndNotAnInternalError.
//
// The write that supersedes a parent used to map every failure to 500
// internal.unexpected, including a compare-and-swap clash. A 500 tells an
// operator something is broken and to stop; what actually happened is that the
// chain moved under them and the request can be made again against its head.
// The taxonomy already has the answer -- 409 store.conflict -- and this route
// was not using it.
func TestTwoOperatorsEditingOnePatchGetAConflictAndNotAnInternalError(t *testing.T) {
	racing := &racingPatches{}

	h := newHarness(t,
		withConfig(),
		withStore(func(st store.Store) store.Store {
			racing.PatchStore = st.Patches()
			return supersedeRace{Store: st, patches: racing}
		}),
	)
	h.setupAndLogin(t)

	resp, raw := h.do(t, http.MethodPost, "/api/v1/patches", map[string]any{
		"name": "hostname",
		"body": "machine:\n  network:\n    hostname: node-1\n",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create: %d (%s)", resp.StatusCode, raw)
	}
	var first model.Patch
	if err := json.Unmarshal(raw, &first); err != nil {
		t.Fatalf("decode: %v", err)
	}

	racing.arm()

	resp, raw = h.do(t, http.MethodPost, "/api/v1/patches", map[string]any{
		"name":   "hostname",
		"body":   "machine:\n  network:\n    hostname: node-2\n",
		"parent": string(first.ID),
	})
	if resp.StatusCode >= 500 {
		t.Fatalf("a race between two operators answered %d: %s", resp.StatusCode, raw)
	}
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("the edit answered %d, want 409 (%s)", resp.StatusCode, raw)
	}

	p := decodeProblem(t, resp, raw)
	if p.Code != "store.conflict" {
		t.Errorf("code = %q, want store.conflict", p.Code)
	}
	if !strings.Contains(p.Detail, "current head") {
		t.Errorf("the refusal does not say what to do about it: %q", p.Detail)
	}
}

// The tests below hold the version check between plan and apply: an apply is
// refused when the node changed between the plan and the apply, and the
// refusal reaches the operator over the real router, the real Talos client and
// a simulated node.

const certSANPatch = "machine:\n  certSANs:\n    - 10.0.0.9\n"

// onlyClusterID reads the one cluster's id the way the apply body names it.
func (h *inventoryHarness) onlyClusterID(t *testing.T) string {
	t.Helper()

	resp, raw := h.do(t, http.MethodGet, "/api/v1/clusters", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("clusters: %d (%s)", resp.StatusCode, raw)
	}
	var list struct {
		Clusters []struct {
			ID string `json:"id"`
		} `json:"clusters"`
	}
	if err := json.Unmarshal(raw, &list); err != nil || len(list.Clusters) != 1 {
		t.Fatalf("decode the cluster list: %v (%s)", err, raw)
	}
	return list.Clusters[0].ID
}

// planDigest plans a patch over the route and returns the base_digest it
// carries ("" when the answer has none).
func (h *inventoryHarness) planDigest(t *testing.T, id model.MachineID, patch string) string {
	t.Helper()

	resp, raw := h.do(t, http.MethodPost, "/api/v1/machines/"+string(id)+"/config/plan",
		map[string]any{"patches": []string{patch}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("plan: %d (%s)", resp.StatusCode, raw)
	}
	var preview struct {
		BaseDigest string `json:"base_digest"`
	}
	if err := json.Unmarshal(raw, &preview); err != nil {
		t.Fatalf("decode preview: %v (%s)", err, raw)
	}
	return preview.BaseDigest
}

// applyBody opens the sudo window and sends an apply.
func (h *inventoryHarness) applyBody(t *testing.T, id model.MachineID, body map[string]any) (*http.Response, []byte) {
	t.Helper()

	h.openSudo(t)
	return h.do(t, http.MethodPost, "/api/v1/machines/"+string(id)+"/config/apply", body)
}

// configView reads the redacted configuration of the node.
func (h *inventoryHarness) configView(t *testing.T, id model.MachineID) string {
	t.Helper()

	resp, raw := h.do(t, http.MethodGet, "/api/v1/machines/"+string(id)+"/config", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("config: %d (%s)", resp.StatusCode, raw)
	}
	var view struct {
		Raw string `json:"raw"`
	}
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatalf("decode view: %v", err)
	}
	return view.Raw
}

// TestThePlanRouteCarriesTheDigestOfWhatItRead, over the route: the digest of
// what the plan read is stable for an unchanged node and moves with a change
// in a document that is not the first one.
func TestThePlanRouteCarriesTheDigestOfWhatItRead(t *testing.T) {
	h := newConfigHarness(t)
	id := h.adoptedMachine(t)

	first := h.planDigest(t, id, certSANPatch)
	second := h.planDigest(t, id, certSANPatch)
	if !driftDigest.MatchString(first) {
		t.Fatalf("base_digest is %q, want 64 lower-case hexadecimal characters", first)
	}
	if first != second {
		t.Errorf("two plans of an unchanged node carry %q and %q, want the same", first, second)
	}

	h.thirdParty(t, id, kubeletImagePatch)
	if third := h.planDigest(t, id, certSANPatch); third == first {
		t.Error("a plan after a change in the KubeletConfig document carries the old digest")
	}
}

// TestAnApplyOnAnUnchangedNodeStillLandsOverTheRoute: the refusal is for a
// changed node, not for every apply.
func TestAnApplyOnAnUnchangedNodeStillLandsOverTheRoute(t *testing.T) {
	h := newConfigHarness(t)
	id := h.adoptedMachine(t)
	h.openSudo(t)
	h.unlockEverything(t)
	cluster := h.onlyClusterID(t)

	digest := h.planDigest(t, id, certSANPatch)
	resp, raw := h.applyBody(t, id, map[string]any{
		"cluster": cluster, "patches": []string{certSANPatch}, "mode": "no-reboot", "base_digest": digest,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("apply: %d (%s)", resp.StatusCode, raw)
	}
	if !strings.Contains(h.configView(t, id), "10.0.0.9") {
		t.Error("the node does not carry the applied certSAN")
	}
}

// TestAnApplyAfterAForeignChangeIsRefusedOverTheRoute: an apply after a change
// made elsewhere is refused at the boundary with 409, its own code, a sentence,
// and the node heard nothing.
func TestAnApplyAfterAForeignChangeIsRefusedOverTheRoute(t *testing.T) {
	h := newConfigHarness(t)
	id := h.adoptedMachine(t)
	h.openSudo(t)
	h.unlockEverything(t)
	cluster := h.onlyClusterID(t)

	digest := h.planDigest(t, id, certSANPatch)
	h.thirdParty(t, id, kubeletImagePatch)
	sent := h.sim.Calls("ApplyConfiguration")

	resp, raw := h.applyBody(t, id, map[string]any{
		"cluster": cluster, "patches": []string{certSANPatch}, "mode": "no-reboot", "base_digest": digest,
	})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("apply after a foreign change: %d (%s), want 409", resp.StatusCode, raw)
	}
	if got := problemCode(raw); got != httpapi.CodeConfigChangedSincePlan {
		t.Errorf("the code is %q, want %q", got, httpapi.CodeConfigChangedSincePlan)
	}
	var problem struct {
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(raw, &problem); err != nil {
		t.Fatalf("decode the problem: %v", err)
	}
	if !strings.HasPrefix(problem.Detail, "Nothing was applied") {
		t.Errorf("the detail is %q, want a sentence that begins with 'Nothing was applied'", problem.Detail)
	}
	if got := h.sim.Calls("ApplyConfiguration"); got != sent {
		t.Errorf("the node heard %d ApplyConfiguration call(s) after the refusal, want none", got-sent)
	}

	view := h.configView(t, id)
	if !strings.Contains(view, "kubelet:v1.34.2") {
		t.Error("the third party's change is gone from the node")
	}
	if strings.Contains(view, "10.0.0.9") {
		t.Error("the refused patch reached the node")
	}

	records := h.auditPage(t, "?limit=100")
	body, err := json.Marshal(records.Items)
	if err != nil {
		t.Fatalf("marshal audit records: %v", err)
	}
	if !hasAction(records.Items, "config.apply") {
		t.Error("the refused apply is not in the audit archive")
	}
	if strings.Contains(string(body), "KubeletConfig.image") {
		t.Error("the sentence reached the audit archive: it holds the code, never the text")
	}
}

// TestAnApplyWithoutAUsableDigestIsRefusedOverTheRoute: the field is required,
// because an optional one would be a switch that skips the check, and there
// must be none.
func TestAnApplyWithoutAUsableDigestIsRefusedOverTheRoute(t *testing.T) {
	h := newConfigHarness(t)
	id := h.adoptedMachine(t)
	h.openSudo(t)
	h.unlockEverything(t)
	cluster := h.onlyClusterID(t)
	digest := h.planDigest(t, id, certSANPatch)

	for name, field := range map[string]any{
		"missing":           nil,
		"empty":             "",
		"63 characters":     digest[:63],
		"upper case":        strings.ToUpper(digest),
		"65 characters":     digest + "0",
		"not hexadecimal":   strings.Repeat("g", 64),
		"whitespace around": " " + digest + " ",
	} {
		t.Run(name, func(t *testing.T) {
			if name == "upper case" && field == digest {
				t.Fatal("precondition: the digest has no letter, so upper-casing it changes nothing")
			}
			sent := h.sim.Calls("ApplyConfiguration")
			body := map[string]any{"cluster": cluster, "patches": []string{certSANPatch}, "mode": "no-reboot"}
			if field != nil {
				body["base_digest"] = field
			}
			resp, raw := h.applyBody(t, id, body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("apply: %d (%s), want 400", resp.StatusCode, raw)
			}
			if got := problemCode(raw); got != "validation.failed" {
				t.Errorf("the code is %q, want validation.failed", got)
			}
			if !strings.Contains(string(raw), "base_digest") {
				t.Errorf("the answer does not name the field base_digest: %s", raw)
			}
			if got := h.sim.Calls("ApplyConfiguration"); got != sent {
				t.Errorf("the node heard an ApplyConfiguration call for a bad digest")
			}
		})
	}
}

// filesPatch writes a file on the node as root: the kind of change an
// Operator must not make, because it is the credentials the Admin-only routes
// guard by another door.
const filesPatch = "machine:\n  files:\n    - content: hello\n      permissions: 0o644\n      path: /var/tmp/hello\n      op: create\n"

// TestAnOperatorCannotApplyAnAdminOnlyConfigPath: an Operator may change a
// node's configuration, but a patch that writes files, pods or manifests is the
// same power as exec or the manifest apply, which are Admin-only. The refusal
// is on the diff, names the path, and the node hears nothing; an ordinary
// patch from the same Operator, and the same files patch from an Admin, are
// not refused.
func TestAnOperatorCannotApplyAnAdminOnlyConfigPath(t *testing.T) {
	h := newConfigHarness(t)
	id := h.adoptedMachine(t)
	h.openSudo(t)
	h.unlockEverything(t)
	cluster := h.onlyClusterID(t)

	if resp, raw := h.do(t, http.MethodPost, "/api/v1/users", map[string]string{
		"username": "operator-account", "password": newAccountPass, "role": string(model.RoleOperator),
	}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("creating the operator: %d (%s)", resp.StatusCode, raw)
	}
	op := h.asUser(t, "operator-account", newAccountPass)
	if got, raw := op.status(t, http.MethodPost, "/api/v1/auth/sudo",
		map[string]string{"password": newAccountPass}); got != http.StatusNoContent {
		t.Fatalf("operator sudo: %d (%s)", got, raw)
	}

	apply := func(c interface {
		status(*testing.T, string, string, any, ...reqOpt) (int, []byte)
	}, patch string) (int, []byte) {
		digest := h.planDigest(t, id, patch)
		return c.status(t, http.MethodPost, "/api/v1/machines/"+string(id)+"/config/apply", map[string]any{
			"cluster": cluster, "patches": []string{patch}, "mode": "no-reboot", "base_digest": digest,
		})
	}

	sent := h.sim.Calls("ApplyConfiguration")
	got, raw := apply(op, filesPatch)
	if got != http.StatusForbidden || !strings.Contains(string(raw), "config.admin_only_paths") ||
		!strings.Contains(string(raw), ".machine.files") {
		t.Errorf("an operator applies a files patch: %d (%s), want 403 config.admin_only_paths naming .machine.files", got, raw)
	}
	if h.sim.Calls("ApplyConfiguration") != sent {
		t.Error("the node heard an apply the Operator was refused")
	}

	// A document beside the first one: the kubelet's image is code on the node.
	got, raw = apply(op, kubeletImagePatch)
	if got != http.StatusForbidden || !strings.Contains(string(raw), "config.admin_only_paths") ||
		!strings.Contains(string(raw), "KubeletConfig.image") {
		t.Errorf("an operator changes the kubelet image: %d (%s), want 403 config.admin_only_paths naming KubeletConfig.image", got, raw)
	}
	if h.sim.Calls("ApplyConfiguration") != sent {
		t.Error("the node heard an apply the Operator was refused")
	}

	if got, raw := apply(op, certSANPatch); got != http.StatusOK {
		t.Errorf("an operator applies an ordinary patch: %d (%s), want 200", got, raw)
	}

	adm := &adminClient{h: h}
	if got, raw := apply(adm, filesPatch); got == http.StatusForbidden {
		t.Errorf("an admin applies the files patch: %d (%s), want it not refused for role", got, raw)
	}
}

// adminClient sends as the harness's own signed-in admin.
type adminClient struct{ h *inventoryHarness }

func (a *adminClient) status(t *testing.T, method, path string, body any, opts ...reqOpt) (int, []byte) {
	t.Helper()
	resp, raw := a.h.do(t, method, path, body, opts...)
	return resp.StatusCode, raw
}

// operatorApply signs an Operator in and returns a function that plans a patch
// as the harness's admin and applies it as that Operator.
func (h *inventoryHarness) operatorApply(t *testing.T, id model.MachineID) func(patch string) (int, []byte) {
	t.Helper()

	h.openSudo(t)
	h.unlockEverything(t)
	cluster := h.onlyClusterID(t)

	if resp, raw := h.do(t, http.MethodPost, "/api/v1/users", map[string]string{
		"username": "operator-account", "password": newAccountPass, "role": string(model.RoleOperator),
	}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("creating the operator: %d (%s)", resp.StatusCode, raw)
	}
	op := h.asUser(t, "operator-account", newAccountPass)
	if got, raw := op.status(t, http.MethodPost, "/api/v1/auth/sudo",
		map[string]string{"password": newAccountPass}); got != http.StatusNoContent {
		t.Fatalf("operator sudo: %d (%s)", got, raw)
	}

	return func(patch string) (int, []byte) {
		digest := h.planDigest(t, id, patch)
		return op.status(t, http.MethodPost, "/api/v1/machines/"+string(id)+"/config/apply", map[string]any{
			"cluster": cluster, "patches": []string{patch}, "mode": "no-reboot", "base_digest": digest,
		})
	}
}

// refusedForRole asserts a 403 config.admin_only_paths naming path, and that
// the node heard nothing.
func (h *inventoryHarness) refusedForRole(t *testing.T, apply func(string) (int, []byte), patch, path string) []byte {
	t.Helper()

	sent := h.sim.Calls("ApplyConfiguration")
	got, raw := apply(patch)
	if got != http.StatusForbidden || !strings.Contains(string(raw), "config.admin_only_paths") ||
		!strings.Contains(string(raw), path) {
		t.Errorf("operator applies %q: %d (%s), want 403 config.admin_only_paths naming %s", patch, got, raw, path)
	}
	if h.sim.Calls("ApplyConfiguration") != sent {
		t.Errorf("the node heard an apply of %q the Operator was refused", patch)
	}
	return raw
}

// TestAnOperatorCannotReplaceASecret: both sides of the diff are redacted, so
// replacing a secret that already exists looks like no change at all. The
// authorization has to see it anyway, and no value may come back.
func TestAnOperatorCannotReplaceASecret(t *testing.T) {
	h := newConfigHarness(t)
	id := h.adoptedMachine(t)
	apply := h.operatorApply(t, id)

	other, err := talossim.NewCluster("other", "https://192.168.1.42:6443")
	if err != nil {
		t.Fatalf("NewCluster: %v", err)
	}
	ca := base64.StdEncoding.EncodeToString(other.Secrets.Certs.OS.Crt)
	caKey := base64.StdEncoding.EncodeToString(other.Secrets.Certs.OS.Key)
	secrets := []string{
		caKey,
		string(other.Secrets.TrustdInfo.Token), other.Secrets.Secrets.BootstrapToken,
		string(h.cluster.Secrets.TrustdInfo.Token), h.cluster.Secrets.Secrets.BootstrapToken,
		base64.StdEncoding.EncodeToString(h.cluster.Secrets.Certs.OS.Key),
	}

	for path, patch := range map[string]string{
		".machine.token": "machine:\n  token: " + other.Secrets.TrustdInfo.Token + "\n",
		".cluster.token": "cluster:\n  token: " + other.Secrets.Secrets.BootstrapToken + "\n",
		".machine.ca":    "machine:\n  ca:\n    crt: " + ca + "\n    key: " + caKey + "\n",
	} {
		raw := h.refusedForRole(t, apply, patch, path)
		for _, secret := range secrets {
			if strings.Contains(string(raw), secret) {
				t.Errorf("the refusal for %s carries a secret", path)
			}
		}
	}

	records, err := json.Marshal(h.auditPage(t, "?limit=100").Items)
	if err != nil {
		t.Fatalf("marshal records: %v", err)
	}
	for _, secret := range secrets {
		if strings.Contains(string(records), secret) {
			t.Error("a secret reached the audit archive")
		}
	}
}

// TestTwoHarmlessStringsDoNotHideAChange: the sweep for private keys used to
// run over the whole encoded document, so a BEGIN marker in one value and an
// END marker in a later one removed everything between them from the diff.
func TestTwoHarmlessStringsDoNotHideAChange(t *testing.T) {
	h := newConfigHarness(t)
	id := h.adoptedMachine(t)
	apply := h.operatorApply(t, id)

	patch := "machine:\n" +
		"  certSANs:\n    - \"-----BEGIN PRIVATE KEY-----\"\n" +
		"  kubelet:\n    extraMounts:\n      - destination: /var/mnt\n        type: bind\n" +
		"        source: /\n        options:\n          - rbind\n          - rw\n" +
		"  nodeLabels:\n    note: \"-----END PRIVATE KEY-----\"\n"

	// The generated configuration has no kubelet section, so the mount arrives
	// with the whole section.
	h.refusedForRole(t, apply, patch, ".machine.kubelet")

	_, raw := h.do(t, http.MethodPost, "/api/v1/machines/"+string(id)+"/config/plan",
		map[string]any{"patches": []string{patch}})
	if !strings.Contains(string(raw), "/var/mnt") {
		t.Errorf("the plan's diff does not show the mount: %s", raw)
	}
}

// TestAnOperatorReachesOnlyNodeSettings: what an Operator may change is a
// list, and everything else is an Admin's.
func TestAnOperatorReachesOnlyNodeSettings(t *testing.T) {
	h := newConfigHarness(t)
	id := h.adoptedMachine(t)
	apply := h.operatorApply(t, id)

	for path, patch := range map[string]string{
		".machine.features.kubernetesTalosAPIAccess": "machine:\n  features:\n    kubernetesTalosAPIAccess:\n" +
			"      enabled: true\n      allowedRoles:\n        - os:admin\n      allowedKubernetesNamespaces:\n        - default\n",
		".machine.kubelet":               "machine:\n  kubelet:\n    image: registry.example.com/kubelet:v1.34.0\n",
		".cluster.proxy":                 "cluster:\n  proxy:\n    image: registry.example.com/kube-proxy:v1.34.0\n",
		".cluster.network":               "cluster:\n  network:\n    cni:\n      name: custom\n      urls:\n        - https://example.com/cni.yaml\n",
		".cluster.externalCloudProvider": "cluster:\n  externalCloudProvider:\n    enabled: true\n    manifests:\n      - https://example.com/ccm.yaml\n",
		".machine.sysctls":               "machine:\n  sysctls:\n    kernel.core_pattern: \"|/var/tmp/x\"\n",
	} {
		h.refusedForRole(t, apply, patch, path)
	}

	for _, patch := range []string{
		certSANPatch,
		"machine:\n  time:\n    servers:\n      - time.example.com\n",
	} {
		if got, raw := apply(patch); got != http.StatusOK {
			t.Errorf("operator applies %q: %d (%s), want 200", patch, got, raw)
		}
	}
}
