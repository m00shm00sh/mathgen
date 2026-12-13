/*
 * latency.go - bounded latency sample windows and percentile summaries
 * Mathgen, Golang port.
 * Copyright (C) 2026 Andrey V.
 *
 * This, and the original code, are licensed under GPL 2.
 */
package latency

import (
	"slices"
	"sync"
	"time"
)

// Window keeps the most recent durations of one latency class in a bounded
// ring buffer. Memory use is constant regardless of uptime.
type Window struct {
	mu   sync.Mutex
	buf  []time.Duration
	next int
}

// NewWindow creates a Window retaining at most size samples.
func NewWindow(size int) *Window {
	if size <= 0 {
		panic("latency: window size must be positive")
	}
	return &Window{buf: make([]time.Duration, 0, size)}
}

// Add records d, evicting the oldest sample once the window is full.
func (w *Window) Add(d time.Duration) {
	w.mu.Lock()
	if len(w.buf) < cap(w.buf) {
		w.buf = append(w.buf, d)
	} else {
		w.buf[w.next] = d
		w.next = (w.next + 1) % cap(w.buf)
	}
	w.mu.Unlock()
}

// Snapshot returns the current samples sorted in ascending order.
func (w *Window) Snapshot() []time.Duration {
	w.mu.Lock()
	s := slices.Clone(w.buf)
	w.mu.Unlock()
	slices.Sort(s)
	return s
}

// Percentile returns the nearest-rank pth percentile (0 < p <= 100) of sorted
// samples, or 0 for an empty slice. Note that p99 equals the maximum until the
// window holds at least 100 samples.
func Percentile(sorted []time.Duration, p int) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := (p*len(sorted)+99)/100 - 1
	if idx < 0 {
		idx = 0
	} else if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

// Summary is a JSON-friendly percentile summary of a Window.
type Summary struct {
	P50Ms   float64 `json:"p50_ms"`
	P99Ms   float64 `json:"p99_ms"`
	Samples int     `json:"samples"`
}

// Summarize computes a Summary of the window's current samples.
func Summarize(w *Window) Summary {
	samples := w.Snapshot()
	if len(samples) == 0 {
		return Summary{}
	}
	return Summary{
		P50Ms:   milliseconds(Percentile(samples, 50)),
		P99Ms:   milliseconds(Percentile(samples, 99)),
		Samples: len(samples),
	}
}

func milliseconds(d time.Duration) float64 {
	return float64(d.Round(time.Microsecond)) / float64(time.Millisecond)
}
