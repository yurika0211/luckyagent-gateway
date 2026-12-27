package gateway

import (
	"context"
	"testing"
	"time"
)

type reentrantAdapter struct {
	*mockGateway
	enter func()
}

func (g *reentrantAdapter) Start(ctx context.Context) error {
	g.enter()
	return g.mockGateway.Start(ctx)
}
func (g *reentrantAdapter) Stop() error { g.enter(); return g.mockGateway.Stop() }

func TestLifecycleDoesNotLockRegistryDuringAdapterCall(t *testing.T) {
	for _, op := range []string{"startAll", "stopAll", "unregister"} {
		t.Run(op, func(t *testing.T) {
			gm := NewGatewayManager()
			entered, release := make(chan struct{}), make(chan struct{})
			a := &reentrantAdapter{&mockGateway{name: "first", running: op != "startAll"}, func() { close(entered); <-release }}
			if err := gm.Register(a); err != nil {
				t.Fatal(err)
			}
			finished := make(chan error, 1)
			go func() {
				switch op {
				case "startAll":
					finished <- gm.StartAll(context.Background())
				case "stopAll":
					finished <- gm.StopAll()
				default:
					finished <- gm.Unregister("first")
				}
			}()
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				close(release)
				t.Fatal("callback did not run")
			}
			registered := make(chan error, 1)
			go func() { registered <- gm.Register(&mockGateway{name: "independent"}) }()
			select {
			case err := <-registered:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(600 * time.Millisecond):
				t.Error("registration blocked by adapter callback")
			}
			close(release)
			if err := <-finished; err != nil {
				t.Fatal(err)
			}
			if gm.IsRunning() != (op == "startAll") {
				t.Fatal("wrong aggregate state")
			}
		})
	}
}
func TestManagerReflectsAdapterStateChanges(t *testing.T) {
	gm := NewGatewayManager()
	adapter := &mockGateway{name: "existing", running: true}
	if err := gm.Register(adapter); err != nil {
		t.Fatal(err)
	}
	if !gm.IsRunning() {
		t.Fatal("registration of an already running adapter was not reflected")
	}
	adapter.running = false
	if gm.IsRunning() {
		t.Fatal("detached adapter kept the manager running")
	}
}

func TestLifecycleSkipsReusedName(t *testing.T) {
	gm := NewGatewayManager()
	if err := gm.Register(&mockGateway{name: "same"}); err != nil {
		t.Fatal(err)
	}
	original := gm.snapshot()[0]
	if err := gm.Unregister("same"); err != nil {
		t.Fatal(err)
	}
	replacement := &mockGateway{name: "same", running: true}
	if err := gm.Register(replacement); err != nil {
		t.Fatal(err)
	}
	if err := gm.stop(original.name, original.counters); err == nil || !replacement.running {
		t.Fatal("stale batch stopped replacement")
	}
}
func TestLifecycleRejectsReentrantStopWithoutDeadlock(t *testing.T) {
	gm := NewGatewayManager()
	a := &reentrantAdapter{&mockGateway{name: "loop"}, func() {
		if err := gm.Unregister("loop"); err == nil {
			t.Error("unregister should not interrupt active start")
		}
	}}
	if err := gm.Register(a); err != nil {
		t.Fatal(err)
	}
	if err := gm.Start(context.Background(), "loop"); err != nil {
		t.Fatal(err)
	}
	if !gm.IsRunning() {
		t.Fatal("active registration removed")
	}
}
