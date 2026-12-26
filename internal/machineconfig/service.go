// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package machineconfig

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"

	"github.com/holzcloud/holzkube-manager/internal/model"
	"github.com/holzcloud/holzkube-manager/internal/talos"
)

var (
	// ErrStagedAlreadyPending reports a second staged apply while one is
	// already waiting for the next boot.
	//
	// Talos accepts it and silently replaces the first, which is the worst
	// available outcome: the operator staged two changes and exactly one of
	// them will happen, with nothing anywhere saying which.
	ErrStagedAlreadyPending = errors.New("machineconfig: a staged configuration is already waiting for the next boot")

	// ErrDryRun reports that this instance was started with --dry-run and
	// cannot apply anything. It is not a failure of the request.
	ErrDryRun = errors.New("machineconfig: this instance runs in dry-run mode and applies nothing")

	// ErrNoRebootMode reports a reboot apply for a node whose Talos has no such
	// mode. It is refused here so the answer says what to do instead.
	ErrNoRebootMode = errors.New("machineconfig: Talos 1.14 and later have no reboot apply mode: apply in staged mode, then restart the node")
)

// Connector opens a client to a machine, exactly as the jobs package takes
// one: this package has no business knowing about the inventory.
type Connector func(ctx context.Context, id model.MachineID) (*talos.ClusterClient, error)

// Deps is what the service needs.
type Deps struct {
	Connect Connector

	// Mode carries whether this process may mutate. It is the value itself
	// rather than a boolean, for the reason httpapi.Deps states: it is what a
	// caller hands talos.NewClusterClient, so one field answers both "may we"
	// and "what do I pass".
	Mode talos.Mode

	Now func() time.Time
}

// Service is the config domain.
type Service struct {
	deps Deps

	mu sync.Mutex
	// staged records which machines have a configuration waiting for their
	// next boot, and what it was.
	//
	// In memory, and therefore lost on restart -- which is a real limitation
	// and is stated in the doc of StagedPending rather than hidden. The
	// alternative, a stored flag, would be a claim about a node that only the
	// node can answer, and it would go stale the moment somebody rebooted the
	// node outside holzkube-manager.
	staged map[model.MachineID]stagedRecord
	seq    uint64

	// memo holds the redacted text of recent plans, for the sentence of a
	// refusal. Its own lock: it is not s.mu's business.
	memo *planMemo

	// locks has one slot per node that has been applied to: an apply holds it
	// from before it reads the node until its RPC is over. A channel
	// and not a mutex, so that the wait can end with the request's context.
	lockMu sync.Mutex
	locks  map[model.MachineID]chan struct{}
}

type stagedRecord struct {
	At     time.Time
	Digest string

	// applying marks a claim whose RPC is still in flight. It blocks a second
	// staged apply but is not yet something the screen may report as waiting.
	applying bool
	seq      uint64
}

// New builds a service.
func New(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Service{
		deps:   d,
		staged: map[model.MachineID]stagedRecord{},
		memo:   newPlanMemo(planMemoPerNode, planMemoMaxBytes, planMemoLifetime, d.Now),
		locks:  map[model.MachineID]chan struct{}{},
	}
}

// View is a node's configuration as the screen shows it.
//
// Both fields are redacted. There is no unredacted field on this type and no
// flag that produces one: the type is the contract, and a caller cannot ask
// for the secrets by mistake.
type View struct {
	Machine model.MachineID `json:"machine"`

	// Raw is the configuration as YAML, redacted.
	Raw string `json:"raw"`

	// Rendered is the same document with comments and defaults filled in,
	// redacted. It is what an operator reads; Raw is what they diff.
	Rendered string `json:"rendered"`

	// ReadAt is when the node answered.
	ReadAt time.Time `json:"read_at"`

	// StagedPending reports that a configuration is waiting for this node's
	// next boot *as far as this process knows*.
	//
	// The qualifier is the honest part and it is why the field is named on the
	// wire rather than folded into a boolean somewhere: the record is in
	// memory, so a restart of holzkube-manager forgets it, and a reboot performed
	// outside holzkube-manager clears it on the node without clearing it here. It is
	// a guard against the common mistake -- staging twice in one sitting --
	// and not a claim about the node.
	StagedPending bool      `json:"staged_pending"`
	StagedAt      time.Time `json:"staged_at,omitzero"`
}

