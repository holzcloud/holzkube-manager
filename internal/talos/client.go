// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package talos

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cosi-project/runtime/pkg/state"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/siderolabs/talos/pkg/machinery/api/common"
	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/siderolabs/talos/pkg/machinery/resources/block"

	"github.com/holzcloud/holzkube-manager/internal/model"
)

// ClusterClient is a connection to a configured Talos node, using full cluster
// mTLS.
//
// It is a separate type from the maintenance-mode client rather than one type
// with a mode flag. The two speak different API surfaces and trust
// different things, and a single type with a boolean is an invitation to write
// code that forgets to check it -- the same argument store.SettingsStore makes
// for not having a List method.
type ClusterClient struct {
	conn *conn

	// observer hears every configuration this client sends; see ApplyObserver.
	observer ApplyObserver
}

// MaintenanceClient is a connection to a node that has not been configured yet.
//
// Its method set is the whole design. Maintenance mode realistically serves
// ApplyConfiguration, Version, Disks and COSI reads, so this type serves
// exactly those and nothing else -- which means a cluster-only call against a
// node in maintenance mode is a compile error rather than a runtime rejection.
// That is what "the two clients cannot be confused" has to mean, and it is
// the difference between a failure the person writing the line pays for
// and a failure whoever reaches it in production pays for.
//
// machinery provides no such split: both connect paths produce the same
// *client.Client and nothing on the value records its mode. The separation is
// built entirely here, which is why growing this type is easy and why
// TestMaintenanceClientMethodSetIsClosed pins the set whole rather than
// asserting that one particular method is absent.
//
// internal/auth's package doc names what that package must not know; this type
// says the mirror image -- what it must not be able to do.
type MaintenanceClient struct {
	conn *conn
}

// conn is the shared connection both client types are built on.
//
// It exists so the two constructors cannot drift in how they dial, and -- more
// importantly -- so there is exactly one call path. The deadline gate and the
// retry loop are installed on it as gRPC interceptors rather than inside each
// wrapper method, because a policy that has to be remembered once per method is
// a policy that will be forgotten in one of them, and the method somebody
// forgets is the one that hangs forever in production.
type conn struct {
	c      *client.Client
	target Target
	dialer Dialer

	// now is the clock. It is a field rather than a call to time.Now so that
	// the deadline and breaker behaviour can be tested at the durations it
	// actually runs at instead of at durations chosen to keep a test fast --
	// the same reason auth.Service carries one.
	now func() time.Time

	// backoff is the jitter draw, for the same reason now is the clock: it is
	// deliberately random, and a test that means to count what the retry loop
	// decided cannot count it against a random variable. See conn.nextBackoff.
	backoff func(attempt int) time.Duration

	// mode is the process's operating decisions, carried down so that the
	// liveness probe can consult AllowPreRelease. DryRun is not read here --
	// it is installed as an interceptor at dial time, which is the structural
	// version of the same idea -- and keeping the whole Mode rather than one
	// copied boolean means the next decision that has to reach this far does
	// not need a second field.
	mode Mode

	// pin is what the certificate check saw, or nil when this connection has
	// none. The liveness probe reads it: see pin.go for why the failure cannot
	// be recovered from the error gRPC produces.
	pin *pin
}

// dial is the one place either client type reaches a node.
func dial(ctx context.Context, d Dialer, t Target, c Creds, m Mode) (*conn, error) {
	if d == nil {
		return nil, errors.New("talos: nil dialer")
	}
	if t.Machine == "" {
		return nil, errors.New("talos: target has no machine ID; the address is a hint and never identity")
	}
	if c.TLS == nil {
		return nil, fmt.Errorf("talos: %s credentials carry no TLS configuration", c.Kind)
	}

	addr, err := d.Resolve(ctx, t)
	if err != nil {
		return nil, fmt.Errorf("talos: resolve %s: %w", t.Machine, err)
	}

	opts, err := d.DialOptions(ctx, t, c)
	if err != nil {
		return nil, fmt.Errorf("talos: dial options for %s: %w", t.Machine, err)
	}

	n := &conn{target: t, dialer: d, now: time.Now, backoff: retryBackoff, mode: m}

	// The policy interceptors are appended after the transport's own options,
	// so a Dialer cannot displace them: a transport chooses how bytes travel,
	// not whether a call carries a deadline.
	//
	// The dry-run gate is chained *after* the policy, which makes it the
	// innermost frame and therefore the last thing that runs before the
	// invoker hands the call to gRPC. Installing it here rather than in
	// either constructor is the structural half of the decision: this is the
	// one function both client types reach a node through, so there is no
	// constructor that can forget it and no method that can opt out.
	dryUnary, dryStream := dryRunInterceptor(m.DryRun)
	opts = append(opts,
		grpc.WithChainUnaryInterceptor(n.unaryPolicy, dryUnary),
		grpc.WithChainStreamInterceptor(n.streamPolicy, dryStream),
	)

	// client.WithNodes / client.WithNode are context decorators returning a
	// context.Context, not OptionFuncs -- they set the gRPC metadata apid uses
	// to proxy onward. They belong on the per-call context, which is why none
	// of them appears here.
	//
	// WithTLSConfig is what lets the maintenance path connect with no
	// talosconfig and no CA at all: a non-nil tlsConfig short-circuits in
	// client/connection.go before buildTLSConfig is consulted, which is exactly
	// what talosctl --insecure does. client/insecure_credentials.go is behind a
	// sidero.debug build tag and does not compile in a normal build.
	// The pin, applied here rather than in NewMaintenanceClient, because this
	// is the one function both client types reach a node through and a
	// constructor cannot forget what it does not do. Cluster credentials carry
	// no fingerprint and are unaffected; maintenance credentials carry the one
	// the operator read off the console, and it is the only trust anchor that
	// path has (see pin.go).
	tlsConf := c.TLS
	var pinRecord *pin
	if c.Fingerprint != "" {
		tlsConf, pinRecord, err = pinned(c.TLS, c.Fingerprint, t.Machine)
		if err != nil {
			return nil, err
		}
	}

	cl, err := client.New(ctx,
		client.WithTLSConfig(tlsConf),
		client.WithEndpoints(addr),
		client.WithGRPCDialOptions(opts...),
	)
	if err != nil {
		return nil, fmt.Errorf("talos: connect to %s: %w", t.Machine, err)
	}

	n.c = cl
	n.pin = pinRecord
	return n, nil
}

