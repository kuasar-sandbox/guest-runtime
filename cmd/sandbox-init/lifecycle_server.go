package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	wire "github.com/kuasar-sandbox/guest-runtime/internal/lifecyclewire"
)

// A fresh participant is allocated behind each authorized child's pre-exec
// gate. A round keeps the object even if the child exits and its PID is reused.
type hookParticipant struct {
	pid        int
	role       string
	subscribed bool
	peer       *net.UnixConn
}

type hookMember struct {
	actor      *hookParticipant
	dispatched bool
	prepared   bool
	released   bool
	issued     string
	peer       *net.UnixConn
	rejection  error
}

type hookRound struct {
	id      string
	ending  string
	failure error
	failed  chan struct{}
	members map[*hookParticipant]*hookMember
}

type hookServer struct {
	enrollment  sync.Mutex    // serialize final handshake publication against roster capture
	pids        *sync.RWMutex // supervisor's Wait4 and retirement lock
	listener    *net.UnixListener
	mu          sync.Mutex
	actors      map[int]*hookParticipant
	connections map[*net.UnixConn]struct{}
	pending     int
	closed      bool
	changed     chan struct{}
	next        uint64
	round       *hookRound
}

func listenHooks(name string, pids *sync.RWMutex) (*hookServer, error) {
	lc := net.ListenConfig{Control: hookPassCred}
	l, err := lc.Listen(context.Background(), "unixpacket", name)
	if err != nil {
		return nil, fmt.Errorf("listen lifecycle hook: %w", err)
	}
	s := &hookServer{
		pids: pids, listener: l.(*net.UnixListener), actors: make(map[int]*hookParticipant),
		connections: make(map[*net.UnixConn]struct{}), changed: make(chan struct{}),
	}
	go s.accept()
	return s, nil
}

func (s *hookServer) wake() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *hookServer) registerProcess(pid int, enabled bool, role string) {
	if s == nil || !enabled {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.actors[pid] = &hookParticipant{pid: pid, role: role}
}

// Called under the supervisor's Wait4 lock before another incarnation can be
// authenticated. Closing the connection wakes its reader even if a descendant
// inherited the client's descriptor.
func (s *hookServer) retire(pid int) {
	if s == nil {
		return
	}
	s.mu.Lock()
	a := s.actors[pid]
	delete(s.actors, pid)
	var p *net.UnixConn
	if a != nil {
		p = a.peer
		s.disconnected(a, p)
	}
	s.mu.Unlock()
	if p != nil {
		closeHookPeer(p)
	}
}

func (s *hookServer) disconnected(a *hookParticipant, p *net.UnixConn) {
	if a.peer != p {
		return
	}
	a.peer = nil
	if r := s.round; r != nil && r.ending == "" && r.members[a] != nil && r.failure == nil {
		r.failure = fmt.Errorf("quiesce %s: %s pid %d disconnected", r.id, a.role, a.pid)
		close(r.failed)
	}
	s.wake()
}

func (s *hookServer) close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	s.wake()
	var conns []*net.UnixConn
	for c := range s.connections {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	if s.listener != nil {
		_ = s.listener.Close()
	}
	for _, c := range conns {
		closeHookPeer(c)
	}
}

func (s *hookServer) accept() {
	for {
		c, err := s.listener.AcceptUnix()
		if err != nil {
			return
		}
		s.admit(c)
	}
}

func (s *hookServer) admit(c *net.UnixConn) {
	pid, err := hookPeerPID(c)
	s.pids.RLock()
	s.mu.Lock()
	a := s.actors[pid]
	// Check configuration and kernel identity before reading any packet
	// or allocating a handshake goroutine.
	allowed := err == nil && a != nil && !s.closed && s.pending < 32
	if allowed {
		s.connections[c] = struct{}{}
		s.pending++
	}
	s.mu.Unlock()
	s.pids.RUnlock()
	if !allowed {
		closeHookPeer(c)
		return
	}
	go s.serve(c, a)
}

func hookProtocolError(c *net.UnixConn) {
	_ = writeHookNonblocking(c, wire.Message{Type: wire.Error, Message: "invalid lifecycle hook packet or handshake"})
}

func (s *hookServer) serve(c *net.UnixConn, a *hookParticipant) {
	pending := true
	defer func() {
		s.mu.Lock()
		if pending {
			s.pending--
		}
		delete(s.connections, c)
		s.disconnected(a, c)
		s.mu.Unlock()
		closeHookPeer(c)
	}()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	first, err := readHookPacket(c, a.pid)
	if err != nil || first.Type != wire.Subscribe {
		if err == nil || errors.Is(err, wire.ErrProtocol) {
			hookProtocolError(c)
		}
		return
	}
	s.pids.RLock()
	s.mu.Lock()
	current := !s.closed && s.actors[a.pid] == a
	s.mu.Unlock()
	s.pids.RUnlock()
	if !current {
		return
	}
	var entropy [16]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return
	}
	nonce := hex.EncodeToString(entropy[:])
	if wire.Write(c, wire.Message{Type: wire.Challenge, Nonce: nonce}) != nil {
		return
	}
	confirmation, err := readHookPacket(c, a.pid)
	if err != nil || confirmation.Type != wire.Confirm || confirmation.Nonce != nonce {
		if err == nil || errors.Is(err, wire.ErrProtocol) {
			hookProtocolError(c)
		}
		return
	}
	outcome := s.enroll(c, a)
	if outcome != wire.Subscribed {
		if outcome == wire.Busy {
			_ = wire.Write(c, wire.Message{Type: wire.Busy})
		}
		return
	}
	pending = false
	for {
		msg, err := readHookPacket(c, a.pid)
		if err != nil || (msg.Type != wire.Quiesced && msg.Type != wire.Ready && msg.Type != wire.Error) {
			if err == nil || errors.Is(err, wire.ErrProtocol) {
				hookProtocolError(c)
			}
			return
		}
		s.pids.RLock()
		s.mu.Lock()
		s.reply(a, c, msg)
		s.mu.Unlock()
		s.pids.RUnlock()
	}
}

