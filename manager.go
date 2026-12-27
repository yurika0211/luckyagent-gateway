package gateway

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	logger "log/slog"
)

// GatewayStats tracks per-gateway statistics.
type GatewayStats struct {
	MessagesSent     int64
	MessagesReceived int64
	Errors           int64
}

// GatewayManager manages multiple platform gateway adapters.
type GatewayManager struct {
	mu       sync.RWMutex
	gateways map[string]Gateway
	stats    map[string]*GatewayStats
	handler  MessageHandler
	busy     map[string]bool
}

// NewGatewayManager creates a new GatewayManager.
func NewGatewayManager() *GatewayManager {
	return &GatewayManager{
		gateways: make(map[string]Gateway),
		stats:    make(map[string]*GatewayStats),
		busy:     make(map[string]bool),
	}
}

// Register adds a gateway adapter to the manager.
func (gm *GatewayManager) Register(gw Gateway) error {
	name := gw.Name()
	gm.mu.Lock()
	defer gm.mu.Unlock()
	if _, exists := gm.gateways[name]; exists {
		return fmt.Errorf("gateway %q already registered", name)
	}

	gm.gateways[name] = gw
	gm.stats[name] = &GatewayStats{}
	logger.Info("gateway registered", "name", name)
	return nil
}

// A batch's counters identify the registration that was present when the
// snapshot was taken. Reusing a name allocates new counters. A callback may
// reenter the registry, so never wait for an operation on the same adapter.
func (gm *GatewayManager) reserve(name string, expected *GatewayStats) (Gateway, error) {
	gm.mu.Lock()
	defer gm.mu.Unlock()
	gw, ok := gm.gateways[name]
	if !ok {
		return nil, fmt.Errorf("gateway %q not found", name)
	}
	if expected != nil && expected != gm.stats[name] {
		return nil, fmt.Errorf("gateway %q registration changed", name)
	}
	if gm.busy[name] {
		return nil, fmt.Errorf("gateway %q lifecycle change in progress", name)
	}
	gm.busy[name] = true
	return gw, nil
}
func (gm *GatewayManager) release(name string, remove bool) {
	gm.mu.Lock()
	defer gm.mu.Unlock()
	delete(gm.busy, name)
	if remove {
		delete(gm.gateways, name)
		delete(gm.stats, name)
	}
}

// Unregister removes a gateway only after a successful stop.
func (gm *GatewayManager) Unregister(name string) error {
	gw, err := gm.reserve(name, nil)
	if err != nil {
		return err
	}
	remove := false
	defer func() { gm.release(name, remove) }()
	if gw.IsRunning() {
		if err := gw.Stop(); err != nil {
			return fmt.Errorf("stop gateway %q: %w", name, err)
		}
	}
	remove = true
	logger.Info("gateway unregistered", "name", name)
	return nil
}

// OnMessage registers the handler that is called when any gateway receives a message.
func (gm *GatewayManager) OnMessage(handler MessageHandler) {
	gm.mu.Lock()
	defer gm.mu.Unlock()
	gm.handler = handler
	logger.Debug("gateway message handler updated")
}

// handleMessage is called by gateways when they receive a message.
func (gm *GatewayManager) handleMessage(ctx context.Context, gwName string, msg *Message) error {
	gm.mu.RLock()
	stats, ok := gm.stats[gwName]
	gm.mu.RUnlock()

	if ok {
		atomic.AddInt64(&stats.MessagesReceived, 1)
	}

	gm.mu.RLock()
	handler := gm.handler
	gm.mu.RUnlock()

	if handler == nil {
		logger.Debug("gateway message dropped: no handler", "gateway", gwName)
		return nil
	}

	if msg != nil {
		logger.Info("gateway message received",
			"gateway", gwName,
			"chat_id", msg.Chat.ID,
			"chat_type", msg.Chat.Type.String(),
			"sender_id", msg.Sender.ID,
			"is_command", msg.IsCommand,
			"text_len", len(msg.Text),
		)
	}

	err := handler(ctx, msg)
	if err != nil {
		logger.Warn("gateway message handler failed", "gateway", gwName, "error", err)
	}
	return err
}

// RecordSent increments the sent counter for a gateway.
func (gm *GatewayManager) RecordSent(gwName string) {
	gm.mu.RLock()
	stats, ok := gm.stats[gwName]
	gm.mu.RUnlock()

	if ok {
		atomic.AddInt64(&stats.MessagesSent, 1)
	}
	logger.Debug("gateway sent counter updated", "gateway", gwName)
}

// RecordError increments the error counter for a gateway.
func (gm *GatewayManager) RecordError(gwName string) {
	gm.mu.RLock()
	stats, ok := gm.stats[gwName]
	gm.mu.RUnlock()

	if ok {
		atomic.AddInt64(&stats.Errors, 1)
	}
	logger.Warn("gateway error counter updated", "gateway", gwName)
}

// StartAll starts the registrations in the initial snapshot. Existing
// adapters stay live when a later start fails.
func (gm *GatewayManager) StartAll(ctx context.Context) error {
	for _, entry := range gm.snapshot() {
		if err := gm.start(ctx, entry.name, entry.counters); err != nil {
			return fmt.Errorf("start gateway %q: %w", entry.name, err)
		}
	}
	return nil
}

