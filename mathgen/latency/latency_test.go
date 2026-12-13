/*
 * latency_test.go - tests for latency sample windows and percentile summaries
 * Mathgen, Golang port.
 * Copyright (C) 2026 Andrey V.
 *
 * This, and the original code, are licensed under GPL 2.
 */
package latency

import (
	"slices"
	"testing"
	"time"
)

func TestPercentile(t *testing.T) {
	samples := make([]time.Duration, 100)
	for i := range samples {
		samples[i] = time.Duration(i + 1)
	}
	tests := []struct {
		p    int
		want time.Duration
	}{
		{0, 1},
		{50, 50},
		{95, 95},
		{99, 99},
		{100, 100},
	}
	for _, tt := range tests {
		if got := Percentile(samples, tt.p); got != tt.want {
			t.Errorf("Percentile(p=%d) = %v, want %v", tt.p, got, tt.want)
		}
	}
	if got := Percentile(nil, 99); got != 0 {
		t.Errorf("Percentile(nil) = %v, want 0", got)
	}
}

func TestPercentileSmallSamples(t *testing.T) {
	samples := []time.Duration{3 * time.Second, 1 * time.Second, 2 * time.Second}
	slices.Sort(samples)
	if got := Percentile(samples, 99); got != 3*time.Second {
		t.Errorf("Percentile p99 with 3 samples = %v, want max 3s", got)
	}
	if got := Percentile(samples, 50); got != 2*time.Second {
		t.Errorf("Percentile p50 with 3 samples = %v, want 2s", got)
	}
}

func TestWindowWrap(t *testing.T) {
	w := NewWindow(3)
	for i := 1; i <= 5; i++ {
		w.Add(time.Duration(i) * time.Second)
	}
	got := w.Snapshot()
	want := []time.Duration{3 * time.Second, 4 * time.Second, 5 * time.Second}
	if !slices.Equal(got, want) {
		t.Errorf("Snapshot() = %v, want %v", got, want)
	}
}

func TestSummarize(t *testing.T) {
	w := NewWindow(100)
	for i := 1; i <= 100; i++ {
		w.Add(time.Duration(i) * time.Millisecond)
	}
	got := Summarize(w)
	if got.Samples != 100 {
		t.Errorf("Samples = %d, want 100", got.Samples)
	}
	if got.P50Ms != 50 {
		t.Errorf("P50Ms = %v, want 50", got.P50Ms)
	}
	if got.P99Ms != 99 {
		t.Errorf("P99Ms = %v, want 99", got.P99Ms)
	}
	if empty := Summarize(NewWindow(1)); empty != (Summary{}) {
		t.Errorf("Summarize(empty) = %+v, want zero Summary", empty)
	}
}

func TestWindowConcurrent(t *testing.T) {
	w := NewWindow(64)
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 100; j++ {
				w.Add(time.Duration(j) * time.Microsecond)
				_ = w.Snapshot()
			}
		}()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
	if got := len(w.Snapshot()); got != 64 {
		t.Errorf("window length = %d, want 64", got)
	}
}
