/*
 * driver.go - TeX driver and general file handler
 * Mathgen, Golang port.
 * Copyright (C) 2025-2026 Andrey V.
 *
 * Adapted from mathgen.pl from mathgen (https://thatsmathematics.com/mathgen/).
 * Portions may be copyright (C) Nathaniel Eldredge.
 *
 * This, and the original code, are licensed under GPL 2.
 */
package mathgen

import (
	"archive/zip"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"text/template"
	"time"
)

type OutputMode int

const (
	Raw OutputMode = iota
	Pdf
	Zip
	ZipAll
)

var (
	modeNames = map[OutputMode]string{
		Raw:    "raw",
		Pdf:    "pdf",
		Zip:    "zip",
		ZipAll: "zipall",
	}
	modeNamesFromStr = backMap(modeNames)
)

// flag interface for OutputMode
func (o *OutputMode) String() string {
	mn, ok := modeNames[*o]
	if !ok {
		panic("invalid OutputMode")
	}
	return mn
}
func (o *OutputMode) Set(s string) error {
	m, ok := modeNamesFromStr[s]
	if !ok {
		return fmt.Errorf("invalid OutputMode string: %s", s)
	}
	*o = m
	return nil
}
func ModeNames() []string {
	return slices.Collect(maps.Keys(modeNamesFromStr))
}

type Product int

const (
	Blurb Product = iota
	Article
	Book
)

// generatorCache caches parsed Generators keyed by Product. Each entry carries a
// "last read" timestamp; a background reaper goroutine evicts entries idle longer
// than GeneratorCacheTTL, dropping their reference so the parsed rules and
// compiled regexp become GC-eligible instead of being pinned forever (the
// previous sync.Once behavior).
type generatorCache struct {
	mu     sync.RWMutex
	items  map[Product]*cacheEntry
	ttl    time.Duration
	hits   atomic.Int64
	misses atomic.Int64
	evicts atomic.Int64
}

type cacheEntry struct {
	product Product
	gen     *Generator
	lastUse time.Time // read timestamp; updated on every cache hit
}

func newGeneratorCache(ttl time.Duration) *generatorCache {
	return &generatorCache{
		items: make(map[Product]*cacheEntry),
		ttl:   ttl,
	}
}

// get returns the cached Generator for p and whether it was a hit. On a miss it
// also returns how long build took, so callers can separate generator
// initialization from render time.
func (c *generatorCache) get(p Product, build func() *Generator) (*Generator, bool, time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.items[p]; ok {
		entry.lastUse = time.Now()
		c.hits.Add(1)
		return entry.gen, true, 0
	}
	c.misses.Add(1)
	start := time.Now()
	gen := build()
	buildTime := time.Since(start)
	c.items[p] = &cacheEntry{product: p, gen: gen, lastUse: time.Now()}
	return gen, false, buildTime
}

// reap runs forever, evicting entries idle longer than ttl every interval.
// Entries idle longer than ttl have their reference dropped so the parsed rules
// and compiled regexp become GC-eligible.
func (c *generatorCache) reap(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for range ticker.C {
		c.mu.Lock()
		now := time.Now()
		for p, entry := range c.items {
			if now.Sub(entry.lastUse) > c.ttl {
				delete(c.items, p)
				c.evicts.Add(1)
			}
		}
		c.mu.Unlock()
	}
}

var (
	// GeneratorCacheTTL is how long a parsed Generator may go unread before the
	// reaper evicts it, making its parsed rules/compiled regexp GC-eligible.
	// Configure before the first getGenerator call; the value is read once at
	// cache creation. 0 disables time-based eviction (pre-LRU pin-forever behavior).
	GeneratorCacheTTL = 5 * time.Minute

	// GeneratorCacheReapInterval is how often the reaper goroutine scans for
	// idle entries to evict.
	GeneratorCacheReapInterval = 1 * time.Minute

	productCacheOnce sync.Once
	productCache     *generatorCache

	productStr = map[Product]string{
		Blurb:   "blurb",
		Article: "article",
		Book:    "book",
	}
	productFromStr = backMap(productStr)
	productPretty  = map[Product]Pretty{
		Article: Platex,
		Book:    Platexbook,
		Blurb:   Pnone,
	}
)