// unaryPolicy is the single path every unary call on either client type takes.
//
// It asks for the response trailers, because their presence is what separates
// "the node answered and refused" from "nothing answered". A server always
// sends trailers with its status; a call that never reached one has none. The
// status code cannot make that distinction on its own -- codes.Unavailable
// arrives both from a refused connection and from a node whose etcd is down --
// and getting it wrong is what would let one broken subsystem open a node's
// circuit breaker.
func (n *conn) unaryPolicy(
	ctx context.Context,
	method string,
	req, reply any,
	cc *grpc.ClientConn,
	invoker grpc.UnaryInvoker,
	opts ...grpc.CallOption,
) error {
	class, err := n.classOf(ctx, method)
	if err != nil {
		return err
	}

	// The gate runs before the class deadline is applied, not after. Applying
	// it first would mean every call had a deadline by the time anybody looked,
	// which is a default-less path -- the thing requireDeadline exists to
	// forbid -- in the shape that is hardest to notice.
	if err := requireDeadline(ctx); err != nil {
		return fmt.Errorf("talos: %s on %s: %w", shortMethod(method), n.target.Machine, err)
	}

	// context.WithTimeout takes the earlier of the two deadlines, so the class
	// is a ceiling on the caller's budget and never an extension of it.
	callCtx, cancel := context.WithTimeout(ctx, class.Deadline())
	defer cancel()

	return n.do(callCtx, method, func(attemptCtx context.Context) error {
		// Fresh per attempt: trailers from a previous attempt would make an
		// unreachable retry look like a node that answered.
		var trailer metadata.MD

		err := invoker(attemptCtx, method, req, reply, cc, append(opts, grpc.Trailer(&trailer))...)
		if err == nil {
			return nil
		}
		return classify(attemptCtx, shortMethod(method), n.target.Machine, len(trailer) > 0, err)
	})
}

// classOf resolves the deadline class for one call.
//
// The probe is the single case where a method's class is not derivable from its
// name: Version is a fast read at ten seconds and the constructors' liveness
// check at five, and it is the same RPC either way. The caller that means the
// liveness check says so on the context rather than the table carrying the
// method twice.
func (n *conn) classOf(ctx context.Context, method string) (DeadlineClass, error) {
	if method == MethodVersion && isProbeClass(ctx) {
		return ClassProbe, nil
	}

	class, ok := ClassOf(method)
	if !ok {
		return 0, fmt.Errorf("talos: %s on %s: %w", shortMethod(method), n.target.Machine, ErrUnclassifiedMethod)
	}
	return class, nil
}

// streamPolicy classifies a failure to open a server stream.
//
// A stream that opened and then failed is classified where it fails, on Recv,
// because at the moment a stream is created the node has not answered anything
// yet and there are no trailers to read.
func (n *conn) streamPolicy(
	ctx context.Context,
	desc *grpc.StreamDesc,
	cc *grpc.ClientConn,
	method string,
	streamer grpc.Streamer,
	opts ...grpc.CallOption,
) (grpc.ClientStream, error) {
	class, ok := ClassOf(method)
	if !ok {
		return nil, fmt.Errorf("talos: %s on %s: %w", shortMethod(method), n.target.Machine, ErrUnclassifiedMethod)
	}

	streamCtx, cancel := context.WithCancel(ctx)

	// A method that is a stream in the protocol but a bounded read in meaning
	// -- COSI List, EtcdRecover -- takes its class deadline as a total one. It
	// is only the unbounded classes that get no total deadline, because they
	// are the only ones that may legitimately run for hours.
	if !class.Unbounded() {
		if err := requireDeadline(ctx); err != nil {
			cancel()
			return nil, fmt.Errorf("talos: %s on %s: %w", shortMethod(method), n.target.Machine, err)
		}
		cancel()
		streamCtx, cancel = context.WithTimeout(ctx, class.Deadline())
	}

	// A stream is never retried, whatever the allowlist says about its class: a
	// retry restarts a partially consumed stream and silently duplicates or
	// drops data, and the caller cannot tell which.
	cs, err := streamer(streamCtx, desc, cc, method, opts...)
	if err != nil {
		cancel()
		return nil, classify(ctx, shortMethod(method), n.target.Machine, false, err)
	}

	return &policyStream{
		ClientStream: cs,
		conn:         n,
		op:           shortMethod(method),
		caller:       ctx,
		cancel:       cancel,
		unbounded:    class.Unbounded(),
		firstByte:    class.FirstByte(),
		idle:         class.StreamIdle(),
	}, nil
}

// policyStream applies the stream half of the deadline policy and classifies
// the errors a running stream produces.
type policyStream struct {
	grpc.ClientStream

	conn *conn
	op   string

	// caller is the context this stream was opened from, kept so that a
	// failure can be classified against the question classify actually means
	// to ask: did the caller change their mind?
	//
	// s.Context() cannot answer it. It is a child of this one that s.cancel
	// cancels, and s.cancel is this package's own cleanup of a stream that has
	// just failed -- so by the time a failure is classified, the stream's
	// context always reads as cancelled and classify always returned the error
	// untouched. KindUnreachable and KindRejected were therefore unreachable on
	// every stream in this product, and the breaker never heard about a node
	// that stopped answering mid-stream.
	caller context.Context //nolint:containedctx // a stream outlives the call that opened it and has to carry its own

	cancel context.CancelFunc

	// unbounded marks a stream of the stream class: no total deadline, bounded
	// instead by a first-byte deadline and an idle timeout.
	unbounded bool

	// firstByte and idle are the two halves of that bound, carried on the
	// stream rather than read from the package constants at the point of use.
	// There is one producer of these values -- the constructor above, from
	// StreamFirstByteDeadline and StreamIdleTimeout -- so the deadline policy
	// is unchanged; what the fields buy is a test that can run this logic at
	// durations that fit inside a test, which is the only way the window
	// between a receive completing and its timer being stopped can be staged
	// deterministically rather than met once in a million streams.
	firstByte time.Duration
	idle      time.Duration

	gotData bool
	starved atomic.Bool
}

