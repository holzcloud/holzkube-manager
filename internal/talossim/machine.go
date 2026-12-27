// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package talossim

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
	"hash/fnv"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/siderolabs/talos/pkg/machinery/api/common"
	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/api/storage"
)

// nodeState is the mutable state of the simulated machine.
//
// It is the shape internal/auth's Limiter uses for its per-source state: one
// struct, one mutex, and every method taking the lock for the whole of its
// work. It lives on the Server rather than inside a handler closure because
// the scenario engine mutates it from outside a call -- a closure would make
// the state reachable only from the RPC that captured it.
//
// The rule this type exists to keep is that a mutation must be observable
// through a later read. A Bootstrap that only sets a flag nothing reports is
// indistinguishable from a Bootstrap that did nothing, and a simulator whose
// mutations are invisible is easier to satisfy than a real node.
type nodeState struct {
	mu sync.Mutex

	now func() time.Time

	hostname string
	version  string

	// staged is a configuration waiting for the next boot.
	staged []byte

	bootstrapped   bool
	bootstrapCalls int

	// worker is a node of a simulated cluster that is not a control-plane node.
	// It never runs etcd, and its kubelet runs from the start: a worker is not
	// bootstrapped, it joins. Set from the options and never changed.
	worker bool

	// uploadedSnapshot is what EtcdRecover has left on the node, and
	// recoveredFrom is what a recovery bootstrap then started etcd from.
	//
	// They are two fields and not one because uploading and recovering are two
	// operations on a real node, and the interesting failure lives between
	// them: a recovery bootstrap on a node that has no uploaded snapshot must
	// refuse, and a simulator with one field could not tell that state apart
	// from "recovered successfully".
	uploadedSnapshot []byte
	recoveredFrom    []byte
	recoverCalls     int

	reboots  int
	lastBoot time.Time

	// installed is a version written to disk and not booted yet.
	installed string

	// images is what ImagePull has put on this node. Upgrade refuses a
	// reference that is not here, which is what makes the two-call shape the
	// real LifecycleService requires testable rather than a claim in a
	// comment.
	images map[string]bool

	// removedMembers is what EtcdRemoveMemberByID has taken out of this node's
	// idea of the membership.
	removedMembers map[uint64]bool

	// ring is the etcd membership shared with other simulated nodes; nil
	// means this node is a cluster of one.
	ring *EtcdRing

	resets     int
	leaves     int
	poweredOff bool

	// shutdowns and forcedShutdowns count Shutdown RPCs, the second only those
	// that asked Talos to skip its own cordon and drain; lastRebootMode is the
	// mode the last Reboot asked for. A force-stop and a stop reach the same
	// RPC, and the only difference between them is this one flag -- so a test
	// asserting which one happened has to be able to read the flag back.
	shutdowns       int
	forcedShutdowns int
	lastRebootMode  string

	// powerOns counts the times something outside the node switched it back
	// on -- Wake-on-LAN, in the product. stayDown makes the next Reboot leave
	// the node off instead of bringing it back, which is a node that does not
	// survive its reboot: the case a rolling restart has to stop at.
	powerOns int
	stayDown bool

	// onReboot runs when a reboot begins.
	onReboot func()

	// stayUp makes a Reboot accepted and not performed: the node goes on
	// answering with the boot time it had. It is the few seconds on real
	// hardware between a node accepting a reboot and going down, stretched
	// out -- the window in which "it answers" is not "it is back".
	stayUp bool

	// bootTakes is Options.BootTakes.
	bootTakes time.Duration

	appliedConfigs int

	// wiped is every user disk a reset has wiped, by device path, and
	// wipedPartitions every system volume a reset has wiped, by label.
	wiped           []string
	wipedPartitions []string

	// resetIgnored accepts a Reset and does nothing, which a real node does
	// when the reset sequence fails after the call was answered.
	resetIgnored bool

	// rebootHeld wipes and does not reboot yet, which is a node between
	// emptying a volume and going down.
	rebootHeld bool

	// recoveryFails accepts a recovery bootstrap and restores nothing, and
	// recoveryNotReady refuses that many of them first, as a node does while
	// it is still starting.
	recoveryFails    bool
	recoveryNotReady int
}

// NodeState is a snapshot of the simulated machine's mutable state.
//
// It is a value rather than a live view on purpose: a caller holding it cannot
// race the server, and a test comparing two snapshots is comparing two facts
// rather than one pointer with itself.
type NodeState struct {
	// Hostname and Version are what the node currently reports. They are not
	// the Options it was built with: a scenario may change either.
	Hostname string
	Version  string

	// Bootstrapped is whether etcd has been started on this node.
	Bootstrapped bool

	// BootstrapCalls counts every Bootstrap RPC, including the ones refused
	// because the node was already bootstrapped. A refusal is still a call,
	// and a test asserting that the second one was refused needs to see it.
	BootstrapCalls int

	// Reboots counts completed Reboot RPCs; LastBoot is when the node last
	// came up, which is what the service list reports as each service's last
	// state change.
	Reboots  int
	LastBoot time.Time

	// Resets counts completed Reset RPCs. PoweredOff is true once the node has
	// been shut down, or reset without a reboot; a powered-off node answers
	// Unavailable rather than answering normally.
	Resets int

	// WipedUserDisks are the user disks resets have wiped, by device path.
	WipedUserDisks []string

	// EtcdLeaves counts completed EtcdLeaveCluster RPCs, so a test can see a
	// leave that was not repeated.
	EtcdLeaves int
	PoweredOff bool

	// AppliedConfigs counts configurations actually applied. A dry-run apply
	// is not counted, because a dry run that changed the node would not be one.
	AppliedConfigs int

	// Shutdowns counts Shutdown RPCs and ForcedShutdowns the ones that asked
	// Talos to skip its own cordon and drain. LastRebootMode is the mode the
	// last Reboot asked for: "DEFAULT", "POWERCYCLE" or "FORCE", empty before
	// the first one. PowerOns counts the times the node was switched back on
	// from outside, which is what Wake-on-LAN does.
	Shutdowns       int
	ForcedShutdowns int
	LastRebootMode  string
	PowerOns        int

	// RecoverCalls counts EtcdRecover uploads. UploadedSnapshot is what the
	// last one left on the node; RecoveredFrom is what a recovery bootstrap
	// then started etcd from.
	//
	// The last two are separate for the reason acceptSnapshot gives: an upload
	// that succeeded and a recovery that was never asked for is a cluster
	// running its old etcd while somebody believes it was restored, and a test
	// can only tell those apart if the simulator can.
	RecoverCalls     int
	UploadedSnapshot []byte
	RecoveredFrom    []byte

	// WipedPartitions are the system volumes resets have wiped, by label. A
	// reset naming none wipes the whole system disk and records STATE and
	// EPHEMERAL.
	WipedPartitions []string
}

