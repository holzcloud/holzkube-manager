// SPDX-FileCopyrightText: 2026 holzcloud.ch
// SPDX-License-Identifier: AGPL-3.0-only

package talossim

// The connection- and timing-shaped scenarios.
//
// What these five have in common is that the fault is not in what an RPC says
// but in whether, when and over what connection it says anything. That is also
// why none of them can be asserted through an error return alone:
// client.EventsWatch turns io.EOF, Canceled and DeadlineExceeded into a nil
// error, so a caller checking err reads a silent node and a flapping listener
// as clean success. Each scenario here therefore exposes a sim-side
// observation -- a transition counter, an address history, a blocked-send
// record -- and the tests assert on those and on timing bounds.

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

// silence is one injection of go_silent.
//
// stop is closed by the injection's clear, so a handler parked in goSilent
// wakes as soon as the scenario is removed rather than serving out a duration
// nobody is waiting for any more.
type silence struct {
	stop chan struct{}
}

// startGoSilent arms the silence.
//
// The listener stays open and the TLS handshake still completes: a refused
// connection and a silent one produce different client behaviour, and the
// scenario is the second. Only the response is withheld.
func (s *Server) startGoSilent(_ Scenario) (func(), error) {
	sil := &silence{stop: make(chan struct{})}

	s.mu.Lock()
	previous := s.silence
	s.silence = sil
	s.mu.Unlock()

	return func() {
		close(sil.stop)

		s.mu.Lock()
		if s.silence == sil {
			s.silence = previous
		}
		s.mu.Unlock()
	}, nil
}

// goSilent parks a call until the silence ends.
//
// It waits on four things, and three of them are escapes rather than the
// nominal path. The caller's context is what the scenario is really about: the
// property under test is that the client's own deadline fires, at its own
// class, long before the node's 90 s of silence elapses. The server's done
// channel is what prevents that -- without it Close would block forever
// behind a parked handler and one injected scenario would hang the whole test
// binary. The injection's stop channel releases the call when the scenario is
// cleared.
func (s *Server) goSilent(ctx context.Context, sc Scenario) error {
	s.mu.Lock()
	sil := s.silence
	s.mu.Unlock()

	var stop <-chan struct{}
	if sil != nil {
		stop = sil.stop
	}

	timer := time.NewTimer(sc.Duration)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		// The client gave up first, which is the outcome this scenario exists
		// to produce. Reporting it as a status rather than as ctx.Err() keeps
		// the wire shape identical to a real deadline.
		return status.FromContextError(ctx.Err()).Err()
	case <-s.done:
		return status.Error(codes.Unavailable, "talossim: node is shutting down")
	case <-stop:
		return nil
	case <-timer.C:
		// The silence elapsed before the caller's deadline did. On a real node
		// the call would then be answered; here the handler runs as usual.
		return nil
	}
}

// startFlapConnection closes and reopens the listener on a cycle.
//
// The port is held explicitly -- the listener comes back on the address the
// node already had, not on a fresh :0 -- because a flap that moved the node is
// ip_changes_on_reboot, which is a different scenario with a different expected
// client behaviour. Re-listening on the same address is what makes the
// distinction real rather than nominal.
//
// This is the one scenario that owns a goroutine, and the exception is
// deliberate: closing and reopening on a cycle is the fault itself rather than
// a way of expiring it. The goroutine is owned by the injection and is stopped
// by both the returned restore and by Close, which is why Server.sg exists --
// a flapper that outlived Close could re-listen after the gRPC server was
// stopped and leak the listener.
func (s *Server) startFlapConnection(sc Scenario) (func(), error) {
	stop := make(chan struct{})
	finished := make(chan struct{})

	s.sg.Add(1)
	go func() {
		defer s.sg.Done()
		defer close(finished)

		for {
			if !s.waitCycle(sc.Cycle, stop) {
				return
			}
			s.closeListener()

			if !s.waitCycle(sc.Cycle, stop) {
				return
			}
			if err := s.openListener(s.Addr()); err != nil {
				// The address could not be taken back. Continuing would leave
				// the node permanently down while still reporting a flap, so
				// the flapper stops and the node stays closed; the restore
				// below reopens it.
				return
			}
		}
	}()

	return func() {
		close(stop)
		<-finished
		s.ensureListening()
	}, nil
}

