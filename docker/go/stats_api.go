package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"
)

// One snapshot serves every time range. Reads never touch the live Redis counters.
type statsAPIHandler struct {
	object  statsStorage
	cfg     statsSettings
	now     func() time.Time
	mu      sync.Mutex
	cached  *statsMetadata
	expires time.Time
	lastErr error
}

func (h *statsAPIHandler) snapshot(ctx context.Context) (*statsMetadata, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now().UTC()
	if now.Before(h.expires) {
		return h.cached, h.lastErr
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, _, err := h.object.load(ctx)
	var m *statsMetadata
	if err == nil && raw != nil {
		m, err = decodeStatsMetadata(raw)
	}
	if err == nil && h.cached != nil && (m == nil || m.Stats.Through < h.cached.Stats.Through || m.UpdatedAt.Before(h.cached.UpdatedAt)) {
		err = errors.New("statistics archive missing or rolled back")
	}
	if ctx.Err() == context.Canceled {
		return h.cached, ctx.Err()
	}
	h.expires = now.Add(h.cfg.cache)
	h.lastErr = err
	if err == nil {
		h.cached = m
	} else {
		log.Printf("Stats archive unavailable: %v", err)
	}
	if (err != nil || m == nil) && h.cfg.cache > time.Minute {
		h.expires = now.Add(time.Minute)
	}
	return h.cached, err
}

func (h *statsAPIHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", http.MethodGet)
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !h.cfg.enabled {
		http.NotFound(w, r)
		return
	}
	days, err := parseStatsDays(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	m, err := h.snapshot(r.Context())
	if m == nil {
		if err != nil {
			http.Error(w, "Statistics archive unavailable", http.StatusServiceUnavailable)
		} else {
			w.WriteHeader(http.StatusNoContent)
		}
		return
	}
	response := buildStatsResponse(m, days, h.cfg.history)
	response.Stale = err != nil
	writeStatsJSON(w, response)
}

func buildStatsResponse(m *statsMetadata, days, history int) statsResponse {
	all := days == 0
	if all {
		days = history
	}
	to, _ := time.Parse(time.DateOnly, m.Stats.Through)
	from := to.AddDate(0, 0, 1-days)
	response := statsResponse{From: from.Format(time.DateOnly), To: m.Stats.Through, Days: days, UpdatedAt: m.UpdatedAt.UTC().Format(time.RFC3339), Daily: make([]dailyStats, 0, days)}
	for date := from; !date.After(to); date = date.AddDate(0, 0, 1) {
		day := date.Format(time.DateOnly)
		counters := m.Stats.Daily[day]
		response.Daily = append(response.Daily, dailyStats{Date: day, statsCounters: counters})
		response.Totals.add(counters)
	}
	if all {
		response.Totals = m.Stats.Totals
	}
	return response
}