// A capture takes the same enrollment lock to fix its roster. Publishing the
// small SUBSCRIBED response uses MSG_DONTWAIT so a full socket cannot stall
// other registrations or capture. Failed writes never add a first subscriber.
func (s *hookServer) enroll(c *net.UnixConn, a *hookParticipant) string {
	s.enrollment.Lock()
	defer s.enrollment.Unlock()
	s.pids.RLock()
	s.mu.Lock()
	valid := !s.closed && s.actors[a.pid] == a
	busy := a.peer != nil || (s.round != nil && s.round.members[a] == nil)
	s.mu.Unlock()
	s.pids.RUnlock()
	if !valid {
		return ""
	}
	if busy {
		return wire.Busy
	}
	if err := writeHookNonblocking(c, wire.Message{Type: wire.Subscribed}); err != nil {
		return ""
	}
	_ = c.SetDeadline(time.Time{})
	s.pids.RLock()
	defer s.pids.RUnlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.actors[a.pid] != a {
		return ""
	}
	s.pending--
	a.peer, a.subscribed = c, true
	s.wake()
	return wire.Subscribed
}

func (s *hookServer) reply(a *hookParticipant, p *net.UnixConn, msg wire.Message) {
	r := s.round
	if r == nil || msg.ID != r.id || s.actors[a.pid] != a || a.peer != p {
		return
	}
	m := r.members[a]
	if m == nil || m.peer != p || m.issued == "" || m.rejection != nil {
		return
	}
	switch {
	case msg.Type == wire.Quiesced && m.issued == wire.Quiesce && !m.prepared:
		m.prepared = true
	case msg.Type == wire.Ready && m.issued == r.ending && msg.Event == r.ending && !m.released:
		m.released = true
	case msg.Type == wire.Error && msg.Event == m.issued:
		if (m.issued == wire.Quiesce && m.prepared) || m.released {
			return
		}
		m.rejection = fmt.Errorf("%s %s: %s pid %d: %s", m.issued, r.id, a.role, a.pid, msg.Message)
		if m.issued == wire.Quiesce && r.failure == nil {
			r.failure = m.rejection
			close(r.failed)
		}
	default:
		return
	}
	s.wake()
}