type driverError string

func (e driverError) Error() string {
	return string(e)
}

const (
	blurbAndNotRaw            driverError = "product is blurb but output mode isn't raw"
	zipAllAndNotVerboseEnough driverError = "zipAll requires verbosity of verbose or higher"
	cannotProduceOutput       driverError = "don't know what kind of output to produce"
	engineError               driverError = "engine error; check logs"
)

func productCacheInstance() *generatorCache {
	productCacheOnce.Do(func() {
		productCache = newGeneratorCache(GeneratorCacheTTL)
		go productCache.reap(GeneratorCacheReapInterval)
	})
	return productCache
}

// getGenerator lazily builds (and caches) the Generator for product p.
// On a cache miss the generator is rebuilt; on a hit the cached instance is
// returned and its read timestamp refreshed. The cached *Generator is
// read-only after construction, so it is safe to share across callers.
func getGenerator(l *slog.Logger, v Verbosity, fs fs.FS, p Product) (*Generator, bool, time.Duration) {
	return productCacheInstance().get(p, func() *Generator {
		b := NewGeneratorBuilder()
		if l != nil {
			b.Log = l
		}
		b.Verbosity = v
		b.AddBibtexPlaceholder = p != Blurb
		b.FS = fs
		b.InputFilename = "sci" + productStr[p] + ".in"
		return b.Build()
	})
}

// GeneratorCacheStats returns cache hits, misses, and evictions since creation.
func GeneratorCacheStats() (hits, misses, evictions int64) {
	c := productCacheInstance()
	return c.hits.Load(), c.misses.Load(), c.evicts.Load()
}

// flag interface for Product
func (p *Product) String() string {
	pn, ok := productStr[*p]
	if !ok {
		panic("invalid Product")
	}
	return pn
}
func (p *Product) Set(s string) error {
	pv, ok := productFromStr[s]
	if !ok {
		return fmt.Errorf("invalid Product string: %s", s)
	}
	*p = pv
	return nil
}
func ProductNames() []string {
	return slices.Collect(maps.Keys(productFromStr))
}

const (
	defaultMode      = Pdf
	defaultProduct   = Article
	defaultVerbosity = None
	bibName          = "scigenbibfile.bib"
)

var (
	workDir = mustGetWd()
)

type Driver struct {
	Logger    *slog.Logger
	Verbosity Verbosity
	FS        fs.FS
	Product
	OutputMode
	Seed    int64
	Authors []string
	// CacheHit reports whether the most recent GenerateOutput call found the
	// parsed generator in the product cache. False means it was built during
	// that call.
	CacheHit bool
	// GeneratorBuildTime is how long the most recent GenerateOutput call spent
	// building the parsed generator; zero when CacheHit is true.
	GeneratorBuildTime time.Duration
}

func NewDriver() *Driver {
	return &Driver{
		Product:    defaultProduct,
		OutputMode: defaultMode,
		Verbosity:  defaultVerbosity,
	}
}

func (d *Driver) SetLogger(l *slog.Logger) {
	d.Logger = l
}

func (d *Driver) SetVerbosity(v Verbosity) {
	d.Verbosity = v
}

func generateReadmeText(p Product, name string) (string, error) {
	var b strings.Builder
	switch p {
	case Article:
		t := template.Must(template.New("tArticle").Parse(
			`To recompile this file, run:

pdflatex {{.}}
bibtex {{.}}
pdflatex {{.}}
pdflatex {{.}}

You need the following packages installed:

AMS-LaTeX
fullpage
mathrsfs
natbib
truncate
`))
		if err := t.Execute(&b, name); err != nil {
			return "", err
		}
	case Book:
		t := template.Must(template.New("tBook").Parse(
			`To recompile this file, run:

pdflatex {{.}}
bibtex {{.}}
makeindex {{.}}.idx
pdflatex {{.}}
pdflatex {{.}}

You need the following packages installed:

AMS-LaTeX
geometry
mathrsfs
natbib
txfonts
hyphenat
textcase
hyperref
truncate
titlesec
makeidx
url
tocbibind

The output is set to 6x9 inch paper and is suitable for lulu.com.
`))
		if err := t.Execute(&b, name); err != nil {
			return "", err
		}
	default:
		unreachable(true, "generateReadmeText should not be executed")
	}
	return b.String(), nil
}