func newNodeState(opts Options) *nodeState {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	n := &nodeState{
		now:          now,
		hostname:     opts.Hostname,
		version:      opts.TalosVersion,
		lastBoot:     now(),
		bootstrapped: opts.Bootstrapped,
		worker:       opts.Cluster != nil && !opts.ControlPlane,
		bootTakes:    opts.BootTakes,
		ring:         opts.EtcdRing,
	}
	if n.ring != nil && opts.Bootstrapped {
		n.ring.join(opts.Hostname)
	}
	return n
}

// snapshot returns the current state as a value.
// pullImage records that an image is on the node.
func (n *nodeState) pullImage(ref string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.images == nil {
		n.images = map[string]bool{}
	}
	n.images[ref] = true
}

// hasImage reports whether an image has been pulled.
func (n *nodeState) hasImage(ref string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.images[ref]
}

// install records a new system on disk. What the node reports does not change
// until it boots into it.
func (n *nodeState) install(version string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.installed = version
}

// bootInstalled makes a boot run what was installed. The caller holds mu.
func (n *nodeState) bootInstalled() {
	if n.installed != "" {
		n.version, n.installed = n.installed, ""
	}
}

// isTalos112 is a node older than the APIs Talos 1.13 added.
func (n *nodeState) isTalos112() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return strings.HasPrefix(strings.TrimPrefix(n.version, "v"), "1.12.")
}

// removeMember drops a member from this node's idea of the etcd membership.
func (n *nodeState) removeMember(id uint64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.removedMembers == nil {
		n.removedMembers = map[uint64]bool{}
	}
	n.removedMembers[id] = true
}

// leaveEtcd stops etcd on this node.
//
// The node stops reporting itself as bootstrapped, which makes every Etcd*
// read refuse exactly as it does on a node that was never bootstrapped. Those
// two states are genuinely indistinguishable from outside on a real node, and
// a simulator that distinguished them would let a test rely on a difference
// that is not there.
func (n *nodeState) leaveEtcd() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.leaves++
	n.bootstrapped = false
	n.ring.leave(n.hostname)
}

func (n *nodeState) snapshot() NodeState {
	n.mu.Lock()
	defer n.mu.Unlock()

	return NodeState{
		Hostname:        n.hostname,
		Version:         n.version,
		Bootstrapped:    n.bootstrapped,
		BootstrapCalls:  n.bootstrapCalls,
		Reboots:         n.reboots,
		LastBoot:        n.lastBoot,
		Resets:          n.resets,
		WipedUserDisks:  slices.Clone(n.wiped),
		EtcdLeaves:      n.leaves,
		PoweredOff:      n.poweredOff,
		AppliedConfigs:  n.appliedConfigs,
		RecoverCalls:    n.recoverCalls,
		Shutdowns:       n.shutdowns,
		ForcedShutdowns: n.forcedShutdowns,
		LastRebootMode:  n.lastRebootMode,
		PowerOns:        n.powerOns,
		// Cloned, because NodeState promises a caller holding it cannot race
		// the server, and a shared backing array is exactly that race.
		UploadedSnapshot: bytes.Clone(n.uploadedSnapshot),
		RecoveredFrom:    bytes.Clone(n.recoveredFrom),
		WipedPartitions:  slices.Clone(n.wipedPartitions),
	}
}

// metadata is the response envelope every RPC carries.
//
// Talos puts the answering node's hostname here so that a client fanning one
// call across several nodes can tell the replies apart. The simulator does the
// same, which is what lets a test assert that the right node answered rather
// than only that an answer arrived.
func (n *nodeState) metadata() *common.Metadata {
	n.mu.Lock()
	defer n.mu.Unlock()

	return &common.Metadata{Hostname: n.hostname}
}

// up reports whether the node is answering.
//
// A node that has been shut down does not reply with a successful zero value;
// it does not reply at all. Unavailable is the closest honest equivalent, and
// it is deliberately not Unimplemented: the method coverage guard reads that
// code as "the simulator has drifted", and a powered-off node is a state, not
// a drift.
func (n *nodeState) up() error {
	n.mu.Lock()
	defer n.mu.Unlock()

	if n.poweredOff {
		return status.Errorf(codes.Unavailable, "talossim: %s is powered off", n.hostname)
	}
	return nil
}