// Get reads a node's configuration and redacts it.
func (s *Service) Get(ctx context.Context, id model.MachineID) (View, error) {
	raw, err := s.read(ctx, id)
	if err != nil {
		return View{}, err
	}

	redacted, err := Redact(raw)
	if err != nil {
		return View{}, err
	}

	rendered, err := renderFull(raw)
	if err != nil {
		return View{}, err
	}
	renderedRedacted, err := Redact(rendered)
	if err != nil {
		return View{}, err
	}

	v := View{
		Machine:  id,
		Raw:      string(redacted),
		Rendered: string(renderedRedacted),
		ReadAt:   s.deps.Now().UTC(),
	}

	s.mu.Lock()
	if rec, ok := s.staged[id]; ok && !rec.applying {
		v.StagedPending = true
		v.StagedAt = rec.At
	}
	s.mu.Unlock()

	return v, nil
}

// Preview is what a set of patches would do to a node.
type Preview struct {
	Machine model.MachineID `json:"machine"`

	Diff    Diff    `json:"diff"`
	Verdict Verdict `json:"verdict"`

	// Result is the patched configuration, redacted. It is here so the
	// operator can read the whole thing rather than only the changes; it is
	// the fourth of Redact's five exits.
	Result string `json:"result"`

	// Idempotent reports whether applying these patches twice is the same as
	// applying them once. A false here is nearly always a patch that
	// appends to a list.
	Idempotent bool `json:"idempotent"`

	// Valid reports whether Talos itself accepts the result, and Validation is
	// what it said.
	Valid      bool     `json:"valid"`
	Validation []string `json:"validation,omitempty"`

	// BaseDigest is the digest of the snapshot of the active configuration this
	// plan was made from, all documents, redacted and normalised (Snapshot). The
	// apply must send it back: it is how the apply knows whether somebody else
	// changed the node in between. It is a precondition and not a permission, and
	// it is no secret.
	BaseDigest string `json:"base_digest"`

	// AdminOnly is the changed paths that only an Admin may change, taken from
	// the unredacted comparison. It is for the authorization of an apply and is
	// not part of the response.
	AdminOnly []string `json:"-"`
}

// Plan computes the diff, the mode and the validation for a set of patches
// without touching the node.
func (s *Service) Plan(ctx context.Context, id model.MachineID, patches []string) (Preview, error) {
	base, version, err := s.readVersioned(ctx, id)
	if err != nil {
		return Preview{}, err
	}

	patched, err := ApplyPatches(base, patches)
	if err != nil {
		return Preview{}, err
	}

	diff, err := Compare(base, patched)
	if err != nil {
		return Preview{}, err
	}

	adminOnly, err := adminOnlyChanges(base, patched)
	if err != nil {
		return Preview{}, err
	}

	redacted, err := Redact(patched)
	if err != nil {
		return Preview{}, err
	}

	// The digest is of what was read, not of what the patches would make of it:
	// it protects the match with the node's state, not the text of a patch. A
	// snapshot that cannot be made fails the plan; a plan without a digest could
	// never be applied.
	snap, err := Snapshot(base)
	if err != nil {
		return Preview{}, err
	}
	s.memo.remember(id, snap)

	p := Preview{
		Machine:    id,
		Diff:       diff,
		Verdict:    ModeForVersion(diff.Paths, version),
		Result:     string(redacted),
		BaseDigest: snap.Digest,
		AdminOnly:  adminOnly,
	}

	// Idempotence is checked per plan rather than per patch, because what the
	// operator is about to do is the whole set: two patches that are each
	// idempotent can still be non-idempotent together.
	idempotent, err := idempotentSet(base, patches)
	if err != nil {
		return Preview{}, err
	}
	p.Idempotent = idempotent

	p.Valid, p.Validation = validate(patched)
	return p, nil
}

// Apply sends a configuration to a node.
//
// It refuses a second staged apply rather than letting Talos replace
// the first silently, and it refuses everything while the process is in
// dry-run.
//
// baseDigest is the BaseDigest of the plan the operator looked at. It is
// required: an empty one is refused, so that leaving it out is no way to skip
// the check. The apply reads the node again and refuses with
// ErrChangedSincePlan when what it reads is not what the plan was made from.
func (s *Service) Apply(ctx context.Context, id model.MachineID, patches []string, mode Mode, baseDigest string) (talos.ApplyResult, error) {
	if s.deps.Mode.DryRun {
		return talos.ApplyResult{}, ErrDryRun
	}
	if baseDigest == "" {
		return talos.ApplyResult{}, ErrBaseDigestRequired
	}

	// One apply per node at a time, from the check to the end of the RPC. Two
	// applies planned against the same state would otherwise both read it, both
	// pass the check and the second would overwrite the first without a word.
	// Taken before the staged claim and released on every path out.
	release, err := s.lockMachine(ctx, id)
	if err != nil {
		return talos.ApplyResult{}, err
	}
	defer release()

	// The pending check and the marker are one step under the lock. Checking
	// first and recording after the (slow) RPC let two concurrent staged applies
	// both see "nothing pending", and Talos would keep exactly one of them.
	var commit func(details string)
	var abort func()
	if mode == ModeStaged {
		var err error
		commit, abort, err = s.reserveStaged(id)
		if err != nil {
			return talos.ApplyResult{}, err
		}
	}

	result, err := s.apply(ctx, id, patches, mode, baseDigest)
	if err != nil {
		if abort != nil {
			abort()
		}
		return talos.ApplyResult{}, err
	}

	if commit != nil {
		commit(result.Details)
	}

	// A reboot or a try applies now and leaves nothing staged, so anything
	// this process was remembering about the node is no longer true.
	if mode == ModeReboot || mode == ModeTry {
		s.mu.Lock()
		delete(s.staged, id)
		s.mu.Unlock()
	}

	return result, nil
}

