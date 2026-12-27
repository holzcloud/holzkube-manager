// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package talossim

import (
	"context"
	"crypto"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	cosiapi "github.com/cosi-project/runtime/api/v1alpha1"
	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/cosi-project/runtime/pkg/state/impl/namespaced"
	cosiserver "github.com/cosi-project/runtime/pkg/state/protobuf/server"
	"google.golang.org/grpc"

	x509res "github.com/siderolabs/crypto/x509"

	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	machinetype "github.com/siderolabs/talos/pkg/machinery/config/machine"
	"github.com/siderolabs/talos/pkg/machinery/nethelpers"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"
	"github.com/siderolabs/talos/pkg/machinery/resources/cluster"
	configres "github.com/siderolabs/talos/pkg/machinery/resources/config"
	"github.com/siderolabs/talos/pkg/machinery/resources/hardware"
	"github.com/siderolabs/talos/pkg/machinery/resources/k8s"
	"github.com/siderolabs/talos/pkg/machinery/resources/network"
	runtimeres "github.com/siderolabs/talos/pkg/machinery/resources/runtime"
	secretsres "github.com/siderolabs/talos/pkg/machinery/resources/secrets"

	"github.com/holzcloud/holzkube-manager/internal/talos"
)

// COSI returns the node's resource state.
//
// It is the read surface holzkube-manager actually uses: client.Client.COSI is
// a state.State, it supports Watch, and the resources that carry a node's
// identity, addresses, disks and services all live there rather than behind a
// typed RPC. A test seeds through this accessor and the production client reads
// what it seeded over the wire; a scenario that has to remove a resource --
// k8s_down -- removes it through the same one.
func (s *Server) COSI() state.State { return s.cosi }

// registerCOSI builds the in-memory resource state and registers it on the
// gRPC server.
//
// srv is the same server MachineService is registered on, and that is
// load-bearing rather than tidy: the production client builds its COSI adapter
// from the one *grpc.ClientConn it dialled, so a state server living on a
// second listener would be reachable by a hand-written test and invisible to
// the client the product ships. That divergence -- the simulator passing a
// test the real client could not -- is the whole thing this simulator must
// never do.
func (s *Server) registerCOSI(srv *grpc.Server) {
	s.cosi = state.WrapCore(namespaced.NewState(func(resource.Namespace) state.CoreState { return inmem.NewState() }))

	cosiapi.RegisterStateServer(srv, cosiserver.NewState(s.cosi))
}

// SetHostname changes what the node calls itself, the way a configuration
// apply does on a real machine.
//
// Both halves, and the second is the one that matters. A real node's hostname
// lives in network.HostnameStatus; the hostname in each RPC's response
// envelope is a copy Talos fills in from there, and every reader in this
// product that wants a hostname reads the resource (facts.go). A simulator
// that changed only the envelope would let a test assert a rename that no
// production reader would ever have seen -- the simulator passing a test the
// real node could not.
func (s *Server) SetHostname(ctx context.Context, hostname string) error {
	s.node.setHostname(hostname)

	_, err := safe.StateUpdateWithConflicts(ctx, s.COSI(),
		network.NewHostnameStatus(network.NamespaceName, network.HostnameID).Metadata(),
		func(r *network.HostnameStatus) error {
			r.TypedSpec().Hostname = hostname
			return nil
		})
	if err != nil {
		return fmt.Errorf("talossim: set hostname to %q: %w", hostname, err)
	}
	return nil
}

// checkConfig refuses what a node would refuse.
func checkConfig(raw []byte) error {
	_, err := loadConfig(raw)
	return err
}

func loadConfig(raw []byte) (talosconfig.Provider, error) {
	provider, err := configloader.NewFromBytes(raw)
	if err != nil {
		return nil, fmt.Errorf("talossim: the applied machine configuration does not load: %w", err)
	}
	// Loading is not accepting. A three-line fragment loads, and a real node
	// refuses it: it names no machine type, no cluster and no secrets. This
	// simulator stored such a fragment as the node's whole configuration, and
	// the Kubernetes upgrade passed every test while doing exactly that.
	if _, err := provider.ValidateAsClient(simValidationMode{}); err != nil {
		return nil, fmt.Errorf("talossim: the applied machine configuration is not valid: %w", err)
	}
	return provider, nil
}