// bootstrap starts etcd on the node.
//
// A second bootstrap of a node that already has an etcd data directory fails
// on a real machine, so it fails here. Returning success twice would make the
// simulator easier to satisfy than the hardware, which moves the surprise from
// the test suite to the cluster.
func (n *nodeState) bootstrap() error {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.bootstrapCalls++

	if n.bootstrapped {
		return status.Errorf(codes.AlreadyExists,
			"talossim: %s is already bootstrapped: etcd data directory is not empty", n.hostname)
	}

	n.bootstrapped = true
	n.ring.join(n.hostname)
	return nil
}

// acceptSnapshot stores what an EtcdRecover upload delivered.
//
// It does not start etcd and does not mark the node bootstrapped, because
// EtcdRecover on a real node does neither: it writes the file and stops. A
// simulator that recovered here would hide the failure mode this pair exists
// to make testable -- an upload that succeeded and a recovery that was never
// asked for, which leaves a cluster running its old etcd while somebody
// believes it was restored.
func (n *nodeState) acceptSnapshot(b []byte) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.recoverCalls++
	n.uploadedSnapshot = b
}

// recoverBootstrap starts etcd from an uploaded snapshot.
//
// It needs an empty etcd data directory exactly as an ordinary bootstrap does:
// a real node replaces nothing, and refuses with AlreadyExists while there is
// data (v1.13 and v1.14 read the directory, v1.15 goes by etcd membership). It
// also refuses a node with no uploaded snapshot: there is nothing to recover
// from.
//
// Success of the call is not success of the restore. A real node answers once
// it has started etcd, and reads the snapshot afterwards: a snapshot that
// fails its check is accepted here and leaves the node with no etcd data.
func (n *nodeState) recoverBootstrap(skipHashCheck bool) error {
	n.mu.Lock()

	n.bootstrapCalls++

	switch {
	case n.recoveryNotReady > 0:
		n.recoveryNotReady--
		n.mu.Unlock()
		return status.Error(codes.FailedPrecondition, "talossim: bootstrap is not available yet")
	case n.bootstrapped:
		defer n.mu.Unlock()
		return status.Errorf(codes.AlreadyExists,
			"talossim: %s cannot recover: etcd data directory is not empty", n.hostname)
	case n.uploadedSnapshot == nil:
		defer n.mu.Unlock()
		return status.Errorf(codes.FailedPrecondition,
			"talossim: %s has no uploaded snapshot to recover from; send one with EtcdRecover first",
			n.hostname)
	case n.recoveryFails || !restorable(n.uploadedSnapshot, skipHashCheck):
		n.mu.Unlock()
		return nil
	}

	n.recoveredFrom = n.uploadedSnapshot
	n.bootstrapped = true
	host, ring := n.hostname, n.ring
	n.mu.Unlock()

	// The restored cluster has one member; the others, waiting with empty data,
	// join it by themselves.
	ring.restart(host)
	return nil
}

// rejoin is a waiting control-plane node joining a restored cluster.
func (n *nodeState) rejoin() {
	n.mu.Lock()
	defer n.mu.Unlock()

	if n.poweredOff || n.bootstrapped {
		return
	}
	n.bootstrapped = true
	n.ring.join(n.hostname)
}

// resetVolumes is a reset that names system volumes. etcd's data goes only
// with the volume it is on, and nothing else about the node changes: STATE and
// its configuration stay.
func (n *nodeState) resetVolumes(labels []string, etcdVolume string, reboot bool) {
	n.mu.Lock()

	n.resets++
	if n.resetIgnored {
		n.mu.Unlock()
		return
	}
	n.wipedPartitions = append(n.wipedPartitions, labels...)
	if slices.Contains(labels, etcdVolume) {
		n.bootstrapped = false
		n.recoveredFrom = nil
		n.ring.leave(n.hostname)
		if !n.worker {
			n.ring.wait(n.hostname, n.rejoin)
		}
	}
	if reboot && !n.rebootHeld {
		n.reboots++
		// Every boot later than the last by a boot's length: two resets a
		// moment apart would otherwise report all but the same boot time.
		next := n.now()
		if n.lastBoot.After(next) {
			next = n.lastBoot
		}
		n.lastBoot = next.Add(n.bootTakes)
	} else if !reboot {
		n.poweredOff = true
	}
	n.mu.Unlock()
}

// reboot restarts the node. etcd data survives a reboot, so bootstrapped does.
//
// A node told to stay down goes off instead, and stays off until something
// switches it on: it is the node whose reboot did not bring it back.
func (n *nodeState) reboot(mode string) {
	n.mu.Lock()
	hook := n.onReboot
	n.mu.Unlock()
	if hook != nil {
		// Outside the lock, so that the hook may ask the node about itself,
		// and before anything changes: it sees the node as it goes down.
		hook()
	}

	n.mu.Lock()
	defer n.mu.Unlock()

	n.reboots++
	n.lastRebootMode = mode
	switch {
	case n.stayDown:
		n.poweredOff = true
	case n.stayUp:
		// Accepted, and nothing happened.
	default:
		n.bootInstalled()
		n.lastBoot = n.now().Add(n.bootTakes)
	}
}

// shutdown powers the node off.
func (n *nodeState) shutdown(force bool) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.shutdowns++
	if force {
		n.forcedShutdowns++
	}
	n.poweredOff = true
}

// powerOn is the node being switched on from outside. It boots, so the boot
// time moves; a node that was already on is left exactly as it was, which is
// what a Wake-on-LAN packet does to a machine that is running.
func (n *nodeState) powerOn() {
	n.mu.Lock()
	defer n.mu.Unlock()

	if !n.poweredOff {
		return
	}
	n.powerOns++
	n.poweredOff = false
	n.bootInstalled()
	n.lastBoot = n.now().Add(n.bootTakes)
}

func (n *nodeState) setStayDown(v bool) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.stayDown = v
}

