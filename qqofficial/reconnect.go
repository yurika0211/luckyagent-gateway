package qqofficial

import (
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"time"

	"github.com/gorilla/websocket"
)

const (
	stableConnection = time.Minute
	retryCap         = 2 * time.Minute
	summaryInterval  = time.Minute
)

var (
	errGatewayReconnect = errors.New("gateway requested reconnect")
	errInvalidSession   = errors.New("invalid session")
)

// All fields are guarded by Adapter.mu. Only a stable connection (or a
// fresh Start) ends an outage, never a successful Dial or Identify alone.
type reconnectState struct {
	dials, dialFailures, handshakes, handshakeFailures, authFailures uint64
	disconnects, retries, recoveries, consecutive                    uint64
	since, lastSummary                                               time.Time
	stage                                                            string
	expedited                                                        bool
}

func (a *Adapter) recordConnectFailure(stage string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.retry.stage = stage
	switch stage {
	case "dial":
		a.retry.dialFailures++
	case "handshake":
		a.retry.handshakeFailures++
	case "authorization":
		a.retry.authFailures++
	}
}

func (a *Adapter) startStage() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.retry.stage == "" {
		return "config"
	}
	return a.retry.stage
}

// Grow a jitter window from [base, 1.25*base] to [96s, 120s] by
// default. Never shorten an explicitly configured longer wait.
func reconnectDelay(seconds int, failures uint64) time.Duration {
	if seconds <= 0 {
		seconds = DefaultConfig().ReconnectWait
	}
	if int64(seconds) > int64MaxSeconds {
		return time.Duration(1<<63 - 1)
	}
	base := time.Duration(seconds) * time.Second
	if base >= retryCap {
		return base
	}
	ceiling := base + base/4
	for i := uint64(1); i < failures && ceiling < retryCap; i++ {
		ceiling *= 2
	}
	ceiling = min(ceiling, retryCap)
	floor := max(base, ceiling*4/5)
	return floor + rand.N(ceiling-floor+1)
}

const int64MaxSeconds = (1<<63 - 1) / 1_000_000_000

func failureKind(err error) string {
	switch {
	case errors.Is(err, errGatewayReconnect):
		return "requested"
	case errors.Is(err, errInvalidSession):
		return "invalid_session"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), websocket.IsCloseError(errors.Unwrap(err), websocket.CloseAbnormalClosure):
		return "eof"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		return "timeout"
	default:
		return "other"
	}
}

func (a *Adapter) logReconnect(r reconnectState, event, reason string, wait time.Duration) {
	a.logf("gateway %s stage=%s reason=%s dials=%d dial_failures=%d handshakes=%d handshake_failures=%d auth_failures=%d disconnects=%d retries=%d consecutive=%d outage_ms=%d recoveries=%d backoff_ms=%d",
		event, r.stage, reason, r.dials, r.dialFailures, r.handshakes, r.handshakeFailures, r.authFailures, r.disconnects, r.retries, r.consecutive, time.Since(r.since).Milliseconds(), r.recoveries, wait.Milliseconds())
}

func (a *Adapter) markStable(conn *websocket.Conn) {
	a.mu.Lock()
	if a.conn != conn || !a.running || a.retry.consecutive == 0 {
		a.mu.Unlock()
		return
	}
	a.retry.recoveries++
	snapshot := a.retry
	a.retry.consecutive = 0
	a.retry.since = time.Time{}
	a.retry.lastSummary = time.Time{}
	a.retry.expedited = false
	a.mu.Unlock()
	a.logReconnect(snapshot, "recovered", "stable", 0)
}

// Only the current heartbeat may wake the supervisor. A nil source denotes
// an explicit wake during a wait. Signals share one fast retry per outage.
func (a *Adapter) requestReconnect(conn *websocket.Conn) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.conn != conn || !a.running {
		return
	}
	if !a.retry.expedited {
		select {
		case a.reconnectSignal <- struct{}{}:
		default:
		}
	}
	if conn != nil {
		_ = conn.Close()
	}
}

func (a *Adapter) waitBeforeReconnect(ctx context.Context, err error, disconnected bool) bool {
	now := time.Now()
	a.mu.Lock()
	r := &a.retry
	if disconnected {
		r.disconnects++
		r.stage = "stream"
	}
	if r.consecutive == 0 {
		r.since = now
	}
	r.consecutive++
	wait := reconnectDelay(a.cfg.ReconnectWait, r.consecutive)
	// Honor a normal server-requested reconnect promptly. Repeated requests
	// from flapping sockets cannot create an unbounded immediate retry loop.
	if errors.Is(err, errGatewayReconnect) && !r.expedited {
		r.expedited = true
		wait = 0
	}
	report := r.lastSummary.IsZero() || now.Sub(r.lastSummary) >= summaryInterval
	if report {
		r.lastSummary = now
	}
	snapshot := *r
	a.mu.Unlock()
	if report {
		a.logReconnect(snapshot, "retry", failureKind(err), wait)
	}
	if wait == 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	var wake <-chan struct{}
	if !snapshot.expedited {
		wake = a.reconnectSignal
	}
	select {
	case <-ctx.Done():
		return false
	case <-wake:
		a.mu.Lock()
		a.retry.expedited = true
		a.mu.Unlock()
	case <-timer.C:
	}
	return ctx.Err() == nil
}

func (a *Adapter) superviseGateway(ctx context.Context) {
	for ctx.Err() == nil {
		err := a.readLoop(ctx)
		a.closeCurrentConn()
		disconnected := true
		for ctx.Err() == nil && a.waitBeforeReconnect(ctx, err, disconnected) {
			err = a.connectGateway(ctx, true)
			if err == nil {
				break
			}
			disconnected = false
		}
	}
}