// lockMachine takes the node's slot, waiting for it as long as ctx allows. It
// serialises Apply of this service only: Plan and Get never wait, and the jobs of
// an upgrade or a CA rotation read and write within milliseconds and have no plan
// a digest could belong to. The returned release may be called more than once.
func (s *Service) lockMachine(ctx context.Context, id model.MachineID) (func(), error) {
	s.lockMu.Lock()
	slot, ok := s.locks[id]
	if !ok {
		slot = make(chan struct{}, 1)
		s.locks[id] = slot
	}
	s.lockMu.Unlock()

	select {
	case slot <- struct{}{}:
	case <-ctx.Done():
		return nil, &applyBusyError{cause: ctx.Err()}
	}
	var once sync.Once
	return func() { once.Do(func() { <-slot }) }, nil
}

// apply is the RPC half of Apply: read, check, patch, send.
//
// One client does all of it, and one reading serves both the check and the
// patch. A second reading between them would put the check and the patch on
// different bytes, and a client opened a second time widens the window in which
// somebody else can write -- Talos knows no precondition on the request, so the
// window can be made short and not closed.
//
// The patch goes onto the bytes just read and not onto anything the plan held:
// a secret rotated by somebody else since the plan is carried forward, not
// reverted (the digest does not see secrets, by design).
func (s *Service) apply(ctx context.Context, id model.MachineID, patches []string, mode Mode, baseDigest string) (talos.ApplyResult, error) {
	cc, err := s.deps.Connect(ctx, id)
	if err != nil {
		return talos.ApplyResult{}, err
	}
	defer cc.Close() //nolint:errcheck // the apply's verdict is not a close error's to change

	base, err := cc.MachineConfigYAML(ctx)
	if err != nil {
		return talos.ApplyResult{}, err
	}

	if mode == ModeReboot {
		version, err := cc.Version(ctx)
		if err != nil {
			return talos.ApplyResult{}, err
		}
		if talos.NoRebootApplyMode(version) {
			return talos.ApplyResult{}, ErrNoRebootMode
		}
	}

	// Strictly before ApplyConfigurationWithMode: the observer of the drift
	// baseline hangs in that method, and a refusal in front of it never reaches
	// it, so a refused apply leaves no expectation behind.
	if err := s.checkBase(id, base, baseDigest); err != nil {
		return talos.ApplyResult{}, err
	}

	patched, err := ApplyPatches(base, patches)
	if err != nil {
		return talos.ApplyResult{}, err
	}

	return cc.ApplyConfigurationWithMode(ctx, patched, string(mode))
}

// checkBase refuses when the configuration just read is not the one the plan
// was made from. A snapshot that cannot be made is returned as it is: a check
// that cannot be done is not a check that passed.
func (s *Service) checkBase(id model.MachineID, raw []byte, baseDigest string) error {
	snap, err := Snapshot(raw)
	if err != nil {
		return err
	}
	if snap.Digest == baseDigest {
		return nil
	}

	// The sentence says what changed, and for that it needs the plan's state. It
	// comes from process memory and may be gone (a restart, the limits of the
	// memo); the refusal does not depend on it. CompareDocuments and not Compare:
	// Compare reads only the first document, and a change in KubeletConfig would
	// give a sentence with nothing in it.
	before, ok := s.memo.recall(id, baseDigest)
	if !ok {
		return &ChangedSincePlanError{}
	}
	diff, err := CompareDocuments(before, snap.Text)
	if err != nil {
		return &ChangedSincePlanError{}
	}
	return &ChangedSincePlanError{Known: true, Changes: diff.Changes}
}