// setMachineConfig replaces the node's active machine configuration.
//
// It is what makes ApplyConfiguration an operation rather than a counter: the
// resource this writes is the one facts.go and every other reader in this
// product gets when it asks a node for its configuration, so an operation that
// writes configuration and reads it back is measured against what the node
// would actually serve.
//
// An unparseable configuration is refused rather than stored. A real node
// validates before it writes, and a simulator that accepted anything would let
// a test pass on a document Talos rejects.
func (s *Server) setMachineConfig(ctx context.Context, raw []byte) error {
	provider, err := loadConfig(raw)
	if err != nil {
		return err
	}

	next := configres.NewMachineConfig(provider)

	// Destroy and create rather than update, and that was measured: an update
	// that copied the whole resource copied its metadata too, so every attempt
	// carried the wrong version and StateUpdateWithConflicts retried until the
	// caller's deadline. A real node replaces its configuration wholesale, so
	// this is also the closer model.
	if err := s.COSI().Destroy(ctx, next.Metadata()); err != nil && !state.IsNotFoundError(err) {
		return fmt.Errorf("talossim: replacing the machine configuration: %w", err)
	}
	if err := s.COSI().Create(ctx, next); err != nil {
		return fmt.Errorf("talossim: storing the applied machine configuration: %w", err)
	}

	// A configuration that names a hostname renames the node, as it does on a
	// real one. An automatic hostname ("auto: stable") says nothing
	// the simulator can reproduce, so only a static one is taken.
	if hc := provider.NetworkHostnameConfig(); hc != nil && hc.Hostname() != "" {
		if err := s.SetHostname(ctx, hc.Hostname()); err != nil {
			return err
		}
	}

	// The kubelet and the control-plane static pods follow the configuration,
	// which is what a Kubernetes upgrade writes and then waits on.
	if err := s.syncKubelet(ctx, provider); err != nil {
		return err
	}
	if err := s.syncStaticPods(ctx, provider); err != nil {
		return err
	}

	// And the node's TLS follows its configuration, which is the half that
	// makes a CA rotation measurable: the authorities it accepts a client
	// certificate from, and the one its own certificate is issued by. Read
	// through machinery's own accessors rather than by parsing the YAML again
	// here, so the simulator and the product read the same fields.
	var acceptedCAs [][]byte
	for _, a := range provider.Machine().Security().AcceptedCAs() {
		acceptedCAs = append(acceptedCAs, a.Crt)
	}
	issuing := provider.Machine().Security().IssuingCA()
	if issuing == nil {
		return nil
	}
	if err := s.pki.rotate(issuing.Crt, issuing.Key, acceptedCAs); err != nil {
		return err
	}
	return nil
}

// seedCOSI puts the resources a freshly booted node would already have into
// the state.
//
// It goes through Server.COSI rather than through the state value directly, so
// that seeding and a scenario's mutation are the same operation against the
// same object. A read against an unseeded node returns NotFound, which is a
// truthful answer but not a useful starting point: the point of the simulator
// is that a caller can ask it something before the test has done anything.
func (s *Server) seedCOSI(ctx context.Context) error {
	// The hardware information is what the facts read starts from, so a node
	// configured to fail that read simply does not get it. Everything below is
	// still seeded: the node answers, it is the facts that cannot be read, and
	// skipping the whole seed would make it a different and less interesting
	// node.
	if s.opts.FactsUnavailable {
		return s.seedTheRest(ctx)
	}

	info := hardware.NewSystemInformation(hardware.SystemInformationID)
	info.TypedSpec().Manufacturer = "talossim"
	info.TypedSpec().ProductName = "simulated node"
	info.TypedSpec().Version = s.opts.TalosVersion
	info.TypedSpec().SerialNumber = "SIM-" + s.opts.Hostname
	info.TypedSpec().UUID = nodeUUID(s.opts.Hostname)

	if err := s.COSI().Create(ctx, info); err != nil {
		return fmt.Errorf("talossim: seed %s: %w", hardware.SystemInformationType, err)
	}

	return s.seedTheRest(ctx)
}

