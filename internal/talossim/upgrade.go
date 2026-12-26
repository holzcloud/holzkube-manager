// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package talossim

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"google.golang.org/protobuf/encoding/protowire"
	"hash/fnv"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/api/common"
	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// The upgrade and etcd-management RPCs.
//
// The rule this file keeps is the one the whole simulator keeps: a mutation
// must be observable through a later read. An upgrade that only streamed
// plausible-looking lines and left the node reporting the same version would
// be a simulator that cannot tell a working upgrade from a no-op -- which is
// exactly what the post-upgrade version check exists for, because nobody can
// tell from the API alone.
//
// So an upgrade here changes what Version reports, and it does so only once
// the node has booted into what was installed. LifecycleService.Upgrade (Talos
// 1.13 and later) runs the installer and nothing else: the node goes on
// running, and reporting, the old version until somebody calls Reboot.
// MachineService.Upgrade, the only one Talos 1.12 has, reboots by itself.

// lifecycleService serves the streaming install and upgrade.
type lifecycleService struct {
	machine.UnimplementedLifecycleServiceServer
	server *Server
}

// Install is not implemented, and deliberately so: holzkube-manager provisions a
// machine by applying a configuration in maintenance mode and letting the node
// install itself, which is the path Talos documents. A simulator that answered
// this RPC would be offering a second way to install that the product does not
// take.
//
// It is left inherited from the embedded server rather than written as an
// explicit Unimplemented, so that the coverage guard reports it honestly if
// anybody ever calls it.

// Upgrade streams the installer's run. It does not reboot, so what the node
// reports does not change until Reboot.
//
// The version is taken from the installer image reference, because that is
// where a real upgrade's version comes from as well -- the tag on the
// installer is what gets written to disk. A simulator that took the version
// from somewhere else would let a test pass with an image reference nobody
// checked.
func (l *lifecycleService) Upgrade(
	req *machine.LifecycleServiceUpgradeRequest,
	stream machine.LifecycleService_UpgradeServer,
) error {
	// Not counted here: the stream interceptor has counted this call already,
	// and a second count made Calls("Upgrade") say two for one upgrade.
	if err := l.server.node.up(); err != nil {
		return err
	}
	if l.server.node.isTalos112() {
		return status.Error(codes.Unimplemented, "talossim: this node's Talos has no LifecycleService")
	}

	ref := req.GetSource().GetImageName()
	if ref == "" {
		return status.Error(codes.InvalidArgument,
			"talossim: the upgrade request names no installer image")
	}

	// Which containerd the installer is run from. A real node refuses a request
	// that does not say: without a namespace it answers "invalid containerd
	// namespace" before anything else happens.
	store, err := imageStore(req.GetContainerd())
	if err != nil {
		return err
	}

	// The node refuses an image it has not pulled, which is what the real
	// LifecycleService does and the reason ImagePull is a separate call: a
	// wrong reference fails here, while the node is still running the system
	// it is running.
	if !l.server.node.hasImage(store + ref) {
		return status.Errorf(codes.FailedPrecondition,
			"talossim: %s has not been pulled onto this node", ref)
	}

	version, err := versionFromInstaller(ref)
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}

	if l.server.upgradeRefused() {
		for _, line := range []string{
			"downloading " + ref,
			"unpacking the installer",
		} {
			if err := sendUpgradeLine(stream, line); err != nil {
				return err
			}
		}
		// A non-zero exit code, which is the installer refusing. The node is
		// still running what it was running, and that is the point: this is a
		// different outcome from the connection dying mid-upgrade, and a
		// caller that conflated them would report a working node as lost.
		return stream.Send(&machine.LifecycleServiceUpgradeResponse{
			Progress: &machine.LifecycleServiceInstallProgress{
				Response: &machine.LifecycleServiceInstallProgress_ExitCode{ExitCode: 1},
			},
		})
	}

	for _, line := range []string{
		"downloading " + ref,
		"unpacking the installer",
		"writing the system partition",
		"installed " + version,
	} {
		if err := sendUpgradeLine(stream, line); err != nil {
			return err
		}
	}

	// Written to disk and nothing more: the next boot runs it.
	l.server.node.install(version)

	return stream.Send(&machine.LifecycleServiceUpgradeResponse{
		Progress: &machine.LifecycleServiceInstallProgress{
			Response: &machine.LifecycleServiceInstallProgress_ExitCode{ExitCode: 0},
		},
	})
}