// reserveStaged refuses when a staged configuration is pending and otherwise
// records the claim in the same critical section, so a second caller is refused
// while the first is still talking to the node. commit fills the claim in once
// the node accepted it; abort withdraws it when the apply failed -- only if it is
// still this call's claim, which a reboot job clearing it in between would have
// made untrue.
func (s *Service) reserveStaged(id model.MachineID) (commit func(details string), abort func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if rec, pending := s.staged[id]; pending {
		return nil, nil, fmt.Errorf(
			"%w: one was staged at %s. Talos would replace it without saying so, and exactly "+
				"one of the two changes would happen. Reboot the node to apply the first, or "+
				"apply this one immediately instead",
			ErrStagedAlreadyPending, rec.At.Format(time.RFC3339))
	}

	s.seq++
	mine := s.seq
	s.staged[id] = stagedRecord{At: s.deps.Now().UTC(), seq: mine, applying: true}

	commit = func(details string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if rec, ok := s.staged[id]; ok && rec.seq == mine {
			rec.Digest, rec.applying = details, false
			s.staged[id] = rec
		}
	}
	abort = func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if rec, ok := s.staged[id]; ok && rec.seq == mine {
			delete(s.staged, id)
		}
	}
	return commit, abort, nil
}

// ClearStaged forgets that a node has a staged configuration.
//
// It is what a reboot job calls, and what an operator can call when they know
// the node booted outside holzkube-manager. It exists because the alternative --
// a guard nobody can clear -- is a guard people work around.
func (s *Service) ClearStaged(id model.MachineID) {
	s.mu.Lock()
	delete(s.staged, id)
	s.mu.Unlock()
}

// read fetches a node's current configuration.
func (s *Service) read(ctx context.Context, id model.MachineID) ([]byte, error) {
	cc, err := s.deps.Connect(ctx, id)
	if err != nil {
		return nil, err
	}
	defer cc.Close() //nolint:errcheck // the read's verdict is its own

	return cc.MachineConfigYAML(ctx)
}

// readVersioned is read with the node's Talos version, from the same client.
func (s *Service) readVersioned(ctx context.Context, id model.MachineID) ([]byte, string, error) {
	cc, err := s.deps.Connect(ctx, id)
	if err != nil {
		return nil, "", err
	}
	defer cc.Close() //nolint:errcheck // the read's verdict is its own

	raw, err := cc.MachineConfigYAML(ctx)
	if err != nil {
		return nil, "", err
	}
	version, err := cc.Version(ctx)
	if err != nil {
		return nil, "", err
	}
	return raw, version, nil
}

// renderFull re-encodes a configuration with its comments and defaults, which
// is the "rendered" half of the configuration view.
func renderFull(raw []byte) ([]byte, error) {
	provider, err := configloader.NewFromBytes(raw)
	if err != nil {
		return nil, fmt.Errorf("machineconfig: the configuration did not parse: %w", err)
	}
	out, err := provider.EncodeBytes(encoder.WithComments(encoder.CommentsAll))
	if err != nil {
		return nil, fmt.Errorf("machineconfig: render the configuration: %w", err)
	}
	return out, nil
}

// validate asks Talos's own validator whether a configuration is acceptable.
func validate(raw []byte) (bool, []string) {
	provider, err := configloader.NewFromBytes(raw)
	if err != nil {
		return false, []string{err.Error()}
	}

	// The container mode, because that is the weakest of the three: it is the
	// one whose requirements a metal node also meets, so a configuration that
	// passes here passes everywhere, and one that fails is wrong regardless of
	// where it would run.
	// ValidateAsClient and not Validate, and machinery v1.14 deprecating the
	// latter is what made the distinction visible rather than what created it.
	// Validate is the in-Talos variant: it is allowed to check things that are
	// only knowable on the node itself. This process runs beside the cluster
	// and never on it, so asking the node's question here can only produce a
	// verdict about a machine that is not this one.
	warnings, err := provider.ValidateAsClient(validationMode{})
	messages := append([]string(nil), warnings...)
	if err != nil {
		messages = append(messages, err.Error())
		return false, messages
	}
	return true, messages
}

// validationMode is the RuntimeMode Talos's validator asks for.
//
// It reports itself as not requiring an installed disk, which is what makes
// the validation a statement about the document rather than about the machine
// it happens to be run on.
type validationMode struct{}

func (validationMode) String() string        { return "holzkube-manager" }
func (validationMode) RequiresInstall() bool { return false }
func (validationMode) InContainer() bool     { return false }

// idempotentSet reports whether applying the whole set twice is the same as
// once.
func idempotentSet(base []byte, patches []string) (bool, error) {
	once, err := ApplyPatches(base, patches)
	if err != nil {
		return false, err
	}
	twice, err := ApplyPatches(once, patches)
	if err != nil {
		return false, err
	}
	return string(once) == string(twice), nil
}
