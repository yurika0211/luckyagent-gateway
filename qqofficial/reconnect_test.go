package qqofficial

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
	"github.com/yurika0211/luckyagent-gateway"
)

type eofDialer struct {
	at     []time.Duration
	start  time.Time
	cancel context.CancelFunc
}

func (d *eofDialer) DialContext(_ context.Context, _ string, _ http.Header) (*websocket.Conn, *http.Response, error) {
	d.at = append(d.at, time.Since(d.start))
	if len(d.at) == 8 {
		d.cancel()
	}
	return nil, nil, io.EOF
}

func TestSupervisorBacksOffOnRepeatedEOF(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		a := NewAdapter(DefaultConfig())
		a.accessToken = "synthetic"
		a.tokenExpiry = time.Now().Add(2 * time.Hour)
		d := &eofDialer{start: time.Now(), cancel: cancel}
		a.gatewayDialer = d
		a.superviseGateway(ctx)
		t.Logf("dial times: %v", d.at)
		if a.retry.dials != 8 || a.retry.retries != 8 || a.retry.dialFailures != 7 {
			t.Fatalf("attempt counts %+v", a.retry)
		}
		var last time.Duration
		for i, at := range d.at {
			delay := at - last
			lower := min((5*time.Second)<<i, 96*time.Second)
			if delay < lower || delay > min(lower*5/4, 2*time.Minute) {
				t.Fatalf("dial %d after %v", i+1, delay)
			}
			last = at
		}
	})
}

func localGateway(t *testing.T, onConnect func(*websocket.Conn, int32)) (*Adapter, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		onConnect(c, n.Add(1))
	}))
	t.Cleanup(srv.Close)
	a := NewAdapter(Config{GatewayURL: wsToHTTPTestURL(t, srv.URL), AppID: "synthetic", AppSecret: "fixture", ReconnectWait: 1})
	a.accessToken = "fixture"
	a.tokenExpiry = time.Now().Add(time.Hour)
	t.Cleanup(func() { _ = a.Stop() })
	return a, &n
}

func TestStopInterruptsPendingGatewayHello(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	a, n := localGateway(t, func(c *websocket.Conn, _ int32) {
		close(entered)
		<-release
	})
	started := make(chan error, 1)
	go func() { started <- a.Start(t.Context()) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("no connection")
	}
	stopped := make(chan struct{})
	go func() { _ = a.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Stop blocked waiting for hello")
	}
	select {
	case err := <-started:
		if err == nil {
			t.Fatal("canceled start succeeded")
		}
	case <-time.After(300 * time.Millisecond):
		t.Fatal("Start left blocked on hello after Stop")
	}
	if n.Load() != 1 || a.IsRunning() {
		t.Fatal("unexpected supervisor")
	}
}

func TestReconnectWakeAndStopDuringWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		a := NewAdapter(DefaultConfig())
		a.running = true
		a.cancel = cancel
		a.accessToken = "fixture"
		a.tokenExpiry = time.Now().Add(time.Hour)
		d := &eofDialer{start: time.Now(), cancel: cancel}
		a.gatewayDialer = d
		a.lifecycleWG.Go(func() { a.superviseGateway(ctx) })
		synctest.Wait()
		time.Sleep(time.Second)
		a.requestReconnect(nil)
		synctest.Wait()
		if len(d.at) != 1 || d.at[0] != time.Second {
			t.Fatalf("wake did not interrupt backoff %v", d.at)
		}
		for range 20 {
			a.requestReconnect(nil)
		}
		time.Sleep(9 * time.Second)
		synctest.Wait()
		if len(d.at) != 1 {
			t.Fatalf("wake storm %v", d.at)
		}
		_ = a.Stop()
		time.Sleep(time.Hour)
		if len(d.at) != 1 {
			t.Fatal("dial after Stop")
		}
	})
}

func TestRecoveryTimerOnlyResetsCurrentGeneration(t *testing.T) {
	// Use a local socket, but let synctest drive the full stability interval.
	a, _ := localGateway(t, func(c *websocket.Conn, _ int32) { _, _, _ = c.ReadMessage() })
	conn, _, err := websocket.DefaultDialer.Dial(a.cfg.GatewayURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		a.running = true
		a.conn = conn
		a.reconnectSignal = make(chan struct{}, 1)
		a.retry = reconnectState{consecutive: 5, since: time.Now(), expedited: true}
		go a.heartbeatLoop(ctx, conn, time.Hour)
		synctest.Wait()
		time.Sleep(stableConnection - time.Nanosecond)
		a.markStable(&websocket.Conn{})
		a.mu.RLock()
		before := a.retry
		a.mu.RUnlock()
		if before.consecutive != 5 || !before.expedited {
			t.Fatal("early or stale recovery")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if a.retry.consecutive != 0 || a.retry.expedited || a.retry.recoveries != 1 || !a.retry.since.IsZero() {
			t.Fatalf("recovery %+v", a.retry)
		}
		a.markStable(conn)
		if a.retry.recoveries != 1 {
			t.Fatal("duplicate recovery")
		}
		start := time.Now()
		a.waitBeforeReconnect(ctx, io.EOF, true)
		if delay := time.Since(start); delay < time.Second || delay > 1250*time.Millisecond {
			t.Fatalf("delay after recovery %v", delay)
		}
	})
}

func TestReconnectFlappingHandshakeAndDispatch(t *testing.T) {
	ready := make(chan struct{}, 1)
	var handled atomic.Int32
	a, n := localGateway(t, func(c *websocket.Conn, i int32) {
		if i == 2 {
			return
		} // EOF before Hello
		if c.WriteJSON(gatewayFrame{Op: helloOp, D: mustJSON(helloPayload{HeartbeatInterval: 120000})}) != nil {
			return
		}
		var frame gatewayFrame
		if c.ReadJSON(&frame) != nil || frame.Op != identifyOp {
			return
		}
		if i == 1 || i == 3 {
			_ = c.WriteJSON(gatewayFrame{Op: reconnectOp})
			return
		}
		_ = c.WriteJSON(gatewayFrame{Op: dispatchEventOp, T: "C2C_MESSAGE_CREATE", D: mustJSON(incomingMessageEvent{ID: "mock", Content: "synthetic-private", Author: messageAuthor{ID: "placeholder"}})})
		_, _, _ = c.ReadMessage()
	})
	a.cfg.LogPath = filepath.Join(t.TempDir(), "retry.log")
	a.SetHandler(func(context.Context, *gateway.Message) error {
		handled.Add(1)
		select {
		case ready <- struct{}{}:
		default:
		}
		return nil
	})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := a.Start(t.Context()); err != nil {
				t.Errorf("start: %v", err)
			}
		})
	}
	wg.Wait()
	select {
	case <-ready:
	case <-time.After(15 * time.Second):
		t.Fatal("did not reconnect")
	}
	_ = a.Stop()
	if n.Load() != 4 || handled.Load() != 1 || a.retry.handshakeFailures != 1 || a.retry.handshakes != 3 || a.retry.retries != 3 || a.retry.consecutive != 3 || a.retry.disconnects != 2 || a.retry.recoveries != 0 {
		t.Fatalf("connections=%d deliveries=%d retry=%+v", n.Load(), handled.Load(), a.retry)
	}
	data, err := os.ReadFile(a.cfg.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	log := string(data)
	if strings.Count(log, "gateway retry") != 1 || strings.Contains(log, "127.0.0.1") || strings.Contains(log, "fixture") || strings.Contains(log, "synthetic-private") || strings.Contains(log, "placeholder") {
		t.Fatal("repetitive or sensitive diagnostic")
	}
}