// waitCycle sleeps for one cycle and reports whether the flapper should keep
// going.
func (s *Server) waitCycle(cycle time.Duration, stop <-chan struct{}) bool {
	timer := time.NewTimer(cycle)
	defer timer.Stop()

	select {
	case <-stop:
		return false
	case <-s.done:
		return false
	case <-timer.C:
		return true
	}
}

// startSlowLogConsumer makes the log emitter produce without bound.
//
// The emitter already blocks rather than buffers -- that is unconditional, and
// it is what keeps a stalled consumer from growing memory. What this scenario
// adds is that the sequence never ends, so a consumer that stops reading is
// stalling a producer that would otherwise have finished and closed the stream.
// Without it the scenario would be indistinguishable from the baseline, since a
// bounded stream against a stalled consumer also blocks -- for a while.
func (s *Server) startSlowLogConsumer(_ Scenario) (func(), error) {
	s.streams.setUnbounded(true)

	return func() { s.streams.setUnbounded(false) }, nil
}

// startVersionOutOfSupportedRange makes the node report an unsupported version.
//
// It is a state mutation rather than a handler special case, because Version
// already answers from live node state: an upgrade changes that answer, and a
// scenario that bypassed the state would be testing a code path the product
// never takes.
func (s *Server) startVersionOutOfSupportedRange(sc Scenario) (func(), error) {
	previous := s.node.snapshot().Version
	s.node.setVersion(sc.Version)

	return func() { s.node.setVersion(previous) }, nil
}

// rebind moves the node to a fresh loopback address and leaves the old one
// refusing connections.
//
// The connections established on the old address are severed with it. A machine
// that is rebooting has gone away, and a client holding a connection that kept
// working across the reboot would never observe the address change at all --
// the scenario would be inert against exactly the caller it exists to test.
//
// The order is the load-bearing part, and it is the reverse of the obvious one.
// The new listener is opened first and the old one severed afterwards, because
// severing is the event the client sees: the instant the connection dies the
// caller is released with a transport failure and goes looking at Addr(). Doing
// it the other way round left a window between the sever and the re-listen in
// which the node's published address was still the one it was about to leave,
// and a caller that got there first read the old port and concluded the rebind
// had not happened. That window was the whole of a contract-suite failure of
// roughly one full-suite run in eight; with a 50 ms sleep dropped into it, it
// failed five runs in five.
//
// Opening first also settles the port. A fresh :0 bind taken while the old
// listener is still held cannot be given the old port, so "the node came back
// somewhere else" is now a property of the code rather than of the kernel's
// mood about recycling a port it was handed back a microsecond ago.
//
// The two listeners overlap for as long as it takes to sever, which is not a
// relaxation: the only connection on the old address is the one carrying the
// Reboot call, and it is severed before that call returns. A machine handing
// back a DHCP lease overlaps in the same direction on real hardware.
//
// The cost that remains is that the Reboot RPC's own reply may not reach the
// caller: the node disappears while the reply is in flight. That makes the
// simulator harder to satisfy than hardware rather than easier, which is the
// permitted direction (docs/talossim.md rule 2), and it is why the contract
// suite's assertion accepts either a delivered reply or a transport failure
// for the Reboot call itself while insisting on the rebind having happened.
//
// The old address refuses rather than times out, which is the client-observable
// difference between a released port and a black hole -- and only the refusing
// one models a machine that gave its address back.
//
// "Severed" has to mean severed at an instant rather than over an interval, and
// that took a second fix. Closing a listening socket stops the kernel
// completing new handshakes and says nothing about one it completed a
// microsecond earlier: that connection sits in the accept queue, the serve loop
// takes it, and the node answers at an address it has given up. A gRPC client
// whose connection has just died redials immediately, which puts it exactly
// there. The symptom was this scenario's own contract assertion failing --
// "the client at the abandoned address answered" -- about one full-suite run in
// three under -race, never reproducibly on its own. trackingListener carries a
// severed flag for it; see closeConns.
func (s *Server) rebind() error {
	s.lmu.Lock()
	old := s.tcp
	s.lmu.Unlock()

	if err := s.openListener("127.0.0.1:0"); err != nil {
		// The node is still on its old address and still serving, which is the
		// safe direction: a rebind that failed halfway would otherwise leave a
		// node that had gone away and never come back.
		return err
	}

	// The old address goes a moment later rather than now. A real
	// node answers the Reboot before it goes away; severing here, while the
	// handler that called this has not yet returned, cut the reply off for a
	// client on a socket, which made the simulator stricter than hardware for
	// the one RPC this scenario is about. The new address is already the
	// node's, so Addr() moves at once; only the old one lingers, for as long as
	// it takes the reply to leave. Close does not wait out the grace: done
	// ends it, and the old address is severed on the way out.
	//
	// Lingering is not answering, though. From this moment the address is
	// abandoned: a call that arrives on it is refused as a node that has gone
	// would refuse it (see refuseAbandoned), and only the reply already being
	// written goes out. Otherwise a caller asking again within the grace would
	// get an answer from an address the node has given up, which is exactly
	// what the contract for this scenario rules out.
	oldAddr := old.Addr().String()
	gone := &abandonedAddr{l: old}
	s.lmu.Lock()
	if s.abandoned == nil {
		s.abandoned = map[string]*abandonedAddr{}
	}
	s.abandoned[oldAddr] = gone
	s.lmu.Unlock()

	s.sg.Add(1)
	go func() {
		defer s.sg.Done()
		select {
		case <-time.After(rebindGrace):
		case <-s.done:
		}
		s.severAbandoned(oldAddr, gone)
	}()

	return nil
}