func (d *Driver) checkParams() error {
	if d.Product == Blurb && d.OutputMode != Raw {
		return blurbAndNotRaw
	}
	// ZipAll is useless unless debugging (and also a security hole because logs expose OS details)
	if d.OutputMode == ZipAll && d.Verbosity < Verbose {
		return zipAllAndNotVerboseEnough
	}
	return nil
}

func getWorkDir(seed int64) (string, error) {
	pid := strconv.Itoa(os.Getpid())
	seedS := strconv.FormatInt(seed, 10)
	var err error
	patternBase := []string{"mathgen-go.", pid, "-", seedS, "."}
	mktempPattern := strings.Join(patternBase, "")
	dir, err := os.MkdirTemp(os.TempDir(), mktempPattern)
	if err != nil {
		return "", fmt.Errorf("mkdirtemp: %v", err)
	}
	return dir, nil
}

func makeZip(log *slog.Logger, out io.Writer, seed int64, fNames []string) error {
	seedS := strconv.FormatInt(seed, 10)
	zDir := "mathgen-" + seedS
	zw := zip.NewWriter(out)
	for _, fName := range fNames {
		var err error
		var outF io.Writer
		var inF *os.File
		if log != nil {
			log.Debug("makeZip begin", "file", fName)
		}
		if inF, err = os.Open(fName); err != nil {
			return fmt.Errorf("Zip: OpenInput %s: %w", fName, err)
		}
		zfName := zDir + "/" + filepath.Base(fName)
		if outF, err = zw.Create(zfName); err != nil {
			return fmt.Errorf("Zip: CreateEntry %s: %w", zfName, err)
		}
		if _, err = io.Copy(outF, inF); err != nil {
			return fmt.Errorf("Zip: Copy %s: %w", fName, err)
		}
		if err = inF.Close(); err != nil {
			return fmt.Errorf("Zip: CloseInput %s: %w", fName, err)
		}
	}
	if log != nil {
		log.Debug("makeZip finish")
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("Zip: Close: %w", err)
	}
	return nil
}
func writeToFh(log *slog.Logger, contents string, fh io.Writer) error {
	if log != nil {
		log.Debug("writeToFh", "len", len(contents))
	}
	if _, err := fh.Write([]byte(contents)); err != nil {
		return fmt.Errorf("writeToFh: %w", err)
	}
	return nil
}
func writeToFile(log *slog.Logger, contents, filename string) error {
	if log != nil {
		log.Debug("writeToFile", "file", filename)
	}
	f, err := os.Create(filename)
	if err != nil {
		return fmt.Errorf("writeToFile: open %s: %w", filename, err)
	}
	if err = writeToFh(log, contents, f); err != nil {
		return fmt.Errorf("writeToFile: write %s: %w", filename, err)
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("writeToFile: close %s: %w", filename, err)
	}
	return nil
}

func runApp(log *slog.Logger, dir string, cmd string, a ...string) error {
	if log != nil {
		log.Debug("runApp", "cmd", cmd, "args", a)
	}
	c := exec.Command(cmd, a...)
	c.Dir = dir
	out, err := c.CombinedOutput()
	if err != nil {
		if execErr, ok := err.(*exec.ExitError); ok {
			return fmt.Errorf("%s\n[dir=%s] %s failed: %s", out, dir, c, execErr.Error())
		}
		return err
	}
	return nil
}

