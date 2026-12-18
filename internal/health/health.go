// Package health runs each configured server's full pipeline check —
// reachable, signed in, can read a real video file (see
// backend.Backend.CheckHealth) — in the background and on demand, and
// stores the result on the server for Setup, Health and GET /servers.
//
// Added 2026-12-16 after a real incident: a stale Plex sign-in broke
// every capture while Setup still said "reachable", because nothing
// ever tested more than "the server answers". A capture is the most
// expensive way to find that out; this finds it first.
package health

import (
	"context"
	"log/slog"
	"time"

	"github.com/sreenathkc/cliphanger/internal/backend"
	"github.com/sreenathkc/cliphanger/internal/model"
	"github.com/sreenathkc/cliphanger/internal/store"
)

// Interval between background checks. Each check is a handful of tiny
// requests per server (one of them reads 1 KiB of a video file), so
// this is cheap; 45 minutes is often enough that a broken sign-in is
// usually spotted before someone next asks for a capture, without
// keeping a NAS's disks from ever spinning down.
const Interval = 45 * time.Minute

// startupDelay lets the HTTP server and queue come up first, and gives
// a media server that boots alongside ClipHanger (same NAS) a moment.
const startupDelay = 20 * time.Second

// checkTimeout bounds one server's whole check.
const checkTimeout = 60 * time.Second

type Monitor struct {
	store    *store.Store
	registry *backend.Registry
	logger   *slog.Logger
}

func New(st *store.Store, registry *backend.Registry, logger *slog.Logger) *Monitor {
	return &Monitor{store: st, registry: registry, logger: logger}
}

// Run checks every server shortly after startup and then every
// Interval until ctx is cancelled.
func (m *Monitor) Run(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(startupDelay):
	}
	m.CheckAll(ctx)
	ticker := time.NewTicker(Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.CheckAll(ctx)
		}
	}
}

// CheckAll checks every configured server, one at a time.
func (m *Monitor) CheckAll(ctx context.Context) {
	for _, srv := range m.store.ListServers() {
		if ctx.Err() != nil {
			return
		}
		m.Check(ctx, srv)
	}
}

// Check runs one server's full check, stores the result and returns
// it. Used by the Setup page's "Test connection" too.
func (m *Monitor) Check(ctx context.Context, srv model.Server) model.ServerHealth {
	be, err := m.registry.For(srv.Kind)
	if err != nil {
		h := model.ServerHealth{Problem: backend.ProblemOther, Message: err.Error(), CheckedAt: time.Now().UTC()}
		_ = m.store.RecordServerHealth(srv.ID, h)
		return h
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	h := be.CheckHealth(ctx, srv)
	if err := m.store.RecordServerHealth(srv.ID, h); err != nil {
		m.logger.Error("storing server health", "serverId", srv.ID, "error", err)
	}
	if h.OK() {
		m.logger.Info("server health check passed", "serverId", srv.ID, "name", srv.Name)
	} else {
		m.logger.Warn("server health check failed", "serverId", srv.ID, "name", srv.Name, "problem", h.Problem, "message", h.Message)
	}
	return h
}