// SetFactsUnavailable takes the node's hardware information away, or puts it
// back.
//
// It is the running-node equivalent of the FactsUnavailable option, for the
// tests that need a node to start healthy and then stop being readable --
// which is the sequence an operator actually sees, and the only one in which
// "it used to work" is part of the evidence.
func (s *Server) SetFactsUnavailable(ctx context.Context, unavailable bool) error {
	info := hardware.NewSystemInformation(hardware.SystemInformationID)

	if unavailable {
		err := s.COSI().Destroy(ctx, info.Metadata())
		if err != nil && !state.IsNotFoundError(err) {
			return fmt.Errorf("talossim: remove %s: %w", hardware.SystemInformationType, err)
		}
		return nil
	}

	info.TypedSpec().Manufacturer = "talossim"
	info.TypedSpec().ProductName = "simulated node"
	info.TypedSpec().Version = s.opts.TalosVersion
	info.TypedSpec().SerialNumber = "SIM-" + s.opts.Hostname
	info.TypedSpec().UUID = nodeUUID(s.opts.Hostname)

	if err := s.COSI().Create(ctx, info); err != nil && !state.IsConflictError(err) {
		return fmt.Errorf("talossim: restore %s: %w", hardware.SystemInformationType, err)
	}
	return nil
}

// seedTheRest is everything a freshly booted node has apart from its hardware
// information.
func (s *Server) seedTheRest(ctx context.Context) error {
	addr, err := netip.ParseAddr(s.opts.NodeIP)
	if err != nil {
		return fmt.Errorf("talossim: node address %q: %w", s.opts.NodeIP, err)
	}

	bits := 32
	if addr.Is6() {
		bits = 128
	}

	nodeAddr := network.NewNodeAddress(network.NamespaceName, network.NodeAddressDefaultID)
	nodeAddr.TypedSpec().Addresses = []netip.Prefix{netip.PrefixFrom(addr, bits)}
	nodeAddr.TypedSpec().SortAlgorithm = nethelpers.AddressSortAlgorithmV2

	if err := s.COSI().Create(ctx, nodeAddr); err != nil {
		return fmt.Errorf("talossim: seed %s: %w", network.NodeAddressType, err)
	}

	hostname := network.NewHostnameStatus(network.NamespaceName, network.HostnameID)
	hostname.TypedSpec().Hostname = s.opts.Hostname

	if err := s.COSI().Create(ctx, hostname); err != nil {
		return fmt.Errorf("talossim: seed %s: %w", network.HostnameStatusType, err)
	}

	if err := s.seedHardware(ctx); err != nil {
		return err
	}
	if err := s.seedSecurityState(ctx); err != nil {
		return err
	}
	if err := s.seedKernelCmdline(ctx); err != nil {
		return err
	}
	if err := s.seedCertificates(ctx); err != nil {
		return err
	}
	if err := s.seedExtensions(ctx); err != nil {
		return err
	}
	if err := s.seedCluster(ctx); err != nil {
		return err
	}

	if err := s.seedVolumes(ctx); err != nil {
		return err
	}

	return s.seedKubernetes(ctx)
}

// seedVolumes is the system volumes a reset can name.
func (s *Server) seedVolumes(ctx context.Context) error {
	type volume struct {
		id, location string
		kind         block.VolumeType
	}
	volumes := []volume{
		{"STATE", "/dev/sda5", block.VolumeTypePartition},
		{"EPHEMERAL", "/dev/sda6", block.VolumeTypePartition},
	}
	switch s.opts.EtcdVolume {
	case EtcdVolumeDirectory:
		volumes = append(volumes, volume{"ETCD", "", block.VolumeTypeDirectory})
	case EtcdVolumePartition:
		volumes = append(volumes, volume{"ETCD", "/dev/sda7", block.VolumeTypePartition})
	}

	for _, v := range volumes {
		status := block.NewVolumeStatus(block.NamespaceName, v.id)
		status.TypedSpec().Phase = block.VolumePhaseReady
		status.TypedSpec().Type = v.kind
		status.TypedSpec().Location = v.location
		if err := s.COSI().Create(ctx, status); err != nil {
			return fmt.Errorf("talossim: seed %s: %w", block.VolumeStatusType, err)
		}
	}
	return nil
}