// rebindGrace is how long the address a rebooting node leaves keeps serving
// after the new one is up: long enough for the Reboot reply to be written, and
// short against anything a caller waits for.
const rebindGrace = 200 * time.Millisecond

// closeListener stops the node accepting, and severs the connections already
// open on it.
//
// Severing is what makes flap_connection a fault at all: a client that had
// already dialled would otherwise keep using its established connection and
// never observe the flap, which would make the scenario inert against exactly
// the caller it exists to test.
func (s *Server) closeListener() {
	s.lmu.Lock()
	l := s.tcp
	s.tcp = nil
	s.lmu.Unlock()

	s.severListener(l)
}

// severListener stops l accepting and severs the connections it accepted.
//
// It is split out of closeListener because rebind sheds a listener that is no
// longer the node's: by the time the old address is severed the new one is
// already installed and serving, and clearing s.tcp there would take the node
// straight back off the wire it had just been put on.
func (s *Server) severListener(l net.Listener) {
	if l == nil {
		return
	}

	s.lmu.Lock()
	s.transitions++
	s.lmu.Unlock()

	// Errors are dropped on purpose: Close on a listener the gRPC server has
	// already stopped returns net.ErrClosed, and there is nothing a scenario
	// could do about it.
	if tl, ok := l.(*trackingListener); ok {
		tl.closeConns()
	}
	_ = l.Close()
}

// openListener puts the node back on the wire at addr.
func (s *Server) openListener(addr string) error {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()

	if closed {
		return fmt.Errorf("talossim: cannot listen on %s: the node is closed", addr)
	}

	raw, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("talossim: re-listen on %s: %w", addr, err)
	}
	l := newTrackingListener(raw)

	s.lmu.Lock()
	s.tcp = l
	s.transitions++
	if got := l.Addr().String(); got != s.tcpAddr {
		s.tcpAddr = got
		s.addrHistory = append(s.addrHistory, got)
	}
	s.lmu.Unlock()

	s.serve(l)
	return nil
}

// ensureListening reopens the listener if a scenario left it closed.
func (s *Server) ensureListening() {
	s.lmu.Lock()
	open := s.tcp != nil
	addr := s.tcpAddr
	s.lmu.Unlock()

	if open {
		return
	}
	_ = s.openListener(addr)
}