// window is what the next receive is bounded by: the first-byte deadline until
// something has arrived on this stream, the idle timeout from then on.
//
// Zero means no bound, which is the watch class and only the watch class: a
// watch that has delivered its snapshot and then says nothing for an hour is a
// node on which nothing happened. See ClassWatch. Until the snapshot arrives
// the first-byte deadline applies to a watch like it does to anything else --
// a subscription that never opens is not silence, it is a failure to start.
func (s *policyStream) window() time.Duration {
	if s.gotData {
		return s.idle
	}
	return s.firstByte
}

// RecvMsg bounds the wait for the next message.
//
// The timer runs only while the caller is blocked here, which is what makes the
// idle timeout mean "the node is sending nothing" rather than "the caller has
// stopped reading". Those are different facts and only the first is a fault:
// under slow_log_consumer the caller's backpressure blocks the node's send, and
// a timer that ran on wall-clock time regardless of whether anybody was waiting
// would tear down a stream that was working exactly as designed.
func (s *policyStream) RecvMsg(m any) error {
	// settled is claimed by whichever of the timer and the receive reaches it
	// first, and the compare-and-swap is what makes the two mutually exclusive
	// rather than merely unlikely to coincide. A bare timer.Stop() does not:
	// the callback can already be running when the receive returns, so a
	// message that arrived on time is followed by a cancel of the stream that
	// delivered it, and starved is left set with nothing that resets it -- the
	// next failure is then reported as "no data for 60s" about a stream that
	// had just produced. Log streams are long-lived and the first-byte deadline
	// is 10 s, so that is a rare unreproducible bug report rather than a race
	// nobody ever meets.
	//
	// After the swap, starved set means exactly one thing: at the moment the
	// window expired, no message had arrived. That is the sentence the error
	// below claims, so it is now always true.
	var settled atomic.Bool

	if window := s.window(); s.unbounded && window > 0 {
		timer := time.AfterFunc(window, func() {
			if !settled.CompareAndSwap(false, true) {
				return
			}
			s.starved.Store(true)
			s.cancel()
		})
		defer timer.Stop()
	}

	err := s.ClientStream.RecvMsg(m)
	settled.Store(true)

	switch {
	case err == nil:
		s.gotData = true
		// Starvation is a statement about the wait that just ended, not a
		// property the stream keeps. Leaving it set would let a message the
		// transport had already buffered be followed by a cancellation
		// reported as a timeout that did not happen.
		s.starved.Store(false)
		return nil
	case errors.Is(err, io.EOF):
		// The ordinary end of a stream, and not a failure. It is returned
		// untouched so a caller's errors.Is(err, io.EOF) keeps working.
		s.cancel()
		return err
	}

	if s.starved.Load() {
		s.cancel()
		return &Error{
			Op:      s.op,
			Machine: s.conn.target.Machine,
			Kind:    KindTimeout,
			Err:     fmt.Errorf("no data for %v: %w", s.window(), context.DeadlineExceeded),
		}
	}

	// The trailer is read before the cancel, because cancelling is what makes
	// a trailer unavailable, and "were there trailers" is the whole of the
	// distinction between a node that never answered and one that refused.
	answered := len(s.Trailer()) > 0
	classified := classify(s.caller, s.op, s.conn.target.Machine, answered, err)
	s.cancel()
	return classified
}

// shortMethod is the trailing element of a gRPC full method name.
//
// The short name is what an operator reading an error recognises:
// "EtcdMemberList" is the call they made, "/machine.MachineService/..." is the
// protobuf's business.
func shortMethod(fullMethod string) string {
	if i := strings.LastIndexByte(fullMethod, '/'); i >= 0 {
		return fullMethod[i+1:]
	}
	return fullMethod
}

// NewClusterClient dials a configured node and proves it is answering.
//
// Construction is not a connectivity assertion on its own: machinery's
// client.New ignores its context, and the grpc.NewClient underneath it is lazy,
// so a client to an unplugged machine is built without complaint and fails at
// the first call instead. So this constructor ends with an
// explicit Version probe under the probe class deadline, and returns
// (nil, error) rather than a half-built value that looks connected.
//
// The cost of that probe is reported the way auth reports its argon2id
// calibration -- at debug level, because unlike calibration it is paid per
// connection and would otherwise be the noisiest line in the log.
//
// Mode is required rather than optional. Every caller states whether this
// client may mutate a node, because the alternative is a caller that inherits
// the answer and a --dry-run that silently does not apply to one call path.
func NewClusterClient(ctx context.Context, d Dialer, t Target, c Creds, m Mode) (*ClusterClient, error) {
	if c.Kind != CredCluster {
		return nil, fmt.Errorf(
			"talos: refusing to build a cluster client with %q credentials: it requires %q. "+
				"maintenance mode has no cluster PKI and is served by a different client type",
			c.Kind, CredCluster)
	}
	if c.TLS != nil && c.TLS.InsecureSkipVerify {
		// The cluster path is the one that carries cluster PKI, so it
		// is the one where a skipped verification is worth the most to an
		// attacker. There is no flag that turns this off.
		return nil, errors.New(
			"talos: refusing cluster credentials with InsecureSkipVerify: " +
				"server verification is never disabled on the cluster path; " +
				"an unverifiable node belongs on the maintenance path with a pinned fingerprint")
	}

	n, err := dial(ctx, d, t, c, m)
	if err != nil {
		return nil, err
	}

	cc := &ClusterClient{conn: n}
	if err := n.proveAnswering(ctx, cc.Version); err != nil {
		return nil, err
	}
	if t.VerifyMachine {
		if err := verifyMachine(ctx, cc); err != nil {
			_ = n.c.Close()
			return nil, err
		}
	}
	return cc, nil
}