// seedHardware puts the inventory facts the node detail screen shows into the
// state.
//
// They are COSI resources rather than answers to Memory() and CPUInfo() calls
// because that is where a real node keeps them, and because a dashboard that
// re-asked those RPCs on a timer would be blind polling, which the product
// does not do.
// The two halves -- what the simulator serves and what
// talos.ClusterClient reads -- grow together or the field is not testable.
func (s *Server) seedHardware(ctx context.Context) error {
	for i := range s.opts.CPUs {
		cpu := hardware.NewProcessorInfo(strconv.Itoa(i))
		cpu.TypedSpec().Manufacturer = "SimuCorp"
		cpu.TypedSpec().ProductName = "Simulated CPU"
		cpu.TypedSpec().CoreCount = 4
		cpu.TypedSpec().ThreadCount = 8
		cpu.TypedSpec().MaxSpeed = 3600

		if err := s.COSI().Create(ctx, cpu); err != nil {
			return fmt.Errorf("talossim: seed %s: %w", hardware.ProcessorType, err)
		}
	}

	// One module carrying the whole capacity. A real board reports several and
	// holzkube-manager sums them; one module exercises the same sum with one term.
	mem := hardware.NewMemoryModuleInfo("DIMM0")
	mem.TypedSpec().Size = uint32(s.opts.MemoryMiB) //nolint:gosec // fixture sizes are far below the uint32 ceiling
	mem.TypedSpec().Manufacturer = "SimuCorp"
	mem.TypedSpec().DeviceLocator = "DIMM0"

	if err := s.COSI().Create(ctx, mem); err != nil {
		return fmt.Errorf("talossim: seed %s: %w", hardware.MemoryModuleType, err)
	}

	for _, d := range s.opts.Disks {
		disk := block.NewDisk(block.NamespaceName, d.Device)
		disk.TypedSpec().DevPath = "/dev/" + d.Device
		disk.TypedSpec().Size = d.Size
		disk.TypedSpec().PrettySize = prettySize(d.Size)
		disk.TypedSpec().Model = d.Model
		disk.TypedSpec().Serial = d.Serial
		disk.TypedSpec().WWID = d.WWID
		disk.TypedSpec().Transport = d.Transport

		if err := s.COSI().Create(ctx, disk); err != nil {
			return fmt.Errorf("talossim: seed %s: %w", block.DiskType, err)
		}
	}

	link := network.NewLinkStatus(network.NamespaceName, "eth0")
	link.TypedSpec().Type = nethelpers.LinkEther
	link.TypedSpec().LinkState = true
	link.TypedSpec().MTU = 1500
	link.TypedSpec().SpeedMegabits = 1000
	link.TypedSpec().Driver = "simnet"
	link.TypedSpec().HardwareAddr = nethelpers.HardwareAddr(hardwareAddr(s.opts.Hostname))

	if err := s.COSI().Create(ctx, link); err != nil {
		return fmt.Errorf("talossim: seed %s: %w", network.LinkStatusType, err)
	}

	// One pod's veth, which every Kubernetes node has one of per pod. It is
	// an Ethernet link by type and not a physical one by kind, and a reader
	// that told the two apart by type alone would list every pod as a NIC --
	// NetworkDeviceStats carries its counters too (hardware.go).
	veth := network.NewLinkStatus(network.NamespaceName, "veth3f2a1b9c")
	veth.TypedSpec().Type = nethelpers.LinkEther
	veth.TypedSpec().Kind = "veth"
	veth.TypedSpec().LinkState = true
	veth.TypedSpec().MTU = 1450
	veth.TypedSpec().SpeedMegabits = 10000
	veth.TypedSpec().Driver = "veth"

	if err := s.COSI().Create(ctx, veth); err != nil {
		return fmt.Errorf("talossim: seed %s: %w", network.LinkStatusType, err)
	}

	return nil
}