// generate output;
// if error occurs prior to output pipe generation, the error item is returned;
// if error occurs during pipe write, the error is propagated through the pipe
func (d *Driver) GenerateOutput() (io.Reader, error) {
	var err error
	if err = d.checkParams(); err != nil {
		return nil, err
	}
	generator, cacheHit, buildTime := getGenerator(d.Logger, d.Verbosity, d.FS, d.Product)
	d.CacheHit = cacheHit
	d.GeneratorBuildTime = buildTime
	if generator == nil {
		return nil, engineError
	}
	worker := generator.NewWorker(d.Seed, d.Authors)
	if worker == nil {
		return nil, engineError
	}
	var log *slog.Logger
	if d.Logger != nil {
		log = d.Logger
	} else {
		handler := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: d.Verbosity.Level()})
		log = slog.New(handler)
	}
	seed := worker.Seed()
	text := worker.GeneratePrettyString(productPretty[d.Product])
	if d.OutputMode == Raw {
		ifh, ofh := io.Pipe()
		go func() {
			e := writeToFh(log, text, ofh)
			ofh.CloseWithError(e)
		}()
		return ifh, nil
	}

	var workDir string
	workDir, err = getWorkDir(seed)
	if err != nil {
		return nil, fmt.Errorf("setupdir: %w", err)
	}
	if log != nil {
		log.Debug("workdir", "dir", workDir)
	}
	defer os.RemoveAll(workDir)
	// for files, remove reliance on workdir by using a wrapper that prepends dir to path
	workFile := func(basename string) string { return filepath.Join(workDir, basename) }
	workFileV := func(basenames ...string) []string {
		ret := make([]string, len(basenames))
		for i, bn := range basenames {
			ret[i] = filepath.Join(workDir, bn)
		}
		return ret
	}
	basename := "mathgen-" + strconv.FormatInt(seed, 10)

	if err = writeToFile(log, text, workFile(basename+".tex")); err != nil {
		return nil, err
	}
	bibText := worker.GenerateBibtex(text)
	if err = writeToFile(log, bibText, workFile(bibName)); err != nil {
		return nil, err
	}
	if err = runApp(log, workDir, "pdflatex", "-halt-on-error", basename); err != nil {
		return nil, err
	}
	if err = runApp(log, workDir, "bibtex", basename); err != nil {
		return nil, err
	}
	if d.Product == Book {
		if err = runApp(log, workDir, "makeindex", basename+".idx"); err != nil {
			return nil, err
		}
	}
	if err = runApp(log, workDir, "pdflatex", "-halt-on-error", basename); err != nil {
		return nil, err
	}
	if err = runApp(log, workDir, "pdflatex", "-halt-on-error", basename); err != nil {
		return nil, err
	}
	var readmeText string
	if readmeText, err = generateReadmeText(d.Product, basename); err != nil {
		return nil, fmt.Errorf("generateReadmeText: %w", err)
	}
	if err = writeToFile(log, readmeText, workFile("README")); err != nil {
		return nil, err
	}

	if d.OutputMode == Pdf {
		var ret io.Reader
		ret, err = os.Open(workFile(basename + ".pdf"))
		return ret, err
	}
	// make a list of files to populate the zip file with
	// for Zip, this will be ${workDir}/(${basename}.tex,${basename}.pdf,${bibname},README)
	// for ZipAll, this will be ${workDir}/*
	var zipFiles []string
	switch d.OutputMode {
	case Zip:
		zipFiles = workFileV(basename+".tex", basename+".pdf", bibName, "README")
	case ZipAll:
		zipFiles, err = filepath.Glob(workFile("*"))
		if err != nil {
			return nil, fmt.Errorf("glob: %w", err)
		}
	default:
		return nil, cannotProduceOutput
	}
	zipName := workFile("out.zip")
	var zipFh *os.File
	zipFh, err = os.Create(zipName)
	if err != nil {
		return nil, fmt.Errorf("zipopen: %w", err)
	}
	err = makeZip(log, zipFh, seed, zipFiles)
	if err != nil {
		return nil, fmt.Errorf("zip: %w", err)
	}
	zipFh.Close()
	return os.Open(zipName)
}
