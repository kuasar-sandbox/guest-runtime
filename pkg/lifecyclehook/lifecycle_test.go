//go:build linux

package lifecyclehook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"reflect"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type peer struct {
	t           *testing.T
	connections chan *net.UnixConn
	c           *net.UnixConn
	ctx         context.Context
	close       context.CancelFunc
}

func newPeer(t *testing.T) *peer {
	t.Helper()
	p := &peer{t: t, connections: make(chan *net.UnixConn)}
	p.ctx, p.close = context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(func() {
		p.close()
		if p.c != nil {
			p.c.Close()
		}
	})
	return p
}

// A fresh Linux seqpacket socketpair for every dial exercises the real packet
// boundaries and EOF/reconnect path without binding a shared socket name.
func (p *peer) dial(ctx context.Context) (*net.UnixConn, error) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_SEQPACKET|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	toConn := func(fd int) (*net.UnixConn, error) {
		f := os.NewFile(uintptr(fd), "lifecycle-test")
		defer f.Close()
		c, err := net.FileConn(f)
		if err != nil {
			return nil, err
		}
		return c.(*net.UnixConn), nil
	}
	client, err := toConn(fds[0])
	if err != nil {
		syscall.Close(fds[1])
		return nil, err
	}
	server, err := toConn(fds[1])
	if err != nil {
		client.Close()
		return nil, err
	}
	select {
	case p.connections <- server:
		return client, nil
	case <-ctx.Done():
		server.Close()
		client.Close()
		return nil, ctx.Err()
	}
}

func (p *peer) accept() {
	p.t.Helper()
	select {
	case p.c = <-p.connections:
		deadline, _ := p.ctx.Deadline()
		p.c.SetDeadline(deadline)
	case <-p.ctx.Done():
		p.t.Fatal("no lifecycle connection")
	}
}

func (p *peer) send(s string) {
	p.t.Helper()
	if _, err := p.c.Write([]byte(s)); err != nil {
		p.t.Fatal(err)
	}
}

func (p *peer) expect(s string) {
	p.t.Helper()
	var buf [4097]byte
	n, err := p.c.Read(buf[:])
	if err != nil {
		p.t.Fatal(err)
	}
	var want, got map[string]string
	if json.Unmarshal([]byte(s), &want) != nil || json.Unmarshal(buf[:n], &got) != nil || !reflect.DeepEqual(got, want) {
		p.t.Fatalf("received %q, want %q", buf[:n], s)
	}
}

func (p *peer) handshake() {
	p.t.Helper()
	p.accept()
	p.expect(`{"type":"subscribe"}`)
	p.send(`{"type":"challenge","nonce":"first"}`)
	p.expect(`{"type":"confirm","nonce":"first"}`)
	p.send(`{"type":"subscribed"}`)
}

func (p *peer) start(handle Handler) *Subscription {
	p.t.Helper()
	type result struct {
		sub *Subscription
		err error
	}
	started := make(chan result, 1)
	go func() {
		sub, err := subscribe(p.ctx, p.dial, handle)
		started <- result{sub, err}
	}()
	p.handshake()
	r := <-started
	if r.err != nil {
		p.t.Fatal(r.err)
	}
	return r.sub
}

// The preparing callback and release handler share preparedExit. The SDK must
// join the cancelled callback before the release handler reads its state.
func TestRaceCancelledPrepareJoinsBeforeResume(t *testing.T) {
	p := newPeer(t)
	started, cancelled, allowExit := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var preparedExit bool
	var resumed atomic.Int32
	sub := p.start(func(ctx context.Context, e Event) error {
		switch e {
		case Event{Quiesce, "a"}:
			close(started)
			<-ctx.Done()
			close(cancelled)
			select {
			case <-allowExit:
			case <-p.ctx.Done():
			}
			preparedExit = true
			return ctx.Err()
		case Event{Resume, "a"}:
			if !preparedExit {
				return errors.New("preparation still running")
			}
			resumed.Add(1)
			return nil
		default:
			return fmt.Errorf("unexpected event %v", e)
		}
	})
	p.send(`{"type":"quiesce","id":"a"}`)
	select {
	case <-started:
	case <-p.ctx.Done():
		t.Fatal("preparation did not start")
	}
	p.send(`{"type":"resume","id":"a"}`)
	select {
	case <-cancelled:
	case <-p.ctx.Done():
		t.Fatal("resume did not cancel preparation")
	}
	close(allowExit)
	p.expect(`{"type":"ready","id":"a","event":"resume"}`)
	p.send(`{"type":"resume","id":"a"}`)
	p.expect(`{"type":"ready","id":"a","event":"resume"}`)
	if resumed.Load() != 1 {
		t.Fatalf("resume ran %d times", resumed.Load())
	}
	p.close()
	if !errors.Is(sub.Wait(), context.Canceled) {
		t.Fatal("missing cancellation")
	}
}