// Start starts a specific gateway by name.
func (gm *GatewayManager) Start(ctx context.Context, name string) error {
	return gm.start(ctx, name, nil)
}
func (gm *GatewayManager) start(ctx context.Context, name string, expected *GatewayStats) error {
	gw, err := gm.reserve(name, expected)
	if err != nil {
		return err
	}
	defer gm.release(name, false)
	if expected != nil && gw.IsRunning() {
		return nil
	}
	logger.Info("gateway starting", "name", name)
	if err := gw.Start(ctx); err != nil {
		logger.Error("gateway start failed", "name", name, "error", err)
		return err
	}
	logger.Info("gateway started", "name", name)
	return nil
}

// StopAll attempts every registration even when an adapter fails.
func (gm *GatewayManager) StopAll() error {
	var firstErr error
	for _, entry := range gm.snapshot() {
		if err := gm.stop(entry.name, entry.counters); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("stop gateway %q: %w", entry.name, err)
		}
	}
	return firstErr
}

// Stop stops a specific gateway by name.
func (gm *GatewayManager) Stop(name string) error { return gm.stop(name, nil) }
func (gm *GatewayManager) stop(name string, expected *GatewayStats) error {
	gw, err := gm.reserve(name, expected)
	if err != nil {
		return err
	}
	defer gm.release(name, false)
	if expected != nil && !gw.IsRunning() {
		return nil
	}
	logger.Info("gateway stopping", "name", name)
	if err := gw.Stop(); err != nil {
		logger.Error("gateway stop failed", "name", name, "error", err)
		return err
	}
	logger.Info("gateway stopped", "name", name)
	return nil
}

// Get returns a gateway by name.
func (gm *GatewayManager) Get(name string) (Gateway, bool) {
	gm.mu.RLock()
	defer gm.mu.RUnlock()
	gw, ok := gm.gateways[name]
	return gw, ok
}

// List returns the names of all registered gateways.
func (gm *GatewayManager) List() []string {
	gm.mu.RLock()
	defer gm.mu.RUnlock()

	names := make([]string, 0, len(gm.gateways))
	for name := range gm.gateways {
		names = append(names, name)
	}
	return names
}

// Stats returns the statistics for a specific gateway.
func (gm *GatewayManager) Stats(name string) (GatewayStats, bool) {
	gm.mu.RLock()
	stats, ok := gm.stats[name]
	gm.mu.RUnlock()

	if !ok {
		return GatewayStats{}, false
	}

	return GatewayStats{
		MessagesSent:     atomic.LoadInt64(&stats.MessagesSent),
		MessagesReceived: atomic.LoadInt64(&stats.MessagesReceived),
		Errors:           atomic.LoadInt64(&stats.Errors),
	}, true
}

// AllStats returns statistics for all gateways.
func (gm *GatewayManager) AllStats() map[string]GatewayStats {
	gm.mu.RLock()
	defer gm.mu.RUnlock()

	result := make(map[string]GatewayStats, len(gm.stats))
	for name, stats := range gm.stats {
		result[name] = GatewayStats{
			MessagesSent:     atomic.LoadInt64(&stats.MessagesSent),
			MessagesReceived: atomic.LoadInt64(&stats.MessagesReceived),
			Errors:           atomic.LoadInt64(&stats.Errors),
		}
	}
	return result
}

// IsRunning returns whether the manager has started gateways.
func (gm *GatewayManager) IsRunning() bool {
	for _, entry := range gm.snapshot() {
		if entry.gateway.IsRunning() {
			return true
		}
	}
	return false
}

// GatewayStatus represents the status of a single gateway.
type GatewayStatus struct {
	Name    string       `json:"name"`
	Running bool         `json:"running"`
	Stats   GatewayStats `json:"stats"`
}

type gatewaySnapshot struct {
	name     string
	gateway  Gateway
	counters *GatewayStats
}

func (gm *GatewayManager) snapshot() []gatewaySnapshot {
	gm.mu.RLock()
	defer gm.mu.RUnlock()
	snapshots := make([]gatewaySnapshot, 0, len(gm.gateways))
	for name, gw := range gm.gateways {
		snapshots = append(snapshots, gatewaySnapshot{name, gw, gm.stats[name]})
	}
	return snapshots
}

// Status returns the status of all gateways.
func (gm *GatewayManager) Status() []GatewayStatus {
	snapshots := gm.snapshot()

	// Do not call adapter methods while holding the manager lock. Besides
	// reducing lock contention, this avoids the nested-RLock deadlock that the
	// old implementation could trigger when a writer was queued.
	statuses := make([]GatewayStatus, 0, len(snapshots))
	for _, snapshot := range snapshots {
		stats := GatewayStats{}
		if counters := snapshot.counters; counters != nil {
			stats = GatewayStats{
				MessagesSent:     atomic.LoadInt64(&counters.MessagesSent),
				MessagesReceived: atomic.LoadInt64(&counters.MessagesReceived),
				Errors:           atomic.LoadInt64(&counters.Errors),
			}
		}
		statuses = append(statuses, GatewayStatus{
			Name:    snapshot.name,
			Running: snapshot.gateway.IsRunning(),
			Stats:   stats,
		})
	}
	return statuses
}