// trackingListener remembers the connections it accepted so that a scenario
// can sever them.
//
// net.Listener.Close only stops new accepts, and a flap that a
// already-connected client cannot observe is not a flap.
type trackingListener struct {
	net.Listener

	mu    sync.Mutex
	conns map[net.Conn]struct{}

	// severed marks a listener whose address the node has given up. Accept
	// refuses from here on, which is what makes the sever a point in time
	// rather than an interval.
	severed bool
}

func newTrackingListener(l net.Listener) *trackingListener {
	return &trackingListener{Listener: l, conns: make(map[net.Conn]struct{})}
}

func (t *trackingListener) Accept() (net.Conn, error) {
	c, err := t.Listener.Accept()
	if err != nil {
		return nil, err
	}

	tc := &trackedConn{Conn: c, owner: t}

	t.mu.Lock()
	if t.severed {
		// The window this closes is not theoretical: with 50 ms dropped
		// between the sever and the Close below, ip_changes_on_reboot failed
		// five runs in five, and without it the whole suite under -race failed
		// about one run in three -- on CI as well as locally.
		//
		// A connection the kernel completed while this listener was being
		// severed is a connection to an address the node has given up. Serving
		// it makes the simulator do something a machine cannot: answer at an
		// address it no longer holds. That is the exact failure
		// ip_changes_on_reboot exists to rule out, produced by the simulator
		// rather than caught by it.
		t.mu.Unlock()
		_ = c.Close()
		return nil, net.ErrClosed
	}
	t.conns[c] = struct{}{}
	t.mu.Unlock()

	return tc, nil
}

// closeConns severs every connection accepted on this listener, and stops it
// accepting any more.
//
// The two halves are one operation on purpose. Closing the listener stops the
// kernel completing new handshakes but does nothing about one it completed a
// microsecond earlier, and that connection is then accepted by the serve loop
// and served -- on an address the node has abandoned. The flag is what makes
// the sever atomic from the client's point of view.
func (t *trackingListener) closeConns() {
	t.mu.Lock()
	t.severed = true
	conns := make([]net.Conn, 0, len(t.conns))
	for c := range t.conns {
		conns = append(conns, c)
	}
	t.conns = make(map[net.Conn]struct{})
	t.mu.Unlock()

	for _, c := range conns {
		_ = c.Close()
	}
}

func (t *trackingListener) forget(c net.Conn) {
	t.mu.Lock()
	delete(t.conns, c)
	t.mu.Unlock()
}

// trackedConn removes itself from its listener when it closes, so a long-lived
// node does not accumulate a set of dead connections.
type trackedConn struct {
	net.Conn

	owner *trackingListener
}

func (c *trackedConn) Close() error {
	c.owner.forget(c.Conn)

	return c.Conn.Close()
}

// abandonedAddr is an address the node left at a reboot, severed once --
// either when its grace runs out or at the first call that arrives on it.
type abandonedAddr struct {
	l    net.Listener
	once sync.Once
}

// severAbandoned severs the address and forgets it, so a later listener that
// happens to be given the same port is not refused for its predecessor.
func (s *Server) severAbandoned(addr string, a *abandonedAddr) {
	a.once.Do(func() { s.severListener(a.l) })
	s.lmu.Lock()
	if s.abandoned[addr] == a {
		delete(s.abandoned, addr)
	}
	s.lmu.Unlock()
}

// refuseAbandoned answers a call that arrived on an address the node has
// given up the way a node that has gone answers it: not at all. The address
// is severed there and then, so the caller sees its connection drop -- a
// transport failure -- rather than an error the node sent, which would read as
// a node that is still there and said no. See rebind.
func (s *Server) refuseAbandoned(ctx context.Context) error {
	p, ok := peer.FromContext(ctx)
	if !ok || p.LocalAddr == nil {
		return nil
	}
	addr := p.LocalAddr.String()
	s.lmu.Lock()
	gone := s.abandoned[addr]
	s.lmu.Unlock()
	if gone == nil {
		return nil
	}
	s.severAbandoned(addr, gone)
	return status.Error(codes.Unavailable, "talossim: this node has left the address the call arrived on")
}