// seedExtensions puts the node's system extensions into the state, including
// the virtual "schematic" one that carries the Image Factory schematic id.
//
// A node with no SchematicID configured gets no such resource at all, and that
// absence is the point: it is what a node not installed from a Factory image
// looks like, and holzkube-manager has to report it as "none" rather than derive one
// from the Talos version.
// seedKernelCmdline puts the node's own boot command line into the state.
//
// It is what the upgrade's drift comparison reads on one side, and the
// simulator has to serve it for that check to be a check rather than an error
// nobody sees: the drift comparison treats a read it cannot perform as "no
// drift", which is the conservative direction and is also silent.
//
// The default carries the arguments Talos sets for itself, so a node with no
// KernelArgs option configured shows *no* drift -- if it showed drift, every
// node in every cluster would be blocked and the check would be switched off.
func (s *Server) seedKernelCmdline(ctx context.Context) error {
	args := append([]string{
		"init_on_alloc=1", "slab_nomerge", "pti=on", "consoleblank=0",
		"talos.platform=metal", "printk.devkmsg=on",
	}, s.opts.KernelArgs...)

	cmdline := runtimeres.NewKernelCmdline()
	cmdline.TypedSpec().Cmdline = strings.Join(args, " ")

	if err := s.COSI().Create(ctx, cmdline); err != nil {
		return fmt.Errorf("talossim: seed %s: %w", runtimeres.KernelCmdlineType, err)
	}
	return nil
}

// seedSecurityState puts the node's own account of how it booted into the
// state.
//
// BootedWithUKI follows SecureBoot rather than being a second option, because
// that is how a real Talos boots: SecureBoot means a signed unified kernel
// image. A simulator that let the two be set independently would let a test
// assert a combination no node produces.
func (s *Server) seedSecurityState(ctx context.Context) error {
	state := runtimeres.NewSecurityStateSpec(runtimeres.NamespaceName)
	state.TypedSpec().SecureBoot = s.opts.SecureBoot
	state.TypedSpec().BootedWithUKI = s.opts.SecureBoot
	if s.opts.SecureBoot {
		state.TypedSpec().UKISigningKeyFingerprint = "SIM-UKI-" + s.opts.Hostname
	}

	if err := s.COSI().Create(ctx, state); err != nil {
		return fmt.Errorf("talossim: seed %s: %w", runtimeres.SecurityStateType, err)
	}
	return nil
}

func (s *Server) seedExtensions(ctx context.Context) error {
	if s.opts.SchematicID == "" {
		return nil
	}

	ext := runtimeres.NewExtensionStatus(runtimeres.NamespaceName, "0")
	ext.TypedSpec().Metadata.Name = talos.SchematicExtensionName
	ext.TypedSpec().Metadata.Version = s.opts.SchematicID

	if err := s.COSI().Create(ctx, ext); err != nil {
		return fmt.Errorf("talossim: seed %s: %w", runtimeres.ExtensionStatusType, err)
	}
	return nil
}

// seedCluster puts the cluster membership and the node's active machine
// configuration into the state.
//
// The machine configuration is the whole reason a simulated cluster exists:
// the adoption path reads it off a control-plane node and derives the secrets
// bundle from it, and a node serving a hand-written stub would let that
// derivation pass a test it could not pass against Talos.
func (s *Server) seedCluster(ctx context.Context) error {
	for _, m := range s.opts.Members {
		if err := s.AddMember(ctx, m); err != nil {
			return err
		}
	}
	return s.seedMachineConfig(ctx)
}