func (n *nodeState) setStayUp(v bool) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.stayUp = v
}

// reset wipes the node. A reset erases the etcd data directory, so the node
// comes back needing a bootstrap; whether it comes back at all depends on the
// reboot flag the caller sent.
func (n *nodeState) reset(reboot bool) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.resets++
	if n.resetIgnored {
		return
	}
	n.wipedPartitions = append(n.wipedPartitions, "STATE", "EPHEMERAL")
	n.installed = ""
	n.bootstrapped = false
	n.ring.leave(n.hostname)
	n.appliedConfigs = 0

	if reboot {
		n.reboots++
		n.lastBoot = n.now()
	} else {
		n.poweredOff = true
	}
}

// wipe records the user disks a reset wiped.
func (n *nodeState) wipe(devices []string) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.wiped = append(n.wiped, devices...)
}

// bootTime is when the node last booted.
func (n *nodeState) bootTime() time.Time {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.lastBoot
}

// applyConfig records an applied machine configuration. A dry run is not an
// application and is not recorded by the caller.
// stage remembers the configuration for the next boot; nil forgets it.
func (n *nodeState) stage(raw []byte) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.staged = bytes.Clone(raw)
}

// takeStaged hands over the staged configuration if this boot happened.
func (n *nodeState) takeStaged() []byte {
	n.mu.Lock()
	defer n.mu.Unlock()

	if n.stayUp || n.stayDown {
		return nil
	}
	staged := n.staged
	n.staged = nil
	return staged
}

func (n *nodeState) applyConfig() {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.appliedConfigs++
}

// setBootstrapped sets the flag directly, without counting a Bootstrap call.
//
// Injection is not an RPC. Routing the second_bootstrap scenario's precondition
// through nodeState.bootstrap would inflate BootstrapCalls, and a test asserting
// that the client called Bootstrap once would then be reading the scenario's own
// setup back as evidence about the client.
func (n *nodeState) setBootstrapped(v bool) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.bootstrapped = v
	if v {
		n.ring.join(n.hostname)
	} else {
		n.ring.leave(n.hostname)
	}
}

// etcdMembers is the membership this node reports: the whole ring when the
// node shares one, itself alone otherwise.
func (n *nodeState) etcdMembers() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.ring == nil {
		return []string{n.hostname}
	}
	return n.ring.members()
}

func (n *nodeState) setHostname(hostname string) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.hostname = hostname
}

func (n *nodeState) setVersion(version string) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.version = version
}

// Node returns a snapshot of the simulated machine's mutable state.
//
// It is the seam the scenario engine reads through: a scenario asserting that
// a mutation happened asks the node, not the response it just received, so the
// assertion survives a handler that returns a plausible reply while changing
// nothing.
func (s *Server) Node() NodeState { return s.node.snapshot() }

// SetVersion changes what the node reports as its Talos version, which is what
// an upgrade does.
func (s *Server) SetVersion(version string) { s.node.setVersion(version) }

// PowerOn switches a node that is off back on, which is what a Wake-on-LAN
// packet does to a real one. It is a method on the server rather than an RPC
// because a machine that is off has no API to call: whatever wakes it arrives
// from outside, and a test's stand-in for the magic packet calls this.
func (s *Server) PowerOn() { s.node.powerOn() }

// StayDownOnReboot makes every later Reboot leave the node off instead of
// bringing it back, until it is switched on again. It is the node a rolling
// restart has to stop at: one whose reboot was accepted and which never came
// back.
func (s *Server) StayDownOnReboot(v bool) { s.node.setStayDown(v) }

// OnReboot runs hook when a reboot begins, before the node goes down. It is
// how a test sees what the cluster looked like at that moment: a drain that
// comes after the reboot looks the same as one that came before it, afterwards.
func (s *Server) OnReboot(hook func()) {
	s.node.mu.Lock()
	defer s.node.mu.Unlock()
	s.node.onReboot = hook
}

// StayUpOnReboot makes every later Reboot accepted and not performed: the node
// keeps answering, with the boot time it had. On hardware that is the seconds
// between a node accepting a reboot and going down; here it lasts, so that a
// test can tell a wait that asks "has it rebooted" from one that only asks
// "does it answer".
func (s *Server) StayUpOnReboot(v bool) { s.node.setStayUp(v) }

// actorID is the identifier Talos returns for an asynchronous action so that a
// caller can correlate the reply with the events the action goes on to emit.
func actorID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail on any platform this runs on, and a
		// correlation identifier is not a security boundary. Degrading to a
		// fixed value keeps the simulator from having an error path that a
		// real node does not have.
		return "00000000000000000000000000000000"
	}
	return hex.EncodeToString(b[:])
}

// registerNodeServices registers the node's API surface on the gRPC server.
//
// MachineService and StorageService go on the same server, because the
// production client creates both stubs on one connection: c.MachineService() and
// c.StorageClient are built from the same *grpc.ClientConn. Splitting them
// across two servers would let a hand-written test pass against a topology the
// real client cannot reach.
func (s *Server) registerNodeServices(srv *grpc.Server) {
	machine.RegisterMachineServiceServer(srv, &machineService{server: s})

	// The third service. Talos v1.13 moved install and
	// upgrade off MachineService onto LifecycleService, and the streaming
	// upgrade is the one internal/talos calls -- so a simulator that served
	// only the first two would answer Unimplemented to the one RPC the
	// upgrade path depends on.
	machine.RegisterLifecycleServiceServer(srv, &lifecycleService{server: s})
	machine.RegisterImageServiceServer(srv, &imageService{server: s})
	storage.RegisterStorageServiceServer(srv, &storageService{server: s})
}