// NewMaintenanceClient dials a node that has not been configured yet.
//
// The connection is made with client.WithTLSConfig, which is the verified path
// for connecting with no talosconfig and no CA: a non-nil tlsConfig
// short-circuits in machinery's client/connection.go before buildTLSConfig is
// ever consulted. That is what talosctl --insecure does, and it is why
// InsecureSkipVerify is permitted here and refused on the cluster path.
//
// The TLS configuration is still supplied by the caller, because this package
// never invents trust. What it does do is *perform* the check the caller asked
// for: when Creds carries a fingerprint, dial installs a peer verifier that
// refuses any certificate but that one. Without it this is
// the single connection in the product with no PKI behind it and no check in
// front of it -- on the path whose reason for existing is handing a machine its
// cluster's secrets.
//
// Mode applies here exactly as it does on the cluster path: maintenance mode is
// not an exemption from dry-run. ApplyConfiguration is the one thing this
// client exists for and it is the most consequential mutation in the product,
// so a dry-run that spared it would spare the call it matters most for.
func NewMaintenanceClient(ctx context.Context, d Dialer, t Target, c Creds, m Mode) (*MaintenanceClient, error) {
	if c.Kind != CredMaintenance {
		return nil, fmt.Errorf(
			"talos: refusing to build a maintenance client with %q credentials: it requires %q. "+
				"a configured node is reached with cluster PKI through a different client type",
			c.Kind, CredMaintenance)
	}

	n, err := dial(ctx, d, t, c, m)
	if err != nil {
		return nil, err
	}

	mc := &MaintenanceClient{conn: n}
	if err := n.proveAnswering(ctx, mc.Version); err != nil {
		return nil, err
	}
	return mc, nil
}

// proveAnswering is the liveness check, shared by both constructors: turn
// "constructed" into "reachable", and refuse a node running a Talos version
// outside the supported window while the probe's answer is still in hand.
//
// The range check rides on the liveness probe rather than on a second RPC: the
// probe already had to ask for the version, and a client that proved a node is
// answering and then proceeded against an API surface nobody has tested has
// spent the probe and learned only half of what it cost. It applies to the
// maintenance path too -- that path exists in order to apply a configuration,
// and applying one to an untested version is the more expensive mistake.
func (n *conn) proveAnswering(ctx context.Context, version func(context.Context) (string, error)) error {
	// The constructor is the one caller that knows this Version call is the
	// liveness check rather than a fast read, so it is the one caller that says
	// so. It also supplies the deadline itself: requireDeadline refuses a call
	// without one, and a caller who has not thought about a budget for building
	// a client should still get a client that fails in five seconds rather than
	// one that fails to build.
	probeCtx, cancel := context.WithTimeout(withProbeClass(ctx), ProbeDeadline)
	defer cancel()

	started := n.now()

	v, err := version(probeCtx)
	if err != nil {
		_ = n.c.Close()

		// Asked before the generic message is built, because it is a better
		// answer to a different question. A handshake the pin rejected reaches
		// here as an unclassifiable transport failure, and reporting that as
		// "the node could not be reached" tells the operator to check a cable
		// while somebody else is answering on the wire.
		if perr := n.pin.err(); perr != nil {
			return perr
		}
		return fmt.Errorf("talos: %s did not answer the liveness probe: %w", n.target.Machine, err)
	}

	if err := CheckSupportedVersion(v, n.mode.AllowPreRelease); err != nil {
		_ = n.c.Close()
		return fmt.Errorf("talos: refusing to build a client for %s: %w", n.target.Machine, err)
	}

	slog.Debug("talos node reachable",
		slog.String("machine", string(n.target.Machine)),
		slog.String("transport", n.dialer.Kind()),
		slog.String("version", v),
		slog.Duration("probe", n.now().Sub(started)))

	return nil
}

// Target returns the identity this client was built for. It is the only way
// above the seam to ask which node a client belongs to, and it deliberately
// answers with identity rather than with an address.
func (c *ClusterClient) Target() Target { return c.conn.target }

// Transport returns the Kind of the dialer behind this client, for logging and
// for tests that assert which transport was used.
func (c *ClusterClient) Transport() string { return c.conn.dialer.Kind() }

// COSI is the node's resource state, read-only in practice for everything
// holzkube-manager does with it.
func (c *ClusterClient) COSI() state.State { return c.conn.c.State() }

// Version returns the node's Talos version tag.
func (c *ClusterClient) Version(ctx context.Context) (string, error) {
	resp, err := c.conn.c.Version(ctx)
	if err != nil {
		return "", err
	}
	if len(resp.GetMessages()) == 0 {
		return "", fmt.Errorf("talos: %s returned an empty version response", c.conn.target.Machine)
	}
	return resp.GetMessages()[0].GetVersion().GetTag(), nil
}

// Hostname returns the node's hostname.
//
// It goes through MachineClient rather than through a wrapper on
// client.Client, because machinery provides no wrapper for this RPC.
func (c *ClusterClient) Hostname(ctx context.Context) (string, error) {
	resp, err := c.conn.c.MachineService().Hostname(ctx, &emptypb.Empty{})
	if err != nil {
		return "", err
	}
	if len(resp.GetMessages()) == 0 {
		return "", fmt.Errorf("talos: %s returned an empty hostname response", c.conn.target.Machine)
	}
	return resp.GetMessages()[0].GetHostname(), nil
}

// Service is one entry of the node's service list.
type Service struct {
	ID      string
	State   string
	Healthy bool

	// HealthUnknown distinguishes "reported unhealthy" from "has no health
	// check", which are different facts about a service and would otherwise
	// both arrive as Healthy == false.
	HealthUnknown bool
}

