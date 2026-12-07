// Package lifecyclehook subscribes a Linux guest application or plugin to
// capture and recovery events. The calling process must be the supervised
// process whose launch configuration enables lifecycle_hook.
//
// A participant closes its write gate before returning from Quiesce and keeps
// it closed until Resume or Restore. The handler must complete or join all
// work it starts, including when its context is cancelled. It must not depend
// on host exec, the stdio MUX, or processes waiting to be restarted.
//
// Events may arrive as soon as registration commits. Initialize application
// state before Subscribe and synchronize startup with the application's gate.
package lifecyclehook

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/kuasar-sandbox/guest-runtime/internal/lifecyclewire"
)

// Kind identifies the application action requested by sandbox-init.
type Kind string

const (
	Quiesce Kind = lifecyclewire.Quiesce // Drain work and hold the application gate.
	Resume  Kind = lifecyclewire.Resume  // Continue the original instance.
	Restore Kind = lifecyclewire.Restore // Refresh the snapshot instance and continue.
)

// Event identifies an action and its capture round within this guest branch.
type Event struct {
	Kind Kind
	ID   string
}

// Handler processes an event. Returning nil confirms that its action is
// complete. Handlers for a subscription run serially. Quiesce receives a
// cancellable child of the subscription context. A release cancels any
// unfinished preparation and waits for it to return before calling the
// release handler. The guest runtime enforces the capture and recovery
// deadlines. A handler may impose a shorter deadline on its own I/O.
type Handler func(context.Context, Event) error

// ErrBusy means registration overlapped a capture. A new subscriber may retry.
var ErrBusy = errors.New("lifecycle subscription busy")

var errRejected = errors.New("lifecycle subscription rejected")

// Subscription receives events until its context is cancelled or the channel
// encounters a terminal error.
type Subscription struct {
	done chan struct{}
	err  error
}

// Wait waits for the subscription and its handlers to stop, and reports why.
func (s *Subscription) Wait() error {
	<-s.done
	return s.err
}

// Subscribe registers the caller and starts dispatching events. It returns
// successfully only after sandbox-init confirms registration. ctx owns the
// entire subscription. Cancelling it shuts down the subscription; it does not
// authorize reopening the application's write gate.
func Subscribe(ctx context.Context, handle Handler) (*Subscription, error) {
	return subscribe(ctx, dialRuntime, handle)
}

const (
	handshakeTimeout = 2 * time.Second
	writeTimeout     = time.Second
)

type dialFunc func(context.Context) (*net.UnixConn, error)

func dialRuntime(ctx context.Context) (*net.UnixConn, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unixpacket", lifecyclewire.Address)
	if err != nil {
		return nil, err
	}
	return conn.(*net.UnixConn), nil
}

func subscribe(ctx context.Context, dial dialFunc, handle Handler) (*Subscription, error) {
	if handle == nil {
		return nil, errors.New("lifecycle handler is required")
	}
	conn, err := connect(ctx, dial)
	if err != nil {
		return nil, err
	}
	sub := &Subscription{done: make(chan struct{})}
	go func() {
		sub.err = run(ctx, dial, conn, handle)
		close(sub.done)
	}()
	return sub, nil
}

func connect(ctx context.Context, dial dialFunc) (*net.UnixConn, error) {
	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	conn, err := dial(ctx)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	err = handshake(conn)
	if !stop() || ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func handshake(conn *net.UnixConn) error {
	if err := lifecyclewire.Write(conn, lifecyclewire.Message{Type: lifecyclewire.Subscribe}); err != nil {
		return err
	}
	challenge, err := receiveHandshake(conn, lifecyclewire.Challenge)
	if err != nil {
		return err
	}
	if err := lifecyclewire.Write(conn, lifecyclewire.Message{Type: lifecyclewire.Confirm, Nonce: challenge.Nonce}); err != nil {
		return err
	}
	_, err = receiveHandshake(conn, lifecyclewire.Subscribed)
	return err
}

func receiveHandshake(conn *net.UnixConn, want string) (lifecyclewire.Message, error) {
	m, err := lifecyclewire.Read(conn)
	if err != nil {
		return m, err
	}
	switch m.Type {
	case want:
		return m, nil
	case lifecyclewire.Busy:
		return m, ErrBusy
	case lifecyclewire.Error:
		return m, fmt.Errorf("%w: %s", errRejected, m.Message)
	default:
		return m, fmt.Errorf("%w: expected %s, got %s", lifecyclewire.ErrProtocol, want, m.Type)
	}
}

// Reconnect only after an established subscription loses its transport. The
// same state machine survives reauthentication, including any held write gate.
// The process context, not a transport outage timer, owns that state.
func reconnect(ctx context.Context, dial dialFunc) (*net.UnixConn, error) {
	delay := 20 * time.Millisecond
	for {
		conn, err := connect(ctx, dial)
		if err == nil {
			return conn, nil
		}
		if errors.Is(err, lifecyclewire.ErrProtocol) || errors.Is(err, errRejected) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("reconnect lifecycle subscription: %w (last attempt: %v)", ctx.Err(), err)
		case <-time.After(delay):
			delay = min(2*delay, 200*time.Millisecond)
		}
	}
}

