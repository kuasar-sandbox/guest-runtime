package lifecyclehook_test

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"sync"
	"testing"

	"github.com/kuasar-sandbox/guest-runtime/pkg/lifecyclehook"
)

// counter serializes its writes. The same mutex protects its lifecycle
// transitions, so acquiring it for Quiesce drains any in-flight increment.
type counter struct {
	mu      sync.Mutex
	started bool
	paused  bool
	value   int
}

func (c *counter) increment() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.started || c.paused {
		return false
	}
	c.value++
	return true
}

func (c *counter) handle(_ context.Context, event lifecyclehook.Event) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch event.Kind {
	case lifecyclehook.Quiesce:
		c.paused = true
	case lifecyclehook.Restore:
		// A component with per-instance resources refreshes them here.
		c.paused = false
	case lifecyclehook.Resume:
		c.paused = false
	default:
		return fmt.Errorf("unknown lifecycle event %q", event.Kind)
	}
	return nil
}

func ExampleSubscribe() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var app counter
	sub, err := lifecyclehook.Subscribe(ctx, app.handle)
	if err != nil {
		log.Print(err)
		return
	}
	app.mu.Lock()
	app.started = true // Preserves a Quiesce that arrived during startup.
	app.mu.Unlock()

	// Application workers can now call app.increment() until shutdown.
	if err := sub.Wait(); ctx.Err() == nil {
		log.Print(err)
	}
}

func TestStartupPreservesQuiesce(t *testing.T) {
	var app counter
	ctx := context.Background()
	if err := app.handle(ctx, lifecyclehook.Event{Kind: lifecyclehook.Quiesce, ID: "early"}); err != nil {
		t.Fatal(err)
	}
	app.mu.Lock()
	app.started = true
	app.mu.Unlock()
	if app.increment() {
		t.Fatal("startup admitted a write past the early quiesce")
	}
	if err := app.handle(ctx, lifecyclehook.Event{Kind: lifecyclehook.Resume, ID: "early"}); err != nil {
		t.Fatal(err)
	}
	if !app.increment() {
		t.Fatal("explicit resume did not admit a write")
	}
}