func TestReauthenticateHeldRound(t *testing.T) {
	p := newPeer(t)
	var held atomic.Bool
	var restored atomic.Int32
	p.start(func(ctx context.Context, e Event) error {
		switch e.Kind {
		case Quiesce:
			if held.Swap(true) {
				return errors.New("already holding")
			}
		case Restore:
			if !held.Swap(false) {
				return errors.New("gate reopened prematurely")
			}
			restored.Add(1)
		default:
			return errors.New("unexpected event")
		}
		return nil
	})
	p.send(`{"type":"quiesce","id":"b"}`)
	p.expect(`{"type":"quiesced","id":"b"}`)
	p.c.Close()
	p.handshake()
	if !held.Load() {
		t.Fatal("EOF released gate")
	}
	p.send(`{"type":"restore","id":"b"}`)
	p.expect(`{"type":"ready","id":"b","event":"restore"}`)
	p.c.Close() // Simulate a lost terminal acknowledgement.
	p.handshake()
	p.send(`{"type":"restore","id":"b"}`)
	p.expect(`{"type":"ready","id":"b","event":"restore"}`)
	if restored.Load() != 1 || held.Load() {
		t.Fatal("incorrect recovered application state")
	}
	p.send(`{"type":"quiesce","id":"c"}`)
	p.expect(`{"type":"quiesced","id":"c"}`)
}

func TestHandlerFailureKeepsRecoveryPath(t *testing.T) {
	p := newPeer(t)
	p.start(func(ctx context.Context, e Event) error {
		if e.Kind == Quiesce {
			return errors.New("drain failed")
		}
		return nil
	})
	p.send(`{"type":"quiesce","id":"f"}`)
	p.expect(`{"type":"error","id":"f","event":"quiesce","message":"drain failed"}`)
	p.send(`{"type":"resume","id":"f"}`)
	p.expect(`{"type":"ready","id":"f","event":"resume"}`)
}

func TestReconnectDuringPreparation(t *testing.T) {
	p := newPeer(t)
	started, drained := make(chan struct{}), make(chan struct{})
	var held atomic.Bool
	p.start(func(ctx context.Context, e Event) error {
		switch e.Kind {
		case Quiesce:
			held.Store(true)
			close(started)
			select {
			case <-drained:
			case <-ctx.Done():
			}
		case Resume:
			if !held.Swap(false) {
				return errors.New("gate opened before release")
			}
		default:
			return errors.New("unexpected event")
		}
		return nil
	})
	p.send(`{"type":"quiesce","id":"d"}`)
	select {
	case <-started:
	case <-p.ctx.Done():
		t.Fatal("preparation did not start")
	}
	p.c.Close()
	p.handshake()
	close(drained)
	p.send(`{"type":"resume","id":"d"}`)
	// A late Quiesced on this replacement connection must never precede Ready.
	p.expect(`{"type":"ready","id":"d","event":"resume"}`)
	if held.Load() {
		t.Fatal("resume did not clear held state")
	}
}

func TestUncertainDeliveryAndConflictingRelease(t *testing.T) {
	p := newPeer(t)
	var calls atomic.Int32
	sub := p.start(func(context.Context, Event) error {
		calls.Add(1)
		return nil
	})
	p.c.Close()
	p.handshake()
	// The failed transport might never have delivered the preparation.
	p.send(`{"type":"resume","id":"lost"}`)
	p.expect(`{"type":"ready","id":"lost","event":"resume"}`)
	if calls.Load() != 0 {
		t.Fatal("application resumed an unknown round")
	}
	p.send(`{"type":"quiesce","id":"active"}`)
	p.expect(`{"type":"quiesced","id":"active"}`)
	p.send(`{"type":"restore","id":"wrong"}`)
	if err := sub.Wait(); err == nil || calls.Load() != 1 {
		t.Fatalf("wrong-round restore: %v, %d callbacks", err, calls.Load())
	}
}

func TestShutdownJoinsPreparation(t *testing.T) {
	p := newPeer(t)
	started := make(chan struct{})
	var joined atomic.Bool
	sub := p.start(func(ctx context.Context, e Event) error {
		close(started)
		<-ctx.Done()
		joined.Store(true)
		return ctx.Err()
	})
	p.send(`{"type":"quiesce","id":"shutdown"}`)
	select {
	case <-started:
	case <-p.ctx.Done():
		t.Fatal("preparation did not start")
	}
	p.close()
	if err := sub.Wait(); !errors.Is(err, context.Canceled) || !joined.Load() {
		t.Fatalf("Wait = %v, preparation joined = %t", err, joined.Load())
	}
}

func TestBusyHandshake(t *testing.T) {
	p := newPeer(t)
	result := make(chan error, 1)
	go func() {
		_, err := subscribe(p.ctx, p.dial, func(context.Context, Event) error { return nil })
		result <- err
	}()
	p.accept()
	p.expect(`{"type":"subscribe"}`)
	select {
	case err := <-result:
		t.Fatalf("Subscribe returned before acknowledgement: %v", err)
	default:
	}
	p.send(`{"type":"busy"}`)
	if err := <-result; !errors.Is(err, ErrBusy) {
		t.Fatalf("busy: %v", err)
	}
}