// machineService is the simulated node's MachineService.
//
// It embeds machine.UnimplementedMachineServiceServer, so every one of the 54
// RPCs the product does not call answers Unimplemented rather than failing to
// compile. That is the honest default for a surface this wide: the methods
// holzkube-manager actually calls are implemented one at a time, and an
// unimplemented one shows up as a clear gRPC status instead of as a zero-valued
// success that a test would read as working.
//
// Which methods are implemented is not a judgement call that can drift:
// TestMethodCoverage walks internal/talos for machinery-client call sites and
// fails when one of them lands on an inherited method.
type machineService struct {
	machine.UnimplementedMachineServiceServer

	server *Server
}

// storageService is the simulated node's StorageService.
//
// Disks lives here rather than on MachineService -- that is where the resolved
// machinery module puts it, and client.Client.Disks calls it through
// c.StorageClient. The plan named it among the MachineService methods; the
// module is what the production client speaks, so the module wins.
type storageService struct {
	storage.UnimplementedStorageServiceServer

	server *Server
}

// Version answers with the version the node currently reports.
//
// It reads live node state rather than the Options the server was built with,
// because an upgrade changes the answer and a simulator that kept reporting
// its construction argument could not be used to test one.
func (m *machineService) Version(_ context.Context, _ *emptypb.Empty) (*machine.VersionResponse, error) {
	if err := m.server.node.up(); err != nil {
		return nil, err
	}

	n := m.server.node.snapshot()

	return &machine.VersionResponse{
		Messages: []*machine.Version{{
			Metadata: m.server.node.metadata(),
			Version: &machine.VersionInfo{
				Tag:       n.Version,
				GoVersion: runtime.Version(),
				Os:        "linux",
				Arch:      runtime.GOARCH,
			},
			Platform: &machine.PlatformInfo{Name: "metal", Mode: "metal"},
		}},
	}, nil
}

// Hostname answers with the hostname the node currently reports.
func (m *machineService) Hostname(_ context.Context, _ *emptypb.Empty) (*machine.HostnameResponse, error) {
	if err := m.server.node.up(); err != nil {
		return nil, err
	}

	n := m.server.node.snapshot()

	return &machine.HostnameResponse{
		Messages: []*machine.Hostname{{
			Metadata: m.server.node.metadata(),
			Hostname: n.Hostname,
		}},
	}, nil
}

// ServiceList reports the node's services.
//
// It is one of the two reads a bootstrap is observable through: etcd is
// Preparing and unhealthy on a node that has not been bootstrapped and Running
// and healthy on one that has, and every service's last state change is the
// node's last boot -- so a reboot moves the timestamps as it does on hardware.
func (m *machineService) ServiceList(_ context.Context, _ *emptypb.Empty) (*machine.ServiceListResponse, error) {
	if err := m.server.node.up(); err != nil {
		return nil, err
	}

	n := m.server.node.snapshot()
	boot := timestamppb.New(n.LastBoot)

	service := func(id string, running bool, message string) *machine.ServiceInfo {
		state := "Preparing"
		if running {
			state = "Running"
		}
		return &machine.ServiceInfo{
			Id:    id,
			State: state,
			Events: &machine.ServiceEvents{Events: []*machine.ServiceEvent{{
				Msg:   message,
				State: state,
				Ts:    boot,
			}}},
			Health: &machine.ServiceHealth{
				Healthy:     running,
				LastMessage: message,
				LastChange:  boot,
			},
		}
	}

	etcdMessage := "etcd is waiting for the cluster to be bootstrapped"
	if n.Bootstrapped {
		etcdMessage = "etcd is a member of the cluster"
	}

	// k8s_down is a Kubernetes failure on a node that is otherwise healthy, so
	// only the kubelet stops running: machined, apid and etcd carry on. A
	// scenario that took the whole service list down would be indistinguishable
	// from a node that had gone away.
	//
	// A worker of a simulated cluster is the other shape: it has no etcd at all,
	// as on hardware, and its kubelet runs because it has joined -- until it is
	// reset. Reporting it as a control-plane node that was never bootstrapped
	// made every worker an upgrade could not verify: etcd and kubelet "not
	// running" on a node that never had the one and was running the other.
	worker := m.server.node.worker
	kubeletRunning := n.Bootstrapped || (worker && n.Resets == 0)
	kubeletMessage := "kubelet is running"
	if m.server.kubernetesIsDown() {
		kubeletRunning = false
		kubeletMessage = "kubelet is not running: failed to start, see logs"
	}

	services := []*machine.ServiceInfo{
		service("machined", true, "service started"),
		service("apid", true, "listening on :50000"),
		service("kubelet", kubeletRunning, kubeletMessage),
	}
	if !worker {
		services = append(services, service("etcd", n.Bootstrapped, etcdMessage))
	}

	return &machine.ServiceListResponse{
		Messages: []*machine.ServiceList{{
			Metadata: m.server.node.metadata(),
			Services: services,
		}},
	}, nil
}

// Bootstrap starts etcd on the node.
//
// A node that already has an etcd data directory refuses, exactly as a real
// one does. Answering a second bootstrap with success would make this
// simulator easier to satisfy than the hardware it stands in for.
// SystemStat answers with the node's boot time and its CPU counters.
//
// The boot time was the first field the product asked for: a reboot job's
// paired "did it happen?" check is "has this node been up for less time than
// the request has existed". The simulator therefore has to move lastBoot when
// it reboots, which it already does -- which is what makes the check testable
// at all rather than only assertable against hardware.
//
// The CPU counters came with the hardware view, and they are derived from the
// same boot: see simulatedCPU. A reboot therefore resets them to zero exactly
// as a real kernel's do, which is the case the view has to survive.
func (m *machineService) SystemStat(_ context.Context, _ *emptypb.Empty) (*machine.SystemStatResponse, error) {
	state := m.server.node.snapshot()
	total, perCPU := m.server.simulatedCPU(state.LastBoot)

	return &machine.SystemStatResponse{
		Messages: []*machine.SystemStat{{
			Metadata: m.server.node.metadata(),
			//nolint:gosec // a boot time in seconds since the epoch cannot be negative
			BootTime: uint64(state.LastBoot.Unix()),
			CpuTotal: total,
			Cpu:      perCPU,
		}},
	}, nil
}