func sendUpgradeLine(stream machine.LifecycleService_UpgradeServer, line string) error {
	return stream.Send(&machine.LifecycleServiceUpgradeResponse{
		Progress: &machine.LifecycleServiceInstallProgress{
			Response: &machine.LifecycleServiceInstallProgress_Message{Message: line},
		},
	})
}

// legacyRebootAfter is how long a simulated 1.12 node takes from answering an
// upgrade to having booted it.
const legacyRebootAfter = 200 * time.Millisecond

// Upgrade is the legacy upgrade, the only one Talos 1.12 has: the node pulls
// the installer itself, answers, and then installs and reboots on its own.
func (m *machineService) Upgrade(_ context.Context, req *machine.UpgradeRequest) (*machine.UpgradeResponse, error) {
	if err := m.server.node.up(); err != nil {
		return nil, err
	}
	version, err := versionFromInstaller(req.GetImage())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	// A refused installer fails after the answer, in the node's own sequence,
	// so the caller sees an acknowledgement and then a node that never changes.
	if !m.server.upgradeRefused() {
		m.server.node.install(version)
		// After the answer, not before it: a caller that asks straight away
		// still finds the old version, and must not restart the node itself.
		node := m.server.node
		time.AfterFunc(legacyRebootAfter, func() { node.reboot("DEFAULT") })
	}

	return &machine.UpgradeResponse{
		Messages: []*machine.Upgrade{{
			Metadata: m.server.node.metadata(),
			Ack:      "Upgrade request received",
			ActorId:  actorID(),
		}},
	}, nil
}

// versionFromInstaller reads the version off an installer reference.
//
// `ghcr.io/siderolabs/installer:v1.14.0` and
// `factory.talos.dev/installer/<schematic>:v1.14.0` both carry it as the tag,
// and a digest carries no version at all -- which is refused rather than
// guessed, for the same reason KubernetesVersion refuses a digest.
func versionFromInstaller(ref string) (string, error) {
	if strings.Contains(ref, "@") {
		return "", fmt.Errorf("talossim: %q names an image by digest, which carries no version", ref)
	}
	i := strings.LastIndex(ref, ":")
	if i < 0 || strings.Contains(ref[i+1:], "/") {
		return "", fmt.Errorf("talossim: %q carries no version tag", ref)
	}
	return strings.TrimPrefix(ref[i+1:], "v"), nil
}

// imageStore names the image store a containerd instance selects, the way
// Talos resolves it: a namespace must be named, the CRI namespace exists only
// behind the CRI driver, and the system namespace of the containerd driver is
// Talos's own containerd, a different store from the CRI one.
func imageStore(inst *common.ContainerdInstance) (string, error) {
	ns := inst.GetNamespace()
	if ns != common.ContainerdNamespace_NS_SYSTEM && ns != common.ContainerdNamespace_NS_CRI {
		return "", status.Errorf(codes.InvalidArgument, "talossim: invalid containerd namespace %s", ns)
	}
	if inst.GetDriver() == common.ContainerDriver_CONTAINERD {
		if ns == common.ContainerdNamespace_NS_CRI {
			return "", status.Error(codes.InvalidArgument, "talossim: cannot use CRI namespace with containerd driver")
		}
		return "system-containerd/" + ns.String() + "/", nil
	}
	return "cri-containerd/" + ns.String() + "/", nil
}