func run(ctx context.Context, dial dialFunc, conn *net.UnixConn, handle Handler) error {
	state := rounds{handle: handle}
	defer state.stopPrepare()
	for {
		err := state.serve(ctx, conn)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, lifecyclewire.ErrProtocol) {
			return err
		}
		conn, err = reconnect(ctx, dial)
		if err != nil {
			return err
		}
	}
}

type received struct {
	message lifecyclewire.Message
	err     error
}

// The reader remains available while Quiesce runs. A terminal event can then
// cancel and join that work before permitting new writes.
func readLoop(conn *net.UnixConn, msgs chan<- received, stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	for {
		m, err := lifecyclewire.Read(conn)
		select {
		case msgs <- received{m, err}:
		case <-stop:
			return
		}
		if err != nil {
			return
		}
	}
}

func (r *rounds) serve(ctx context.Context, conn *net.UnixConn) error {
	stop := make(chan struct{})
	done := make(chan struct{})
	msgs := make(chan received)
	stopClose := context.AfterFunc(ctx, func() { conn.Close() })
	go readLoop(conn, msgs, stop, done)
	defer func() {
		stopClose()
		close(stop)
		conn.Close()
		<-done
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg := <-msgs:
			if msg.err != nil {
				return msg.err
			}
			if err := r.dispatch(ctx, conn, msg.message); err != nil {
				return err
			}
		case err := <-r.preparing:
			r.preparing = nil
			r.cancelPrepare()
			r.cancelPrepare = nil
			if err := ctx.Err(); err != nil {
				return err
			}
			r.prepareReply = response(Event{Quiesce, r.id}, err)
			// A broken connection already failed its capture. Never replay a
			// late preparation acknowledgement on the replacement connection.
			if r.origin == conn {
				if err := write(conn, r.prepareReply); err != nil {
					return err
				}
			}
		}
	}
}

type rounds struct {
	handle        Handler
	id            string
	origin        *net.UnixConn
	preparing     <-chan error
	cancelPrepare context.CancelFunc
	prepareReply  lifecyclewire.Message
	lastEnd       Event
	endReply      lifecyclewire.Message
}

func (r *rounds) stopPrepare() {
	if r.preparing != nil {
		r.cancelPrepare()
		<-r.preparing
		r.preparing = nil
		r.cancelPrepare = nil
	}
}

func (r *rounds) dispatch(ctx context.Context, conn *net.UnixConn, m lifecyclewire.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	event := Event{Kind: Kind(m.Type), ID: m.ID}
	switch event.Kind {
	case Quiesce:
		if r.id == event.ID && r.lastEnd.ID != event.ID && r.origin == conn {
			if r.preparing == nil {
				return write(conn, r.prepareReply)
			}
			return nil
		}
		if r.id != "" || event.ID == r.lastEnd.ID {
			return fmt.Errorf("%w: conflicting preparation %q", lifecyclewire.ErrProtocol, event.ID)
		}
		r.id, r.origin = event.ID, conn
		prepareCtx, cancel := context.WithCancel(ctx)
		r.cancelPrepare = cancel
		result := make(chan error, 1)
		r.preparing = result
		go func() { result <- r.handle(prepareCtx, event) }()
		return nil
	case Resume, Restore:
		if r.lastEnd == event {
			return write(conn, r.endReply)
		}
		if event.ID == r.lastEnd.ID || (event.ID != r.id && (r.id != "" || event.Kind == Restore)) {
			return fmt.Errorf("%w: unexpected %s for round %q", lifecyclewire.ErrProtocol, event.Kind, event.ID)
		}
		var err error
		if r.id != "" {
			r.stopPrepare()
			if err := ctx.Err(); err != nil {
				return err
			}
			err = r.handle(ctx, event)
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
		// The server may have attempted to send Quiesce just as the old
		// connection broke. Resume is already complete if no handler ran.
		r.lastEnd, r.endReply = event, response(event, err)
		if err == nil {
			r.id, r.origin = "", nil
		}
		return write(conn, r.endReply)
	default:
		return fmt.Errorf("%w: unexpected event %q", lifecyclewire.ErrProtocol, m.Type)
	}
}

func response(event Event, err error) lifecyclewire.Message {
	if err != nil {
		// Keep room for packet framing even if every character is escaped.
		detail := fmt.Sprintf("%.240s", err.Error())
		if detail == "" {
			detail = "handler failed"
		}
		return lifecyclewire.Message{Type: lifecyclewire.Error, ID: event.ID, Event: string(event.Kind), Message: detail}
	}
	if event.Kind == Quiesce {
		return lifecyclewire.Message{Type: lifecyclewire.Quiesced, ID: event.ID}
	}
	return lifecyclewire.Message{Type: lifecyclewire.Ready, ID: event.ID, Event: string(event.Kind)}
}

func write(conn *net.UnixConn, reply lifecyclewire.Message) error {
	if err := conn.SetWriteDeadline(time.Now().Add(writeTimeout)); err != nil {
		return err
	}
	err := lifecyclewire.Write(conn, reply)
	// In particular, no handshake or I/O timer should expire across a
	// potentially long offline interval in an in-memory snapshot.
	if clearErr := conn.SetWriteDeadline(time.Time{}); err == nil {
		err = clearErr
	}
	return err
}