// ServiceList reports the node's services and their health.
func (c *ClusterClient) ServiceList(ctx context.Context) ([]Service, error) {
	resp, err := c.conn.c.ServiceList(ctx)
	if err != nil {
		return nil, err
	}

	var out []Service
	for _, msg := range resp.GetMessages() {
		for _, svc := range msg.GetServices() {
			out = append(out, Service{
				ID:            svc.GetId(),
				State:         svc.GetState(),
				Healthy:       svc.GetHealth().GetHealthy(),
				HealthUnknown: svc.GetHealth().GetUnknown(),
			})
		}
	}
	return out, nil
}

// EtcdMember is one member of the node's etcd cluster.
type EtcdMember struct {
	ID       uint64
	Hostname string
}

// EtcdMemberList reports the etcd membership as this node sees it.
func (c *ClusterClient) EtcdMemberList(ctx context.Context) ([]EtcdMember, error) {
	resp, err := c.conn.c.EtcdMemberList(ctx, &machine.EtcdMemberListRequest{})
	if err != nil {
		return nil, err
	}

	var out []EtcdMember
	for _, msg := range resp.GetMessages() {
		for _, m := range msg.GetMembers() {
			out = append(out, EtcdMember{ID: m.GetId(), Hostname: m.GetHostname()})
		}
	}
	return out, nil
}

// ApplyResult is the node's own account of what an applied configuration did.
type ApplyResult struct {
	Mode    string
	Details string
}

// ApplyConfiguration hands the node a machine configuration.
//
// It sends no mode, so the node reads the zero value of the wire, which is an
// unconditional reboot; the observer is told "reboot" for that reason.
func (c *ClusterClient) ApplyConfiguration(ctx context.Context, cfg []byte) (res ApplyResult, err error) {
	done := c.observeApply(ctx, cfg, "reboot")
	defer func() { done(err) }()

	return applyConfiguration(ctx, c.conn, cfg)
}

// Bootstrap initialises etcd on this node. It is a cluster-only operation:
// a node in maintenance mode has no etcd to bootstrap, which is why
// MaintenanceClient does not have this method and why calling it there does not
// compile.
func (c *ClusterClient) Bootstrap(ctx context.Context) error {
	return c.conn.c.Bootstrap(ctx, &machine.BootstrapRequest{})
}

// BootstrapFromSnapshot bootstraps a node onto an etcd snapshot that
// EtcdRecover has already uploaded to it.
//
// It is a separate method and not a flag on Bootstrap, because the two are
// different operations that happen to share an RPC. Bootstrap starts a new,
// empty cluster and refuses on a node that is already in one. This one
// restarts an existing cluster's etcd from a database somebody took earlier. The
// node accepts it only while its etcd data directory is empty (HasEtcdData). A boolean parameter would let a caller reach the second
// by mistyping the first.
//
// skipHashCheck turns off the snapshot's own integrity check. Talos wants it
// for a snapshot taken by copying etcd's data directory off a node rather than
// through the etcd API, because such a copy has no hash to check -- which is
// precisely the snapshot you are left with on a cluster that had lost quorum
// (see SnapshotNotice). Passing it for an API-taken snapshot skips the one
// check that would have caught a truncated upload.
func (c *ClusterClient) BootstrapFromSnapshot(ctx context.Context, skipHashCheck bool) error {
	return c.conn.c.Bootstrap(ctx, &machine.BootstrapRequest{
		RecoverEtcd:          true,
		RecoverSkipHashCheck: skipHashCheck,
	})
}

// etcdDataPath is where a control-plane node keeps etcd's data.
const etcdDataPath = "/var/lib/etcd"

// etcdDataCheckTimeout bounds the listing below; List itself carries no total
// deadline.
const etcdDataCheckTimeout = 30 * time.Second

// HasEtcdData reports whether the node's etcd data directory holds anything.
//
// A node recovers from a snapshot only into an empty one: Talos refuses the
// bootstrap with AlreadyExists otherwise, and replaces nothing. A directory
// that is not there is empty. Every other failure is returned, because "could
// not look" must not read as "empty".
func (c *ClusterClient) HasEtcdData(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, etcdDataCheckTimeout)
	defer cancel()

	absent := func(msg string) bool { return strings.Contains(msg, "no such file or directory") }

	stream, err := c.conn.c.MachineService().List(ctx, &machine.ListRequest{Root: etcdDataPath})
	if err != nil {
		return false, err
	}
	found := false
	for {
		fi, err := stream.Recv()
		switch {
		case errors.Is(err, io.EOF):
			return found, nil
		case err != nil && absent(err.Error()):
			return false, nil
		case err != nil:
			return false, err
		case fi.GetError() != "":
			return false, fmt.Errorf("talos: listing %s: %s", etcdDataPath, fi.GetError())
		}
		// The walk reports the directory itself first, as ".".
		if fi.GetRelativeName() != "." {
			found = true
		}
	}
}

// Reboot restarts the node. Cluster-only, for the same reason as Bootstrap.
func (c *ClusterClient) Reboot(ctx context.Context) error {
	// Reboot rather than RebootWithResponse, deliberately: talossim's
	// TestMethodCoverage resolves a call site by the method's name, and
	// RebootWithResponse resolves to no RPC in either service descriptor -- so
	// the guard would log it as "nothing for the simulator to implement" and
	// stop covering the one Reboot call the product makes. The response carries
	// nothing this caller reads.
	return c.conn.c.Reboot(ctx)
}