func (m *machineService) Bootstrap(_ context.Context, req *machine.BootstrapRequest) (*machine.BootstrapResponse, error) {
	if err := m.server.node.up(); err != nil {
		return nil, err
	}

	// Two operations behind one RPC, and the simulator keeps them apart as the
	// product's two client methods do. Both refuse a node that already has etcd.
	if req.GetRecoverEtcd() {
		if err := m.server.node.recoverBootstrap(req.GetRecoverSkipHashCheck()); err != nil {
			return nil, err
		}
	} else if err := m.server.node.bootstrap(); err != nil {
		return nil, err
	}

	return &machine.BootstrapResponse{
		Messages: []*machine.Bootstrap{{Metadata: m.server.node.metadata()}},
	}, nil
}

// EtcdMemberList reports the etcd members this node knows about.
//
// On a node that has not been bootstrapped etcd is not running, and a real
// node answers that with an error rather than with an empty list -- an empty
// list is a cluster with no members, which is a different fact.
func (m *machineService) EtcdMemberList(_ context.Context, _ *machine.EtcdMemberListRequest) (*machine.EtcdMemberListResponse, error) {
	if err := m.server.node.up(); err != nil {
		return nil, err
	}

	n := m.server.node.snapshot()
	if !n.Bootstrapped {
		return nil, status.Errorf(codes.FailedPrecondition,
			"talossim: etcd is not running on %s: the node has not been bootstrapped", n.Hostname)
	}

	hosts := m.server.node.etcdMembers()
	members := make([]*machine.EtcdMember, 0, len(hosts))
	for _, h := range hosts {
		members = append(members, &machine.EtcdMember{
			Id:         memberID(h),
			Hostname:   h,
			PeerUrls:   []string{"https://" + m.server.opts.NodeIP + ":2380"},
			ClientUrls: []string{"https://" + m.server.opts.NodeIP + ":2379"},
		})
	}

	return &machine.EtcdMemberListResponse{
		Messages: []*machine.EtcdMembers{{
			Metadata:      m.server.node.metadata(),
			LegacyMembers: hosts,
			Members:       members,
		}},
	}, nil
}

// EtcdStatus reports this node's own etcd member status.
func (m *machineService) EtcdStatus(_ context.Context, _ *emptypb.Empty) (*machine.EtcdStatusResponse, error) {
	if err := m.server.node.up(); err != nil {
		return nil, err
	}

	n := m.server.node.snapshot()
	if m.server.etcdIsSilent() {
		return nil, status.Error(codes.Unavailable, "talossim: etcd does not answer")
	}
	if !n.Bootstrapped {
		return nil, status.Errorf(codes.FailedPrecondition,
			"talossim: etcd is not running on %s: the node has not been bootstrapped", n.Hostname)
	}

	id := memberID(n.Hostname)

	// The raft index advances with each boot. It is a monotonic counter on a
	// real node, and the conversion cannot overflow because Reboots only grows
	// by one per Reboot RPC.
	raftIndex := uint64(max(n.Reboots, 0)) + 1

	return &machine.EtcdStatusResponse{
		Messages: []*machine.EtcdStatus{{
			Metadata: m.server.node.metadata(),
			MemberStatus: &machine.EtcdMemberStatus{
				MemberId:         id,
				Leader:           id,
				ProtocolVersion:  "3.5.0",
				StorageVersion:   "3.6.0",
				DbSize:           20 << 20,
				DbSizeInUse:      4 << 20,
				RaftIndex:        raftIndex,
				RaftTerm:         raftIndex,
				RaftAppliedIndex: raftIndex,
			},
		}},
	}, nil
}

// ApplyConfiguration applies a machine configuration.
//
// A dry run is answered but not recorded: an apply that changed the node in
// dry-run mode would not be a dry run, and dry-run makes "no mutation reached
// the node" a property the transport has to be able to prove here.
func (m *machineService) ApplyConfiguration(ctx context.Context, req *machine.ApplyConfigurationRequest) (*machine.ApplyConfigurationResponse, error) {
	if err := m.server.node.up(); err != nil {
		return nil, err
	}
	if len(req.GetData()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "talossim: empty machine configuration")
	}

	// The mode is checked before a dry run is answered, as on a real node.
	mode, err := m.server.applyMode(ctx, req.GetMode(), req.GetData())
	if err != nil {
		return nil, err
	}

	details := "configuration applied"
	if req.GetDryRun() {
		details = "dry run: configuration validated, nothing written"
	} else {
		m.server.node.applyConfig()
		// The configuration becomes the node's ACTIVE configuration, and not
		// just a counter. The simulator once counted the apply and dropped the
		// bytes, and what that cost is
		// specific: a test of any operation that writes configuration and then
		// reads it back proved only that an RPC had been issued. The CA
		// rotation is exactly that shape, four times over, so the simulator
		// has to be able to say what a node now trusts.
		// Only a node that HAS a configuration adopts one. A simulator built
		// without a Cluster models a machine with no cluster PKI: it serves no
		// MachineConfig resource, so there is nothing to replace and nothing to
		// serve back, and it keeps the old behaviour of counting the apply.
		// That is also the surface the provisioning path uses, which applies
		// through maintenance mode rather than here.
		//
		// A staged one is only written for the next boot: the active
		// configuration stays what it was until the node has rebooted.
		if m.server.opts.Cluster != nil {
			if mode == machine.ApplyConfigurationRequest_STAGED {
				if err := checkConfig(req.GetData()); err != nil {
					return nil, status.Error(codes.InvalidArgument, err.Error())
				}
				m.server.node.stage(req.GetData())
			} else {
				m.server.node.stage(nil)
				if err := m.server.setMachineConfig(ctx, req.GetData()); err != nil {
					return nil, status.Error(codes.InvalidArgument, err.Error())
				}
			}
		}
		//nolint:staticcheck // the node's own reboot mode, up to v1.13
		if mode == machine.ApplyConfigurationRequest_REBOOT && !m.server.opts.Maintenance {
			m.server.node.reboot(machine.RebootRequest_DEFAULT.String())
		}
	}

	return &machine.ApplyConfigurationResponse{
		Messages: []*machine.ApplyConfiguration{{
			Metadata:    m.server.node.metadata(),
			Mode:        mode,
			ModeDetails: details,
		}},
	}, nil
}

