/*
 * http.go - http frontend
 * Mathgen, Golang port.
 * Copyright (C) 2025-2026 Andrey V.
 *
 * Adapted from mathgen.pl from mathgen (https://thatsmathematics.com/mathgen/).
 * Portions may be copyright (C) Nathaniel Eldredge.
 *
 * This, and the original code, are licensed under GPL 2.
 */
package main

import (
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"text/template"
	"time"

	"github.com/joho/godotenv"

	"github.com/m00shm00sh/mathgen/mathgen"
	"github.com/m00shm00sh/mathgen/mathgen/latency"
)

func writePlaintext(s string, w http.ResponseWriter) {
	w.WriteHeader(200)
	io.WriteString(w, s)
}
func writeJson(v any, w http.ResponseWriter) {
	data, err := json.Marshal(v)
	if err != nil {
		write500(err, w)
		return
	}
	w.Header().Set("Content-type", "application/json")
	w.WriteHeader(200)
	w.Write(data)
}
func write400(e error, w http.ResponseWriter) {
	w.WriteHeader(400)
	io.WriteString(w, e.Error())
}
func write429(s string, w http.ResponseWriter) {
	w.WriteHeader(429)
	io.WriteString(w, s)
}
func write500(e error, w http.ResponseWriter) {
	w.WriteHeader(500)
	io.WriteString(w, e.Error())
}

var (
	mode2mime = map[mathgen.OutputMode]string{
		mathgen.Raw: "text/plain",
		mathgen.Pdf: "application/pdf",
		mathgen.Zip: "application/zip",
	}
	concurrentRenderCount atomic.Int32
	completedRenderCount  atomic.Int32
	rateLimit             int32
)

//go:embed sci*.in
var sciRules embed.FS

func renderFactory(p mathgen.Product, m mathgen.OutputMode) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		if rateLimit > 0 && concurrentRenderCount.Load() >= rateLimit {
			write429("rate limit exceeded", w)
			return
		}
		qs := r.URL.Query()
		authors := qs["author"]
		seedS := qs.Get("seed")
		if seedS == "" {
			seedS = "0"
		}
		d := mathgen.NewDriver()
		d.FS = sciRules
		d.Product = p
		d.OutputMode = m
		d.Authors = authors
		if seed, e := strconv.ParseInt(seedS, 10, 64); e != nil {
			write400(fmt.Errorf("decoding seed: %w", e), w)
			return
		} else {
			d.Seed = seed
		}
		concurrentRenderCount.Add(1)
		defer concurrentRenderCount.Add(-1)
		start := time.Now()
		fh, e := d.GenerateOutput()
		if e != nil {
			write500(fmt.Errorf("render: %w", e), w)
			return
		}
		w.Header().Set("Content-type", mode2mime[m])
		w.WriteHeader(200)
		io.Copy(w, fh) // ignore errors and don't bother logging bytes sent
		completedRenderCount.Add(1)
		recordRenderDuration(p, !d.CacheHit, time.Since(start), d.GeneratorBuildTime)
	}
}

// durationWindowSize is how many recent samples each latency class retains.
const durationWindowSize = 1024

// productDurationT holds per-product render latencies, split by whether the
// parsed generator had to be built during the request (cold) or came from the
// cache (warm). cold_build isolates generator initialization from the render:
// warm renders can still be skewed by TeX Live's own filesystem caching, which
// is outside our control.
type productDurationT struct {
	Warm      latency.Summary `json:"warm"`
	Cold      latency.Summary `json:"cold"`
	ColdBuild latency.Summary `json:"cold_build"`
}

type productDurations struct {
	warm      *latency.Window
	cold      *latency.Window
	coldBuild *latency.Window
}

func newProductDurations() *productDurations {
	return &productDurations{
		warm:      latency.NewWindow(durationWindowSize),
		cold:      latency.NewWindow(durationWindowSize),
		coldBuild: latency.NewWindow(durationWindowSize),
	}
}

var productDurationStats = map[mathgen.Product]*productDurations{
	mathgen.Blurb:   newProductDurations(),
	mathgen.Article: newProductDurations(),
	mathgen.Book:    newProductDurations(),
}

func recordRenderDuration(p mathgen.Product, cold bool, total, build time.Duration) {
	pd, ok := productDurationStats[p]
	if !ok {
		return
	}
	if cold {
		pd.cold.Add(total)
		pd.coldBuild.Add(build)
	} else {
		pd.warm.Add(total)
	}
}