// AddMember puts one more cluster.Member into this node's discovery, as a
// node joining the cluster does on a real one.
func (s *Server) AddMember(ctx context.Context, m MemberFixture) error {
	member := cluster.NewMember(cluster.NamespaceName, m.ID)
	member.TypedSpec().Hostname = m.Hostname
	member.TypedSpec().NodeID = m.ID
	member.TypedSpec().OperatingSystem = "Talos (" + s.opts.TalosVersion + ")"
	member.TypedSpec().MachineType = machinetype.TypeWorker

	if m.ControlPlane {
		member.TypedSpec().MachineType = machinetype.TypeControlPlane
		member.TypedSpec().ControlPlane = &cluster.ControlPlane{APIServerPort: 6443}
	}

	for _, a := range m.Addresses {
		addr, err := netip.ParseAddr(a)
		if err != nil {
			return fmt.Errorf("talossim: member %s address %q: %w", m.ID, a, err)
		}
		member.TypedSpec().Addresses = append(member.TypedSpec().Addresses, addr)
	}

	if err := s.COSI().Create(ctx, member); err != nil {
		return fmt.Errorf("talossim: seed %s: %w", cluster.MemberType, err)
	}
	return nil
}

func (s *Server) seedMachineConfig(ctx context.Context) error {
	if s.opts.Cluster == nil {
		return nil
	}

	provider, err := configloader.NewFromBytes(s.opts.Cluster.Config(s.opts.ControlPlane))
	if err != nil {
		return fmt.Errorf("talossim: load simulated machine config: %w", err)
	}

	if err := s.COSI().Create(ctx, configres.NewMachineConfig(provider)); err != nil {
		return fmt.Errorf("talossim: seed %s: %w", configres.MachineConfigType, err)
	}
	return s.syncStaticPods(ctx, provider)
}

// syncStaticPods writes what the kubelet would report back about the three
// control-plane static pods: running, ready, on the image the configuration
// names. A real node gets there by the kubelet restarting the pod; here the
// configuration is the whole story, which is what lets the Kubernetes upgrade
// wait for a component to come back on its new image and be tested doing so.
func (s *Server) syncStaticPods(ctx context.Context, provider talosconfig.Provider) error {
	if provider.Machine() == nil || !provider.Machine().Type().IsControlPlane() {
		return nil
	}
	hostname := s.node.snapshot().Hostname
	for _, pod := range []struct{ name, image string }{
		{"kube-apiserver", provider.K8sAPIServerConfig().Image()},
		{"kube-controller-manager", provider.K8sControllerManagerConfig().Image()},
		{"kube-scheduler", provider.K8sSchedulerConfig().Image()},
	} {
		st := k8s.NewStaticPodStatus(k8s.NamespaceName, "kube-system/"+pod.name+"-"+hostname)
		st.TypedSpec().PodStatus = map[string]any{
			"phase":      "Running",
			"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
			"containerStatuses": []any{map[string]any{
				"name": pod.name, "image": pod.image, "ready": true,
			}},
		}
		if err := s.COSI().Destroy(ctx, st.Metadata()); err != nil && !state.IsNotFoundError(err) {
			return fmt.Errorf("talossim: replace %s: %w", st.Metadata().ID(), err)
		}
		if err := s.COSI().Create(ctx, st); err != nil {
			return fmt.Errorf("talossim: write %s: %w", st.Metadata().ID(), err)
		}
	}
	return nil
}

// syncKubelet points the node's KubeletSpec at the kubelet image the applied
// configuration names, which is where the node's Kubernetes version is read
// from. A node with no KubeletSpec -- Kubernetes down -- is left so.
func (s *Server) syncKubelet(ctx context.Context, provider talosconfig.Provider) error {
	kubelet := provider.K8sKubeletConfig()
	if kubelet == nil {
		return nil
	}
	image := kubelet.Image()
	if image == "" {
		return nil
	}
	_, err := safe.StateUpdateWithConflicts(ctx, s.COSI(),
		k8s.NewKubeletSpec(k8s.NamespaceName, k8s.KubeletID).Metadata(),
		func(r *k8s.KubeletSpec) error {
			r.TypedSpec().Image = image
			return nil
		})
	if err != nil && !state.IsNotFoundError(err) {
		return fmt.Errorf("talossim: point the kubelet at %s: %w", image, err)
	}
	return nil
}