func (s *hookServer) begin() (*hookRound, error) {
	s.enrollment.Lock()
	defer s.enrollment.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, net.ErrClosed
	}
	if s.round != nil {
		return nil, errors.New("another lifecycle hook round is pending")
	}
	s.next++
	r := &hookRound{id: strconv.FormatUint(s.next, 10), failed: make(chan struct{}), members: make(map[*hookParticipant]*hookMember)}
	for _, a := range s.actors {
		if !a.subscribed {
			continue
		}
		if a.peer == nil {
			return nil, fmt.Errorf("quiesce %s: subscribed %s pid %d disconnected", r.id, a.role, a.pid)
		}
		r.members[a] = &hookMember{actor: a}
	}
	s.round = r
	return r, nil
}

// Resolver and per-round work are serialized by the private lifecycle RPC.
// Socket readers only publish replies under mu; no process/registry lock is
// held over application I/O. Successful release receipts survive attach retry.
func (s *hookServer) exchange(ctx context.Context, r *hookRound, event string) error {
	s.mu.Lock()
	if event != wire.Quiesce {
		if r.ending != "" && r.ending != event {
			s.mu.Unlock()
			return fmt.Errorf("hook round %s already ending with %s", r.id, r.ending)
		}
		r.ending = event
	}
	var tasks []func(context.Context) error
	for _, m := range r.members {
		if event != wire.Quiesce && (!m.dispatched || m.released) {
			continue
		}
		tasks = append(tasks, func(ctx context.Context) error {
			err := s.exchangeMember(ctx, r, m, event)
			if err != nil {
				return fmt.Errorf("%s %s: %s pid %d: %w", event, r.id, m.actor.role, m.actor.pid, err)
			}
			return nil
		})
	}
	s.mu.Unlock()
	return runHookTasks(ctx, event == wire.Quiesce, tasks)
}

func (s *hookServer) exchangeMember(ctx context.Context, r *hookRound, m *hookMember, event string) error {
	var sent *net.UnixConn
	for {
		s.mu.Lock()
		p := m.actor.peer
		var err error
		switch {
		case s.closed:
			err = net.ErrClosed
		case event != wire.Quiesce && m.released:
			s.mu.Unlock()
			return nil
		case s.actors[m.actor.pid] != m.actor:
			err = errors.New("process exited")
		case event == wire.Quiesce && r.failure != nil:
			err = r.failure
		case m.issued == event && m.rejection != nil:
			err = m.rejection
		case ctx.Err() != nil:
			err = ctx.Err()
		case event == wire.Quiesce && m.prepared:
			s.mu.Unlock()
			return nil
		}
		changed := s.changed
		dispatch := err == nil && p != nil && p != sent
		if dispatch {
			m.peer, m.issued, m.rejection = p, event, nil
			m.dispatched = true
		}
		s.mu.Unlock()
		if err != nil {
			return err
		}
		if dispatch {
			deadline, _ := ctx.Deadline()
			_ = p.SetWriteDeadline(deadline)
			writeDone := make(chan struct{})
			stop := context.AfterFunc(ctx, func() {
				_ = p.SetWriteDeadline(time.Now())
				close(writeDone)
			})
			err = wire.Write(p, wire.Message{Type: event, ID: r.id})
			if !stop() {
				<-writeDone
			}
			_ = p.SetWriteDeadline(time.Time{})
			sent = p
			if err != nil {
				closeHookPeer(p)
				if event == wire.Quiesce {
					return err
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

func (s *hookServer) prepared(r *hookRound) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return net.ErrClosed
	}
	return r.failure
}

func (s *hookServer) complete(r *hookRound) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.round == r {
		s.round = nil
		s.wake()
	}
}

func runHookTasks(ctx context.Context, failFast bool, tasks []func(context.Context) error) error {
	if len(tasks) == 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make(chan error, len(tasks))
	for _, task := range tasks {
		go func() { errs <- task(ctx) }()
	}
	var first error
	for range tasks {
		if err := <-errs; err != nil && first == nil {
			first = err
			if failFast {
				cancel()
			}
		}
	}
	return first
}

// shutdown applies to every reference, including the outer's short-lived
// capture watch. A revoked client observes EOF immediately and can reconnect.
func closeHookPeer(c *net.UnixConn) {
	_ = c.CloseRead()
	_ = c.CloseWrite()
	_ = c.Close()
}