// Uptime reports how long the node has been running.
//
// It is the read that makes a reboot resumable: a node whose uptime is shorter
// than the age of the request has booted since the request was made, and that
// is the difference between resuming a reboot and rebooting a second time.
func (c *ClusterClient) Uptime(ctx context.Context) (time.Duration, error) {
	resp, err := c.conn.c.MachineService().SystemStat(ctx, &emptypb.Empty{})
	if err != nil {
		return 0, err
	}
	if len(resp.GetMessages()) == 0 {
		return 0, fmt.Errorf("talos: %s returned an empty system stat response", c.conn.target.Machine)
	}

	boot := resp.GetMessages()[0].GetBootTime()
	if boot == 0 {
		return 0, fmt.Errorf("talos: %s reports no boot time", c.conn.target.Machine)
	}
	// BootTime is seconds since the epoch, so the uptime is the difference.
	// Deriving it here rather than handing the caller a timestamp keeps the
	// one question this is asked -- "has it rebooted since?" -- a subtraction
	// the caller does not have to get right.
	return time.Since(time.Unix(int64(boot), 0)), nil //nolint:gosec // a boot time cannot overflow int64
}

// Shutdown powers a node off.
//
// It is separate from Reboot rather than a flag on it, because the two are
// different decisions with different consequences: a rebooted node comes back
// by itself, and a node that was shut down needs somebody to walk to it. A
// boolean would make the difference a parameter somebody can get wrong.
func (c *ClusterClient) Shutdown(ctx context.Context) error {
	_, err := c.conn.c.MachineService().Shutdown(ctx, &machine.ShutdownRequest{})
	return err
}

// ShutdownForced powers a node off without Talos's own cordon and drain.
//
// A method of its own rather than a flag on Shutdown, for the reason Shutdown
// is not a flag on Reboot: which of the two a call site makes should be
// readable at the call site. Talos's graceful shutdown cordons and drains the
// node through the Kubernetes API first, and there are two callers for whom
// that is wrong: a force-stop, which by definition does not wait for anybody,
// and the last control-plane nodes of a whole-cluster stop, whose API server is
// already gone once etcd has lost its quorum -- a graceful shutdown there waits
// on a cordon that can never succeed. Everything else about the shutdown is the
// same: services are stopped in order and the disks are unmounted.
func (c *ClusterClient) ShutdownForced(ctx context.Context) error {
	_, err := c.conn.c.MachineService().Shutdown(ctx, &machine.ShutdownRequest{Force: true})
	return err
}

// RebootForced restarts a node in Talos's FORCE mode: no cordon, no drain, and
// no graceful handover of the node's workloads first.
//
// It is what a force-restart means, and it is separate from Reboot for the
// reason ShutdownForced is separate from Shutdown. The same call name as
// Reboot, deliberately -- TestMethodCoverage resolves call sites by the
// machinery method's name, and a mode is an argument rather than a second RPC.
func (c *ClusterClient) RebootForced(ctx context.Context) error {
	return c.conn.c.Reboot(ctx, client.WithRebootMode(machine.RebootRequest_FORCE))
}

// ResetOptions is what a reset actually does, spelled out.
//
// Every field is required at the call site -- there is no zero value that
// means "the usual" -- and that is the point. `talosctl reset` defaults to
// wiping everything and not rebooting, which is the most destructive
// combination there is, and a Go zero value would reproduce exactly that
// default for a caller who forgot a field.
type ResetOptions struct {
	// Mode is which devices are wiped: "all", "system-disk" or "user-disks".
	Mode string

	// Graceful makes the node leave etcd first, with the etcd health checks
	// that implies. Ungraceful on a control-plane node of a three-node cluster
	// is how quorum is lost.
	Graceful bool

	// Reboot makes the node come back up after wiping. Without it the node
	// halts and somebody has to power it on.
	Reboot bool

	// UserDisksToWipe names specific block devices, and applies only to the
	// user-disks mode. A name is the disk as the node lists it ("sdb") or its
	// device path ("/dev/sdb").
	UserDisksToWipe []string

	// UserDiskIDs is, per name in UserDisksToWipe, the identity
	// (model.DiskIdentity) that disk had when the operator chose it. The disk
	// the name stands for now must have exactly that one; no entry means the
	// disk had none, and then it must still have none.
	UserDiskIDs map[string]string
}

// ResetWipeModes is the vocabulary, in the order a screen should offer it:
// least destructive first.
//
// That order is not cosmetic either. A list that puts "all" first is a list
// whose first option wipes the machine.
func ResetWipeModes() []string { return []string{"user-disks", "system-disk", "all"} }

// Reset wipes a node.
//
// It is the most destructive thing this product does, and the one call whose
// options this package refuses to default.
func (c *ClusterClient) Reset(ctx context.Context, opts ResetOptions) error {
	mode, ok := wipeMode(opts.Mode)
	if !ok {
		return fmt.Errorf("talos: %q is not a wipe mode; one of %v", opts.Mode, ResetWipeModes())
	}

	disks, err := c.devicePaths(ctx, opts.UserDisksToWipe, opts.UserDiskIDs)
	if err != nil {
		return err
	}

	_, err = c.conn.c.MachineService().Reset(ctx, &machine.ResetRequest{
		Graceful:        opts.Graceful,
		Reboot:          opts.Reboot,
		Mode:            mode,
		UserDisksToWipe: disks,
	})
	return err
}