// prettySize renders a byte count the way Talos does, to one decimal place in
// the largest unit that keeps the number under a thousand.
func prettySize(n uint64) string {
	const unit = 1000
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "kMGTPE"[exp])
}

// hardwareAddr derives a stable locally-administered MAC from the hostname, so
// that two runs of the same test see the same address.
func hardwareAddr(hostname string) net.HardwareAddr {
	sum := memberID(hostname)
	return net.HardwareAddr{
		0x02,
		byte(sum >> 32), byte(sum >> 24), byte(sum >> 16), byte(sum >> 8), byte(sum),
	}
}

// seedKubernetes puts the node's Kubernetes-side resources into the state.
//
// It is separate from the rest of the seeding because it is also the restore
// path for the k8s_down scenario, which removes exactly these. A scenario that
// removed a resource nothing could put back would be a one-way door: the first
// test to inject it would leave every later test on that node looking at a
// cluster with no Kubernetes.
func (s *Server) seedKubernetes(ctx context.Context) error {
	nodename := k8s.NewNodename(k8s.NamespaceName, k8s.NodenameID)
	nodename.TypedSpec().Nodename = s.opts.Hostname

	if err := s.COSI().Create(ctx, nodename); err != nil {
		return fmt.Errorf("talossim: seed %s: %w", k8s.NodenameType, err)
	}

	// The kubelet's image tag is where the node's Kubernetes version comes
	// from. It is a k8s-namespace resource, so k8s_down removes it
	// along with the nodename -- which is exactly right: with Kubernetes down
	// the version becomes unknown, while every LevelNode fact stays confirmed.
	kubelet := k8s.NewKubeletSpec(k8s.NamespaceName, k8s.KubeletID)
	kubelet.TypedSpec().Image = s.opts.KubeletImage
	kubelet.TypedSpec().ExpectedNodename = s.opts.Hostname

	if err := s.COSI().Create(ctx, kubelet); err != nil {
		return fmt.Errorf("talossim: seed %s: %w", k8s.KubeletSpecType, err)
	}

	return nil
}

// nodeUUID derives a stable SMBIOS-shaped identifier from the hostname.
//
// The inventory's rule is that the SMBIOS UUID is the node's primary
// key and an IP address is not, so the simulator has to have one, and it has
// to be the same across two calls for a test about identity to mean anything.
func nodeUUID(hostname string) string {
	sum := memberID(hostname)

	// The masks are what keep each group inside its width; the format verbs
	// then print the fixed number of hex digits a UUID has. Doing the
	// narrowing with masks rather than with conversions keeps the arithmetic
	// visibly total -- there is no value of sum for which a group overflows.
	return fmt.Sprintf("%08x-%04x-4%03x-8%03x-%012x",
		(sum>>32)&0xffffffff,
		(sum>>16)&0xffff,
		(sum>>4)&0x0fff,
		sum&0x0fff,
		sum&0xffffffffffff,
	)
}

// simValidationMode is the RuntimeMode the validator asks about. Not requiring
// an install matches internal/machineconfig's own check, so the simulator
// refuses what the product would refuse and no more.
type simValidationMode struct{}

func (simValidationMode) String() string        { return "talossim" }
func (simValidationMode) RequiresInstall() bool { return false }
func (simValidationMode) InContainer() bool     { return false }