// ImagePull records that an image is on the node.
//
// It is a real state change and not a no-op, because Upgrade refuses an image
// that has not been pulled -- which is what makes the two-call shape in
// internal/talos/upgrade.go testable rather than a claim in a comment.
func (m *machineService) ImagePull(_ context.Context, req *machine.ImagePullRequest) (*machine.ImagePullResponse, error) {
	if err := m.server.node.up(); err != nil {
		return nil, err
	}

	ref := req.GetReference()
	if ref == "" {
		return nil, status.Error(codes.InvalidArgument, "talossim: the pull request names no image")
	}
	if _, err := versionFromInstaller(ref); err != nil {
		// A reference this node cannot make sense of fails at the pull, which
		// is where a wrong installer reference should fail: before anything
		// has been replaced.
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// The unary call always pulls through the CRI containerd instance.
	store, err := imageStore(&common.ContainerdInstance{Driver: common.ContainerDriver_CRI, Namespace: req.GetNamespace()})
	if err != nil {
		return nil, err
	}
	m.server.node.pullImage(store + ref)

	return &machine.ImagePullResponse{
		Messages: []*machine.ImagePull{{Metadata: m.server.node.metadata()}},
	}, nil
}

// EtcdAlarmList reports the alarms etcd has raised.
func (m *machineService) EtcdAlarmList(_ context.Context, _ *emptypb.Empty) (*machine.EtcdAlarmListResponse, error) {
	if err := m.server.node.up(); err != nil {
		return nil, err
	}

	n := m.server.node.snapshot()
	if !n.Bootstrapped {
		return nil, status.Errorf(codes.FailedPrecondition,
			"talossim: etcd is not running on %s: the node has not been bootstrapped", n.Hostname)
	}

	var alarms []*machine.EtcdMemberAlarm
	if alarm := m.server.etcdAlarm(); alarm != "" {
		alarms = append(alarms, &machine.EtcdMemberAlarm{
			MemberId: memberID(n.Hostname),
			Alarm:    machine.EtcdMemberAlarm_AlarmType(machine.EtcdMemberAlarm_AlarmType_value[alarm]),
		})
	}

	return &machine.EtcdAlarmListResponse{
		Messages: []*machine.EtcdAlarm{{
			Metadata:     m.server.node.metadata(),
			MemberAlarms: alarms,
		}},
	}, nil
}

// EtcdRemoveMemberByID removes a member from the membership.
//
// The simulated cluster has one member, so the only id this can be asked for
// is this node's own -- and removing it is refused, because a member cannot
// remove itself through this RPC on a real node either. That refusal is the
// behaviour worth simulating: it is what sends the caller to EtcdLeaveCluster.
func (m *machineService) EtcdRemoveMemberByID(_ context.Context, req *machine.EtcdRemoveMemberByIDRequest) (*machine.EtcdRemoveMemberByIDResponse, error) {
	if err := m.server.node.up(); err != nil {
		return nil, err
	}

	n := m.server.node.snapshot()
	if !n.Bootstrapped {
		return nil, status.Errorf(codes.FailedPrecondition,
			"talossim: etcd is not running on %s: the node has not been bootstrapped", n.Hostname)
	}

	if req.GetMemberId() == memberID(n.Hostname) {
		return nil, status.Errorf(codes.InvalidArgument,
			"talossim: %s cannot remove itself from etcd; that is what EtcdLeaveCluster is for",
			n.Hostname)
	}

	m.server.node.removeMember(req.GetMemberId())

	return &machine.EtcdRemoveMemberByIDResponse{
		Messages: []*machine.EtcdRemoveMemberByID{{Metadata: m.server.node.metadata()}},
	}, nil
}

// EtcdForfeitLeadership hands leadership to another member.
//
// A one-member cluster has nobody to hand it to, and the honest answer is an
// empty member name rather than an error: forfeiting leadership you are the
// only candidate for is not a failure, it is a no-op, and a caller that
// treated it as a failure would refuse to upgrade a single-node cluster.
func (m *machineService) EtcdForfeitLeadership(_ context.Context, _ *machine.EtcdForfeitLeadershipRequest) (*machine.EtcdForfeitLeadershipResponse, error) {
	if err := m.server.node.up(); err != nil {
		return nil, err
	}

	n := m.server.node.snapshot()
	if !n.Bootstrapped {
		return nil, status.Errorf(codes.FailedPrecondition,
			"talossim: etcd is not running on %s: the node has not been bootstrapped", n.Hostname)
	}

	return &machine.EtcdForfeitLeadershipResponse{
		Messages: []*machine.EtcdForfeitLeadership{{Metadata: m.server.node.metadata()}},
	}, nil
}

// EtcdLeaveCluster makes this node leave etcd, and stops etcd.
//
// The node stops reporting itself as bootstrapped, which is what makes the
// mutation observable: EtcdMemberList and EtcdStatus both refuse afterwards,
// exactly as they do on a node that was never bootstrapped. Those two states
// really are indistinguishable from outside on a real node too.
func (m *machineService) EtcdLeaveCluster(_ context.Context, _ *machine.EtcdLeaveClusterRequest) (*machine.EtcdLeaveClusterResponse, error) {
	if err := m.server.node.up(); err != nil {
		return nil, err
	}

	n := m.server.node.snapshot()
	if !n.Bootstrapped {
		return nil, status.Errorf(codes.FailedPrecondition,
			"talossim: etcd is not running on %s: the node has not been bootstrapped", n.Hostname)
	}

	m.server.node.leaveEtcd()

	return &machine.EtcdLeaveClusterResponse{
		Messages: []*machine.EtcdLeaveCluster{{Metadata: m.server.node.metadata()}},
	}, nil
}

// snapshotPrefix opens every snapshot this simulator produces.
//
// It is the stand-in for the one property of these bytes that is ever true:
// that they came from an etcd API snapshot and therefore carry an integrity
// hash. recoverBootstrap checks for it unless the caller passed
// skipHashCheck, which is the same distinction a real node makes between a
// snapshot taken through the API and one copied off a data directory.
const snapshotPrefix = "talossim-etcd-snapshot-"

// EtcdRecover accepts an uploaded etcd snapshot.
//
// It is the product's only client stream, so what is simulated here is the
// shape as much as the effect: the node reads until the caller closes, then
// answers once. A handler that answered early would let a bug in the upload
// path pass as a success.
//
// The upload does not restore anything. It leaves the file on the node and the
// node goes on running whatever etcd it was running -- see acceptSnapshot for
// why the simulator keeps that apart from the recovery.
func (m *machineService) EtcdRecover(stream machine.MachineService_EtcdRecoverServer) error {
	m.server.recordCall("EtcdRecover")

	if err := m.server.node.up(); err != nil {
		return err
	}

	var received []byte
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		received = append(received, chunk.GetBytes()...)
	}

	if len(received) == 0 {
		// A zero-length upload is the failure worth having: it looks like a
		// success everywhere except in the data directory.
		return status.Error(codes.InvalidArgument,
			"talossim: the uploaded snapshot is empty, which is not a snapshot")
	}

	m.server.node.acceptSnapshot(received)

	return stream.SendAndClose(&machine.EtcdRecoverResponse{
		Messages: []*machine.EtcdRecover{{Metadata: m.server.node.metadata()}},
	})
}