func summarizeProductDurations() map[string]productDurationT {
	durations := make(map[string]productDurationT, len(productDurationStats))
	for p, pd := range productDurationStats {
		durations[p.String()] = productDurationT{
			Warm:      latency.Summarize(pd.warm),
			Cold:      latency.Summarize(pd.cold),
			ColdBuild: latency.Summarize(pd.coldBuild),
		}
	}
	return durations
}

type statsT struct {
	Concurrent  int32                       `json:"concurrent"`
	Completed   int32                       `json:"completed"`
	CacheHits   int64                       `json:"cache_hits"`
	CacheMisses int64                       `json:"cache_misses"`
	CacheEvicts int64                       `json:"cache_evictions"`
	Durations   map[string]productDurationT `json:"durations"`
}

func doStats(w http.ResponseWriter, r *http.Request) {
	k := r.URL.Query().Get("key")
	switch k {
	case "concurrent":
		writePlaintext(strconv.FormatInt(int64(concurrentRenderCount.Load()), 10), w)
	case "completed":
		writePlaintext(strconv.FormatInt(int64(completedRenderCount.Load()), 10), w)
	case "":
		hits, misses, evicts := mathgen.GeneratorCacheStats()
		st := statsT{
			Concurrent:  concurrentRenderCount.Load(),
			Completed:   completedRenderCount.Load(),
			CacheHits:   hits,
			CacheMisses: misses,
			CacheEvicts: evicts,
			Durations:   summarizeProductDurations(),
		}
		writeJson(st, w)
	default:
		write400(errors.New("bad key"), w)
	}
}

// ttlFlag is a flag.Value that records whether the duration was explicitly set,
// so an explicit 0 (disable eviction) is distinguishable from unset (use the
// mathgen default of 5m).
type ttlFlag struct {
	value time.Duration
	set   bool
}

func (f *ttlFlag) Set(s string) error {
	d, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	f.value = d
	f.set = true
	return nil
}

func (f *ttlFlag) String() string { return f.value.String() }

func main() {
	var generatorCacheTTL ttlFlag
	flag.Var(&generatorCacheTTL, "generator-cache-ttl",
		`how long a parsed Generator may go unread before the reaper evicts it
(default 5m; 0 disables time-based eviction)`)
	flag.Parse()
	if generatorCacheTTL.set {
		mathgen.GeneratorCacheTTL = generatorCacheTTL.value
	}
	godotenv.Load()
	if envRatelimit := os.Getenv("RATE_LIMIT"); envRatelimit != "" {
		if rateLimit_, e := strconv.ParseInt(envRatelimit, 10, 31); e != nil {
			panic(fmt.Errorf("read ratelimit: %w", e))
		} else {
			rateLimit = int32(rateLimit_)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		t := template.Must(template.New("html").Parse(
			`<!DOCTYPE html>
<html>
	<head><title>Mathgen: randomly generated math papers</title></head>
	<body>
	<p>
		A port of <a href="https://thatsmathematics.com/mathgen/">Mathgen</a> to Golang.<br/>
		Code available <a href="https://github.com/m00shm00sh/mathgen"/>here</a>.
	</p>
	<h2>Endpoints</h2>
	<table>
	{{range .}}
		<tr><td><a href="{{.Link}}">{{.Link}}</a></td><td>{{.Text}}</td></tr>
	{{end}}
	</table>
	<br/>
	<h2>Query parameters</h2>
	<ul>
		<li><code>author</code>: author name; use FAMOUS_AUTHOR for a random celebrity</li>
	</ul>
	</body>
</html>`))
		var b strings.Builder
		if err := t.Execute(&b, []struct {
			Link string
			Text string
		}{{"/article.pdf", "article (PDF)"},
			{"/article.zip", "article (ZIP sources)"},
			{"/book.pdf", "book (PDF) (please be patient)"},
			{"/book.zip", "book (ZIP sources) (please be patient)"},
			{"/blurb", "blurb (raw text)"},
			{"/stats", "misc statistics"},
		}); err != nil {
			write500(err, w)
		} else {
			writePlaintext(b.String(), w)
		}
	})
	mux.HandleFunc("GET /article.pdf", renderFactory(mathgen.Article, mathgen.Pdf))
	mux.HandleFunc("GET /article.zip", renderFactory(mathgen.Article, mathgen.Zip))
	mux.HandleFunc("GET /book.pdf", renderFactory(mathgen.Book, mathgen.Pdf))
	mux.HandleFunc("GET /book.zip", renderFactory(mathgen.Book, mathgen.Zip))
	mux.HandleFunc("GET /blurb", renderFactory(mathgen.Blurb, mathgen.Raw))
	mux.HandleFunc("GET /stats", doStats)

	s := http.Server{Handler: mux, Addr: ":8080"}
	println("listening on :8080")
	s.ListenAndServe()
}