// seedCertificates puts the certificates a node holds into the state, as the
// secrets resources Talos keeps them in.
//
// The Talos API authority is the node's own, which in a cluster is the
// cluster's OS CA. The etcd and Kubernetes ones, and every issued certificate,
// are minted here with the lifetimes the options give, because their expiry is
// the fact under test. Workers have no etcd and no Kubernetes API server, so
// they are not given those, as on a real node.
func (s *Server) seedCertificates(ctx context.Context) error {
	issuedFor := s.opts.IssuedCertificateValidity
	if issuedFor == 0 {
		issuedFor = 365 * 24 * time.Hour
	}
	authorityFor := s.opts.AuthorityValidity
	if authorityFor == 0 {
		authorityFor = 10 * 365 * 24 * time.Hour
	}
	now := time.Now()

	osCA := &x509res.PEMEncodedCertificateAndKey{Crt: s.pki.caPEM()}
	osRoot := secretsres.NewOSRoot(secretsres.OSRootID)
	osRoot.TypedSpec().IssuingCA = osCA
	if err := s.COSI().Create(ctx, osRoot); err != nil {
		return fmt.Errorf("talossim: seed %s: %w", secretsres.OSRootType, err)
	}

	mint := func(name string, parent *x509.Certificate, parentKey crypto.Signer, ca bool, validity time.Duration) (*x509res.PEMEncodedCertificateAndKey, *x509.Certificate, crypto.Signer, error) {
		tmpl := &x509.Certificate{
			Subject:  pkix.Name{CommonName: name},
			NotAfter: now.Add(validity),
		}
		if ca {
			tmpl.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature
			tmpl.BasicConstraintsValid = true
			tmpl.IsCA = true
		}
		key, der, err := issue(parent, parentKey, tmpl)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("talossim: certificate %q: %w", name, err)
		}
		return &x509res.PEMEncodedCertificateAndKey{
			Crt: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		}, mustLeaf(der), key, nil
	}

	api, _, _, err := mint("talossim "+s.opts.Hostname+" apid", s.pki.caCert, s.pki.caKey, false, issuedFor)
	if err != nil {
		return err
	}
	apiRes := secretsres.NewAPI()
	apiRes.TypedSpec().Server = api
	if err := s.COSI().Create(ctx, apiRes); err != nil {
		return fmt.Errorf("talossim: seed %s: %w", secretsres.APIType, err)
	}

	if !s.opts.ControlPlane {
		return nil
	}

	etcdCA, etcdCert, etcdKey, err := mint("talossim etcd CA", nil, nil, true, authorityFor)
	if err != nil {
		return err
	}
	etcdRoot := secretsres.NewEtcdRoot(secretsres.EtcdRootID)
	etcdRoot.TypedSpec().EtcdCA = etcdCA
	if err := s.COSI().Create(ctx, etcdRoot); err != nil {
		return fmt.Errorf("talossim: seed %s: %w", secretsres.EtcdRootType, err)
	}

	etcdServer, _, _, err := mint("talossim etcd server", etcdCert, etcdKey, false, issuedFor)
	if err != nil {
		return err
	}
	etcdPeer, _, _, err := mint("talossim etcd peer", etcdCert, etcdKey, false, issuedFor)
	if err != nil {
		return err
	}
	etcdRes := secretsres.NewEtcd()
	etcdRes.TypedSpec().Etcd = etcdServer
	etcdRes.TypedSpec().EtcdPeer = etcdPeer
	if err := s.COSI().Create(ctx, etcdRes); err != nil {
		return fmt.Errorf("talossim: seed %s: %w", secretsres.EtcdType, err)
	}

	k8sCA, k8sCert, k8sKey, err := mint("talossim kubernetes CA", nil, nil, true, authorityFor)
	if err != nil {
		return err
	}
	k8sRoot := secretsres.NewKubernetesRoot(secretsres.KubernetesRootID)
	k8sRoot.TypedSpec().IssuingCA = k8sCA
	if err := s.COSI().Create(ctx, k8sRoot); err != nil {
		return fmt.Errorf("talossim: seed %s: %w", secretsres.KubernetesRootType, err)
	}

	apiServer, _, _, err := mint("talossim kube-apiserver", k8sCert, k8sKey, false, issuedFor)
	if err != nil {
		return err
	}
	dyn := secretsres.NewKubernetesDynamicCerts()
	dyn.TypedSpec().APIServer = apiServer
	if err := s.COSI().Create(ctx, dyn); err != nil {
		return fmt.Errorf("talossim: seed %s: %w", secretsres.KubernetesDynamicCertsType, err)
	}
	return nil
}

// NodeUUID is the identifier the node of that hostname reports.
func NodeUUID(hostname string) string { return nodeUUID(hostname) }