// EtcdSnapshot streams a snapshot of the etcd database.
//
// The bytes are not a real bolt database, and nothing in this product parses
// them: what is being simulated is that a snapshot is a **stream** whose
// length is not known in advance, and that it fails outright when etcd cannot
// confirm it is reading something current. That refusal is the whole point of
// the no-quorum fallback, so it is the part that has to be real here.
func (m *machineService) EtcdSnapshot(_ *machine.EtcdSnapshotRequest, stream machine.MachineService_EtcdSnapshotServer) error {
	m.server.recordCall("EtcdSnapshot")

	if err := m.server.node.up(); err != nil {
		return err
	}

	n := m.server.node.snapshot()
	if !n.Bootstrapped {
		return status.Errorf(codes.FailedPrecondition,
			"talossim: etcd is not running on %s: the node has not been bootstrapped", n.Hostname)
	}

	if !m.server.etcdHasQuorum() {
		return status.Error(codes.FailedPrecondition,
			"talossim: etcd cannot confirm a quorum, so it cannot take a consistent snapshot")
	}

	db := FakeSnapshot(n.Hostname)
	for chunk := range slices.Chunk(db, 1024) {
		if err := stream.Send(&common.Data{Bytes: chunk}); err != nil {
			return err
		}
	}
	return nil
}