// Reboot restarts the node. etcd data survives, so a bootstrapped node comes
// back bootstrapped; what moves is the last-boot timestamp the service list
// reports.
func (m *machineService) Reboot(ctx context.Context, req *machine.RebootRequest) (*machine.RebootResponse, error) {
	if err := m.server.node.up(); err != nil {
		return nil, err
	}

	m.server.node.reboot(req.GetMode().String())

	// The boot is what applies a staged configuration.
	if staged := m.server.node.takeStaged(); staged != nil {
		if err := m.server.setMachineConfig(ctx, staged); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
	}

	// ip_changes_on_reboot models a DHCP lease that did not survive the reboot.
	// The rebind happens before the reply is written and severs this connection
	// along with the listener, because a machine that is rebooting has gone
	// away -- a client whose connection survived the reboot would never observe
	// the address change, and the scenario would be inert against exactly the
	// caller it exists to test. The caller therefore sees either the reply or a
	// transport failure, and the address the node left behind refuses
	// connections from here on. See rebind in scenario_conn.go.
	if _, ok := m.server.activeScenario(ScenarioIPChangesOnReboot); ok {
		if err := m.server.rebind(); err != nil {
			return nil, status.Errorf(codes.Internal, "talossim: rebind after reboot: %v", err)
		}
	}

	return &machine.RebootResponse{
		Messages: []*machine.Reboot{{
			Metadata: m.server.node.metadata(),
			ActorId:  actorID(),
		}},
	}, nil
}

// Shutdown powers the node off. Afterwards it answers Unavailable, because a
// machine that is off does not answer at all.
func (m *machineService) Shutdown(_ context.Context, req *machine.ShutdownRequest) (*machine.ShutdownResponse, error) {
	if err := m.server.node.up(); err != nil {
		return nil, err
	}

	resp := &machine.ShutdownResponse{
		Messages: []*machine.Shutdown{{
			Metadata: m.server.node.metadata(),
			ActorId:  actorID(),
		}},
	}

	m.server.node.shutdown(req.GetForce())

	return resp, nil
}

// Reset wipes the node. The etcd data directory goes with it, so the node
// needs bootstrapping again; whether it comes back at all is the request's
// reboot flag.
//
// Named user disks are checked as a node checks them: by device path, and a
// name that is not one, or that is the system disk, refuses the whole request.
func (m *machineService) Reset(ctx context.Context, req *machine.ResetRequest) (*machine.ResetResponse, error) {
	if err := m.server.node.up(); err != nil {
		return nil, err
	}

	wipe, err := m.server.userDisksToWipe(req)
	if err != nil {
		return nil, err
	}

	resp := &machine.ResetResponse{
		Messages: []*machine.Reset{{
			Metadata: m.server.node.metadata(),
			ActorId:  actorID(),
		}},
	}

	if len(req.GetSystemPartitionsToWipe()) > 0 {
		labels, err := m.server.volumesToWipe(ctx, req)
		if err != nil {
			return nil, err
		}
		m.server.node.resetVolumes(labels, m.server.etcdVolume(), req.GetReboot())
	} else {
		m.server.node.reset(req.GetReboot())
	}
	m.server.node.wipe(wipe)

	return resp, nil
}

// etcdVolume is the volume whose wipe empties etcd's data directory.
func (s *Server) etcdVolume() string {
	if s.opts.EtcdVolume == EtcdVolumePartition {
		return "ETCD"
	}
	return "EPHEMERAL"
}

// volumesToWipe validates a reset's system partitions as Talos 1.14 does, and
// for a node on an older release as Talos 1.13 does.
func (s *Server) volumesToWipe(ctx context.Context, req *machine.ResetRequest) ([]string, error) {
	if req.GetMode() == machine.ResetRequest_USER_DISKS {
		return nil, errors.New("reset failed: invalid input, wipe mode USER_DISKS doesn't support SystemPartitionsToWipe parameter")
	}

	wanted := map[string]bool{}
	for _, p := range req.GetSystemPartitionsToWipe() {
		if p.GetWipe() {
			wanted[p.GetLabel()] = true
		}
	}

	var labels []string
	for _, p := range req.GetSystemPartitionsToWipe() {
		v, err := safe.StateGetByID[*block.VolumeStatus](ctx, s.COSI(), p.GetLabel())
		if err != nil {
			return nil, fmt.Errorf("failed to get volume status with label %q: %w", p.GetLabel(), err)
		}
		if v.TypedSpec().Location == "" {
			version := strings.TrimPrefix(s.node.snapshot().Version, "v")
			if strings.HasPrefix(version, "1.12.") || strings.HasPrefix(version, "1.13.") {
				return nil, fmt.Errorf("failed to reset: volume %q is not located", p.GetLabel())
			}
			if !wanted["EPHEMERAL"] {
				return nil, fmt.Errorf("failed to reset: volume %q resides on volume %q, and therefore %q "+
					"cannot be wiped without wiping %q", p.GetLabel(), "EPHEMERAL", p.GetLabel(), "EPHEMERAL")
			}
			continue
		}
		if p.GetWipe() {
			labels = append(labels, p.GetLabel())
		}
	}
	return labels, nil
}