// devicePaths turns disk names into the device paths a node's reset matches its
// list against, by asking the node which disks it has now.
//
// Each name stands for one disk, matched whole against that disk's resource id
// or device path. A name the node has no disk for refuses the list: nothing is
// sent, rather than the part of the list that did match.
//
// ids holds the identity each named disk had when it was chosen. A name is only
// a slot: after a reboot sdb can be a different disk, so a disk whose identity
// is not the chosen one refuses the list as well.
func (c *ClusterClient) devicePaths(ctx context.Context, names []string, ids map[string]string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}

	known := map[string]string{}
	identity := map[string]string{}
	err := eachResource(ctx, c.COSI(), block.NamespaceName, block.DiskType, func(d *block.Disk) {
		if path := d.TypedSpec().DevPath; path != "" {
			known[d.Metadata().ID()] = path
			known[path] = path
			identity[path] = model.DiskIdentity(d.TypedSpec().WWID, d.TypedSpec().Serial)
		}
	})
	if err != nil {
		return nil, fmt.Errorf("talos: read the disks before wiping any: %w", err)
	}

	paths := make([]string, 0, len(names))
	for _, name := range names {
		path, ok := known[name]
		if !ok {
			return nil, fmt.Errorf("talos: the node has no disk %q; nothing was wiped", name)
		}
		if identity[path] != ids[name] {
			return nil, fmt.Errorf("talos: %q is not the disk that was chosen: its serial number or WWID "+
				"differs, as after a reboot that reordered the disks; nothing was wiped. "+
				"Refresh the machine and choose again", name)
		}
		if !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

func wipeMode(name string) (machine.ResetRequest_WipeMode, bool) {
	switch name {
	case "all":
		return machine.ResetRequest_ALL, true
	case "system-disk":
		return machine.ResetRequest_SYSTEM_DISK, true
	case "user-disks":
		return machine.ResetRequest_USER_DISKS, true
	default:
		return 0, false
	}
}

// Probe is the liveness check: the same Version RPC under the probe class
// budget rather than the fast read one.
//
// It exists as its own method because "is this node answering" and "what
// version is this node" are different questions with different tolerances for
// waiting, and a caller checking liveness across an inventory should not spend
// ten seconds per unreachable node to find out.
func (c *ClusterClient) Probe(ctx context.Context) (string, error) {
	probeCtx, cancel := context.WithTimeout(withProbeClass(ctx), ProbeDeadline)
	defer cancel()

	return c.Version(probeCtx)
}

// LogStream is a running log stream from one node.
//
// It is holzkube-manager's own shape rather than machinery's generated client, for the
// seam's reason: the machinery client is the implementation of this package,
// not a type that travels above it.
type LogStream struct {
	// Exactly one of the two is set. They are separate fields rather than one
	// interface because the two generated clients have no common named type
	// and inventing one here would be inventing a machinery abstraction inside
	// the package whose job is to contain machinery.
	s     machine.MachineService_LogsClient
	dmesg machine.MachineService_DmesgClient

	// cancel releases the stream and everything derived beneath it.
	//
	// The deadline context the stream interceptor derives is cancelled from
	// RecvMsg alone, on io.EOF or on an error. A caller that opens a stream and
	// stops reading -- which is the ordinary shape of "the operator closed the
	// log panel" -- reaches neither branch, so without this nothing is freed
	// until the whole ClusterClient is closed. go vet's lostcancel does not see
	// it either, because the interceptor's cancel lives in a struct field.
	cancel context.CancelFunc
}

// Logs opens a follow stream of one service's log output.
//
// The stream carries no total deadline. It is bounded by
// StreamFirstByteDeadline and StreamIdleTimeout instead, applied on the call
// path, because a stream that is still delivering data has not failed and a
// total deadline would kill it for succeeding.
//
// The caller must Close the returned stream. Reading it to io.EOF is not
// enough on its own to be worth relying on and stopping early frees nothing:
// the context and the gRPC stream are released by Close and, absent an error,
// by nothing else.
func (c *ClusterClient) Logs(ctx context.Context, service string) (*LogStream, error) {
	// The stream's own cancellation, derived from the caller's. Cancelling it
	// cancels the deadline context the interceptor derives below it, which is
	// what Close has to reach and cannot reach directly: the generated client
	// hands back an interface that does not expose the grpc.ClientStream
	// carrying it.
	streamCtx, cancel := context.WithCancel(ctx)

	s, err := c.conn.c.Logs(streamCtx, "system", common.ContainerDriver_CONTAINERD, service, true, -1)
	if err != nil {
		cancel()
		return nil, err
	}
	return &LogStream{s: s, cancel: cancel}, nil
}

// Dmesg streams the node's kernel ring buffer from its oldest line: the whole
// boot is in it, and that is what somebody opening it during an incident, or
// collecting a support bundle afterwards, is after. With follow the stream then
// stays open for new lines; without it, it ends where the buffer ends.
//
// The request's tail flag is never set. On a node it does not mean "the last
// lines" but "only what is written from now on".
//
// It returns the same LogStream type as Logs, and that is not laziness: both
// are a stream of length-delimited chunks with the same deadline class and the
// same release obligation, and two types with identical method sets would be
// two places to fix the cancellation bug this one already has fixed. What
// differs is the RPC, and that difference is here.
func (c *ClusterClient) Dmesg(ctx context.Context, follow bool) (*LogStream, error) {
	streamCtx, cancel := context.WithCancel(ctx)

	s, err := c.conn.c.Dmesg(streamCtx, follow, false)
	if err != nil {
		cancel()
		return nil, err
	}
	return &LogStream{dmesg: s, cancel: cancel}, nil
}

// Recv returns the next chunk of log output. It returns io.EOF at the end of a
// bounded stream, which is not a failure.
func (l *LogStream) Recv() ([]byte, error) {
	if l.dmesg != nil {
		data, err := l.dmesg.Recv()
		if err != nil {
			return nil, err
		}
		return data.GetBytes(), nil
	}

	data, err := l.s.Recv()
	if err != nil {
		return nil, err
	}
	return data.GetBytes(), nil
}

// Close releases the stream. A caller that stops reading before the end must
// call it, and calling it twice is harmless.
//
// It returns an error rather than nothing so that the shape is io.Closer's and
// a later transport that has something to report on teardown does not change
// the signature every caller is written against. Today it is always nil:
// cancelling the context is the whole of the release.
func (l *LogStream) Close() error {
	l.cancel()
	return nil
}

// Close releases the connection.
func (c *ClusterClient) Close() error { return c.conn.close() }

// Version returns the node's Talos version tag.
func (m *MaintenanceClient) Version(ctx context.Context) (string, error) {
	resp, err := m.conn.c.Version(ctx)
	if err != nil {
		return "", err
	}
	if len(resp.GetMessages()) == 0 {
		return "", fmt.Errorf("talos: %s returned an empty version response", m.conn.target.Machine)
	}
	return resp.GetMessages()[0].GetVersion().GetTag(), nil
}

// Disk is one block device the node reported.
//
// It is holzkube-manager's own shape rather than machinery's: the seam's rule is that
// the machinery client is the implementation of this package and not a type
// that travels above it, and an installer picking a disk needs five fields
// rather than fourteen.
type Disk struct {
	Device string
	Model  string
	Serial string
	Size   uint64
	Type   string

	// System reports the disk Talos is or would be installed on.
	System bool
}

// Disks reports the node's block devices, which is what an installer picks
// from.
func (m *MaintenanceClient) Disks(ctx context.Context) ([]Disk, error) {
	resp, err := m.conn.c.Disks(ctx)
	if err != nil {
		return nil, err
	}

	var out []Disk
	for _, msg := range resp.GetMessages() {
		for _, d := range msg.GetDisks() {
			out = append(out, Disk{
				Device: d.GetDeviceName(),
				Model:  d.GetModel(),
				Serial: d.GetSerial(),
				Size:   d.GetSize(),
				Type:   d.GetType().String(),
				System: d.GetSystemDisk(),
			})
		}
	}
	return out, nil
}

// ApplyConfigurationWithMode hands a configured node a new configuration in a
// named mode.
//
// The mode is a string rather than a typed constant here because the
// vocabulary belongs to the config domain, which is where the decision about
// which mode a change needs is made -- this package's job is to carry it to
// the node, and a second enumeration of the same four names would be a second
// place for them to drift.
//
// An unknown mode is refused here rather than sent, because Talos's own
// default for an unrecognised value is `auto`, which usually means a reboot:
// a typo would reboot a node.
//
// The observer, if there is one, is told after the mode is checked, so a mode
// that is refused is never reported as a configuration that was sent, and before
// the RPC, and hears the result whichever way the method returns.
func (c *ClusterClient) ApplyConfigurationWithMode(ctx context.Context, cfg []byte, mode string) (res ApplyResult, err error) {
	m, ok := applyMode(mode)
	if !ok {
		return ApplyResult{}, fmt.Errorf("talos: %q is not an apply mode", mode)
	}

	done := c.observeApply(ctx, cfg, mode)
	defer func() { done(err) }()

	resp, err := c.conn.c.ApplyConfiguration(ctx, &machine.ApplyConfigurationRequest{
		Data: cfg,
		Mode: m,
	})
	if err != nil {
		return ApplyResult{}, err
	}
	if len(resp.GetMessages()) == 0 {
		return ApplyResult{}, fmt.Errorf("talos: %s returned an empty apply response", c.conn.target.Machine)
	}

	msg := resp.GetMessages()[0]
	return ApplyResult{Mode: msg.GetMode().String(), Details: msg.GetModeDetails()}, nil
}

func applyMode(name string) (machine.ApplyConfigurationRequest_Mode, bool) {
	switch name {
	case "no-reboot":
		return machine.ApplyConfigurationRequest_NO_REBOOT, true
	case "reboot":
		// Deprecated upstream in favour of AUTO or NO_REBOOT, and kept anyway,
		// because this is a translation table and not a default. The operator
		// asked for an unconditional reboot; AUTO means "reboot only if the
		// change needs one", which is a different operation. Mapping one onto
		// the other would quietly answer a question nobody asked.
		//
		// What upstream is actually deprecating is the *zero value*: REBOOT is
		// enum 0, so a client that sends no mode at all gets an unconditional
		// reboot. Every mode this table produces is explicit, so that hazard
		// does not exist here.
		//nolint:staticcheck // SA1019: see above -- an explicit reboot is not AUTO
		return machine.ApplyConfigurationRequest_REBOOT, true
	case "staged":
		return machine.ApplyConfigurationRequest_STAGED, true
	case "try":
		return machine.ApplyConfigurationRequest_TRY, true
	case "auto":
		return machine.ApplyConfigurationRequest_AUTO, true
	default:
		return 0, false
	}
}

// ApplyConfiguration hands an unconfigured node its machine configuration. It
// is the one thing maintenance mode exists for.
func (m *MaintenanceClient) ApplyConfiguration(ctx context.Context, cfg []byte) (ApplyResult, error) {
	return applyConfiguration(ctx, m.conn, cfg)
}

// COSI is the node's resource state. Maintenance mode serves reads of it, which
// is how a node can be inspected before it has been configured.
func (m *MaintenanceClient) COSI() state.State { return m.conn.c.State() }

// Close releases the connection.
func (m *MaintenanceClient) Close() error { return m.conn.close() }

// applyConfiguration is shared by both client types, because the call is
// identical and the difference between the two types is which methods exist
// rather than how the shared ones behave.
func applyConfiguration(ctx context.Context, n *conn, cfg []byte) (ApplyResult, error) {
	resp, err := n.c.ApplyConfiguration(ctx, &machine.ApplyConfigurationRequest{Data: cfg})
	if err != nil {
		return ApplyResult{}, err
	}
	if len(resp.GetMessages()) == 0 {
		return ApplyResult{}, fmt.Errorf("talos: %s returned an empty apply response", n.target.Machine)
	}

	msg := resp.GetMessages()[0]
	return ApplyResult{Mode: msg.GetMode().String(), Details: msg.GetModeDetails()}, nil
}

func (n *conn) close() error {
	if err := n.c.Close(); err != nil {
		return fmt.Errorf("talos: close %s: %w", n.target.Machine, err)
	}
	return nil
}

// Kubeconfig returns the cluster's admin kubeconfig, rendered by the node.
//
// It is the answer to the one question this product could not answer for an
// operator who had adopted a cluster through it: how do I run kubectl. The
// alternative was talosctl, which is the tool this is meant to replace.
//
// The node renders it from the machine configuration it already holds, and
// machinery unpacks the gzipped tar the RPC streams. What comes back is the
// kubeconfig bytes and nothing else.
//
// It is admin credentials for the cluster, valid for as long as the cluster's
// Kubernetes CA says. Everything that handles the return value handles that.
func (c *ClusterClient) Kubeconfig(ctx context.Context) ([]byte, error) {
	return c.conn.c.Kubeconfig(ctx)
}
