/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package main

import (
	"log/slog"
	"sync"
)

// hub fans MigrationRun watch events out to every connected SSE
// client. PRD §6.5: the backend holds one shared K8s watch and
// multiplexes via SSE. This is the multiplexing primitive.
//
// Per-client buffer is small and lossy by design. If a slow client
// can't keep up, we drop messages for that client rather than slow
// the whole hub. Operators care about the latest state, not the
// complete history.
type hub struct {
	logger *slog.Logger

	mu      sync.Mutex
	clients map[chan watchEvent]struct{}
}

// watchEvent is the JSON payload pushed to every connected SSE
// client. Keeping it small means the SSE serializer doesn't have to
// duplicate the full CR — clients fetch the CR fresh via /api/...
// when an event names a CR they care about.
type watchEvent struct {
	Type      string `json:"type"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	// Phase is included so a client showing only the runs list can
	// update the row's pill without a follow-up GET.
	Phase string `json:"phase,omitempty"`
}

func newHub(logger *slog.Logger) *hub {
	return &hub{
		logger:  logger,
		clients: make(map[chan watchEvent]struct{}),
	}
}

// subscribe returns a channel that receives every subsequent event
// until unsubscribe is called. The buffer size (8) is enough to ride
// out a watch burst without forcing a slow-client drop.
func (h *hub) subscribe() chan watchEvent {
	ch := make(chan watchEvent, 8)
	h.mu.Lock()
	h.clients[ch] = struct{}{}
	h.mu.Unlock()
	return ch
}

func (h *hub) unsubscribe(ch chan watchEvent) {
	h.mu.Lock()
	if _, ok := h.clients[ch]; ok {
		delete(h.clients, ch)
		close(ch)
	}
	h.mu.Unlock()
}

// publish broadcasts an event to every subscriber non-blockingly.
// Slow clients lose messages; that's acceptable for a "current
// state" UI.
func (h *hub) publish(e watchEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.clients {
		select {
		case ch <- e:
		default:
			// Slow client; skip this event for them.
		}
	}
}

// clientCount is the gauge value for dashboard_sse_clients_current.
func (h *hub) clientCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.clients)
}