// SetResetIgnored makes the node accept a Reset and do nothing.
func (s *Server) SetResetIgnored(v bool) {
	s.node.mu.Lock()
	defer s.node.mu.Unlock()
	s.node.resetIgnored = v
}

// SetRebootHeld makes a reset wipe its volumes and not reboot.
func (s *Server) SetRebootHeld(v bool) {
	s.node.mu.Lock()
	defer s.node.mu.Unlock()
	s.node.rebootHeld = v
}

// SetRecoveryFails makes the node accept a recovery and restore nothing.
func (s *Server) SetRecoveryFails(v bool) {
	s.node.mu.Lock()
	defer s.node.mu.Unlock()
	s.node.recoveryFails = v
}

// SetRecoveryNotReady refuses the next n recoveries as a node that is still
// starting does.
func (s *Server) SetRecoveryNotReady(n int) {
	s.node.mu.Lock()
	defer s.node.mu.Unlock()
	s.node.recoveryNotReady = n
}

// SwapDisks exchanges which hardware two device names stand for, as a reboot
// that enumerates the disks in another order does. The system disk, the first
// fixture, cannot be swapped.
func (s *Server) SwapDisks(ctx context.Context, a, b string) error {
	if len(s.opts.Disks) > 0 && (a == s.opts.Disks[0].Device || b == s.opts.Disks[0].Device) {
		return errors.New("talossim: the system disk cannot be swapped")
	}
	first, err := safe.StateGetByID[*block.Disk](ctx, s.COSI(), a)
	if err != nil {
		return fmt.Errorf("talossim: %s: %w", a, err)
	}
	second, err := safe.StateGetByID[*block.Disk](ctx, s.COSI(), b)
	if err != nil {
		return fmt.Errorf("talossim: %s: %w", b, err)
	}
	x, y := *first.TypedSpec(), *second.TypedSpec()
	x.DevPath, y.DevPath = y.DevPath, x.DevPath
	*first.TypedSpec(), *second.TypedSpec() = y, x
	for _, d := range []*block.Disk{first, second} {
		if err := s.COSI().Update(ctx, d); err != nil {
			return fmt.Errorf("talossim: swap %s: %w", d.Metadata().ID(), err)
		}
	}
	return nil
}

// userDisksToWipe validates a reset's disk list and returns the disks the
// request would actually wipe. The system disk is the first fixture disk.
func (s *Server) userDisksToWipe(req *machine.ResetRequest) ([]string, error) {
	names := req.GetUserDisksToWipe()
	if len(names) == 0 {
		return nil, nil
	}
	if req.GetMode() == machine.ResetRequest_SYSTEM_DISK {
		return nil, errors.New("reset failed: invalid input, wipe mode SYSTEM_DISK doesn't support UserDisksToWipe parameter")
	}

	system := map[string]bool{}
	for i, d := range s.opts.Disks {
		system["/dev/"+d.Device] = i == 0
	}
	for _, name := range names {
		isSystem, ok := system[name]
		if !ok {
			return nil, fmt.Errorf("reset user disk failed: device %s wasn't found", name)
		}
		if isSystem {
			return nil, fmt.Errorf("reset user disk failed: device %s is the system disk", name)
		}
	}

	return names, nil
}

// Disks reports the node's block devices.
//
// It is on StorageService, which is why this method hangs off storageService
// and not off machineService: c.Disks() on the production client goes to
// c.StorageClient.
func (t *storageService) Disks(_ context.Context, _ *emptypb.Empty) (*storage.DisksResponse, error) {
	if err := t.server.node.up(); err != nil {
		return nil, err
	}

	return &storage.DisksResponse{
		Messages: []*storage.Disks{{
			Metadata: t.server.node.metadata(),
			Disks: []*storage.Disk{
				{
					DeviceName: "/dev/nvme0n1",
					Model:      "TALOSSIM NVMe",
					Serial:     "SIM0000000001",
					Size:       512 << 30,
					Type:       storage.Disk_NVME,
					BusPath:    "/pci0000:00/0000:00:1c.4/0000:03:00.0/nvme/nvme0/nvme0n1",
					Subsystem:  "/sys/class/block",
					SystemDisk: true,
				},
				{
					DeviceName: "/dev/sda",
					Model:      "TALOSSIM HDD",
					Serial:     "SIM0000000002",
					Size:       4 << 40,
					Type:       storage.Disk_HDD,
					BusPath:    "/pci0000:00/0000:00:17.0/ata1/host0/target0:0:0/0:0:0:0",
					Subsystem:  "/sys/class/block",
				},
			},
		}},
	}, nil
}

// memberID derives a stable etcd member identifier from the node's hostname.
//
// Real member IDs are assigned by etcd and are meaningless numbers; what a
// caller relies on is that the same member keeps the same one, which a hash of
// the hostname gives without the simulator having to keep a registry.
func memberID(hostname string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(hostname))
	return h.Sum64()
}