// The bbolt format as far as a fake database needs it: two meta pages, and one
// leaf page holding the two buckets of etcd inline.
const (
	boltMagic    = 0xED0CDAED
	fakePageSize = 4096
)

// SnapshotContent is what a fake etcd database says about its cluster.
type SnapshotContent struct {
	// Content tells one database from another.
	Content string

	// KubernetesCA is the authority in kube-root-ca.crt, in PEM.
	KubernetesCA []byte

	// Members are the etcd members, by name.
	Members []string
}

type boltEntry struct {
	flags      uint32
	key, value []byte
}

func boltLeaf(id uint64, entries []boltEntry) []byte {
	page := make([]byte, 16+16*len(entries))
	le := binary.LittleEndian
	le.PutUint64(page, id)
	le.PutUint16(page[8:], 0x02)
	le.PutUint16(page[10:], uint16(len(entries))) //nolint:gosec // a handful
	for i, e := range entries {
		at := 16 + 16*i
		le.PutUint32(page[at:], e.flags)
		le.PutUint32(page[at+4:], uint32(len(page)-at))  //nolint:gosec // small
		le.PutUint32(page[at+8:], uint32(len(e.key)))    //nolint:gosec // small
		le.PutUint32(page[at+12:], uint32(len(e.value))) //nolint:gosec // small
		page = append(append(page, e.key...), e.value...)
	}
	return page
}

func boltInline(entries []boltEntry) []byte {
	return append(make([]byte, 16), boltLeaf(0, entries)...)
}

func etcdKeyValue(key string, value []byte) []byte {
	b := protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), key)
	return protowire.AppendBytes(protowire.AppendTag(b, 5, protowire.BytesType), value)
}

// FakeDatabase is a database file as copied off a node's data directory: no
// hash behind it.
func FakeDatabase(c SnapshotContent) []byte {
	keys := []boltEntry{{
		key:   []byte("00000001"),
		value: etcdKeyValue("/talossim", []byte(snapshotPrefix+c.Content)),
	}}
	if len(c.KubernetesCA) > 0 {
		keys = append(keys, boltEntry{
			key: []byte("00000002"),
			value: etcdKeyValue("/registry/configmaps/kube-system/kube-root-ca.crt",
				append([]byte("k8s\x00"), c.KubernetesCA...)),
		})
	}
	var members []boltEntry
	for i, name := range c.Members {
		members = append(members, boltEntry{
			key:   fmt.Appendf(nil, "%08d", i),
			value: fmt.Appendf(nil, `{"name":%q}`, name),
		})
	}
	root := boltLeaf(2, []boltEntry{
		{flags: 1, key: []byte("key"), value: boltInline(keys)},
		{flags: 1, key: []byte("members"), value: boltInline(members)},
	})
	overflow := (len(root) - 1) / fakePageSize
	binary.LittleEndian.PutUint32(root[12:], uint32(overflow)) //nolint:gosec // small
	pages := max(4, 3+overflow)

	db := make([]byte, pages*fakePageSize)
	copy(db[2*fakePageSize:], root)
	le := binary.LittleEndian
	for txid := range uint64(2) {
		page := db[txid*fakePageSize:]
		le.PutUint64(page, txid)
		le.PutUint16(page[8:], 0x04)
		m := page[16:]
		le.PutUint32(m, boltMagic)
		le.PutUint32(m[4:], 2)
		le.PutUint32(m[8:], fakePageSize)
		le.PutUint64(m[16:], 2)             // root page
		le.PutUint64(m[32:], ^uint64(0))    // no free list, as etcd writes it
		le.PutUint64(m[40:], uint64(pages)) //nolint:gosec // small
		le.PutUint64(m[48:], txid)
		sum := fnv.New64a()
		_, _ = sum.Write(m[:56])
		le.PutUint64(m[56:], sum.Sum64())
	}
	return db
}

// WithSnapshotHash appends what the etcd API appends to a database.
func WithSnapshotHash(db []byte) []byte {
	sum := sha256.Sum256(db)
	return append(slices.Clone(db), sum[:]...)
}

// FakeDataDirCopy is a database with nothing but its content.
func FakeDataDirCopy(content string) []byte {
	return FakeDatabase(SnapshotContent{Content: content})
}

// FakeSnapshot is a snapshot as the etcd API sends it.
func FakeSnapshot(content string) []byte { return WithSnapshotHash(FakeDataDirCopy(content)) }

// restorable is what `etcdutl snapshot restore` would accept.
func restorable(b []byte, skipHashCheck bool) bool {
	if len(b) < 20 || binary.LittleEndian.Uint32(b[16:]) != boltMagic {
		return false
	}
	if skipHashCheck {
		return true
	}
	if len(b)%512 != sha256.Size {
		return false
	}
	body := len(b) - sha256.Size
	sum := sha256.Sum256(b[:body])
	return bytes.Equal(sum[:], b[body:])
}

// The etcd controls.
//
// These are **not** scenarios. The nine in Registry are the specified set,
// closed by a test in both directions, and a condition nobody wrote into the
// specification does not belong there: an extra
// entry carries an ExpectedClient string nobody agreed to, which is exactly
// what that test refuses.
//
// What these are instead is the node's own state, set directly, the way
// Options sets the hostname. An etcd with a NOSPACE alarm and an etcd that has
// lost quorum are not faults injected into the transport -- they are states a
// real cluster is in, and the health gate's whole job is to read them.

// SetEtcdAlarm makes the node report an alarm against its own member.
//
// name is etcd's own token: "NOSPACE" or "CORRUPT". An empty string clears it.
// Both are conditions under which an upgrade must not start, and they are
// distinguished because the remedies are opposite -- one is a disk, the other
// is a database.
func (s *Server) SetEtcdAlarm(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.etcdAlarmType = name
}

func (s *Server) etcdAlarm() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.etcdAlarmType
}

// SetEtcdQuorum sets whether etcd can confirm a quorum.
//
// A cluster without one still answers a member list -- each member knows who
// it thinks is there -- and cannot take a snapshot, because it cannot confirm
// that what it would read is current. That asymmetry is the no-quorum
// fallback's whole point,
// so it is the part the simulator has to get right.
func (s *Server) SetEtcdQuorum(has bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.etcdNoQuorum = !has
}

// SetEtcdSilent makes etcd answer no status while its data stays where it is,
// which is an etcd that has stopped.
func (s *Server) SetEtcdSilent(silent bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.etcdSilent = silent
}

func (s *Server) etcdIsSilent() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.etcdSilent
}

func (s *Server) etcdHasQuorum() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.etcdNoQuorum
}

// SetUpgradeRefused makes the installer exit non-zero.
//
// It is the outcome that is easiest to get wrong at the call site: the node is
// still running what it was running, and reporting it the way a dropped
// connection is reported would send somebody to look for a node that is fine.
func (s *Server) SetUpgradeRefused(refused bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.upgradeRefuses = refused
}

func (s *Server) upgradeRefused() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.upgradeRefuses
}

// imageService serves the pull Talos v1.13 moved off MachineService. A node
// older than that does not have the service and answers Unimplemented.
type imageService struct {
	machine.UnimplementedImageServiceServer
	server *Server
}

// Pull records that an image is on the node, in the store the request names.
func (i *imageService) Pull(
	req *machine.ImageServicePullRequest,
	stream grpc.ServerStreamingServer[machine.ImageServicePullResponse],
) error {
	if err := i.server.node.up(); err != nil {
		return err
	}
	if i.server.node.isTalos112() {
		return status.Error(codes.Unimplemented, "talossim: this node's Talos has no ImageService")
	}

	ref := req.GetImageRef()
	if ref == "" {
		return status.Error(codes.InvalidArgument, "talossim: the pull request names no image")
	}
	if _, err := versionFromInstaller(ref); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	store, err := imageStore(req.GetContainerd())
	if err != nil {
		return err
	}
	i.server.node.pullImage(store + ref)

	return stream.Send(&machine.ImageServicePullResponse{
		Response: &machine.ImageServicePullResponse_Name{Name: ref},
	})
}
