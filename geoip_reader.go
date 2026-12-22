package main

import (
	"context"
	"io"
	"net/netip"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// The service's side of the country database: it holds the installed file in
// memory and follows the updater's replacements. See geoip.go.

const (
	countryPollInterval = time.Minute
	countryOldAfter     = 90 * 24 * time.Hour
)

// countryIdentity tells one installed file from the next without reading it.
type countryIdentity struct {
	device, inode uint64
	size, mtime   int64
}

type countryReader struct {
	path     string
	interval time.Duration
	db       atomic.Pointer[countryDB]
	// Replaced by tests, before start.
	now  func() time.Time
	read func(io.Reader) ([]byte, error)
	find func(*countryDB, netip.Addr) string

	// Owned by load, which runs on one goroutine at a time.
	loaded, rejected countryIdentity
	failing          bool

	cancel context.CancelFunc
	done   chan struct{}
}

func newCountryReader(path string) *countryReader {
	return &countryReader{path: path, interval: countryPollInterval, now: time.Now, read: io.ReadAll, find: (*countryDB).country}
}

// lookup takes what clientIP answers; "unknown" has no country.
func (c *countryReader) lookup(ip string) string {
	addr, err := netip.ParseAddr(ip)
	db := c.db.Load()
	if err != nil || db == nil {
		return ""
	}
	// A visit event holds no memory but its own.
	return strings.Clone(c.find(db, addr))
}

// status is what server_info says about new visits. A nil reader is header mode.
func (c *countryReader) status() map[string]any {
	out := map[string]any{"source": "header", "database_date": nil, "database_old": false}
	if c == nil {
		return out
	}
	out["source"] = "dbip"
	if db := c.db.Load(); db != nil {
		out["database_date"] = db.built.Format(time.DateOnly)
		out["database_old"] = c.now().Sub(db.built) > countryOldAfter
	}
	return out
}

// start loads before it returns, so that the first visits after a restart are
// not recorded without a country. A failure never stops the service.
func (c *countryReader) start() {
	c.load()
	ctx, cancel := context.WithCancel(context.Background())
	c.cancel, c.done = cancel, make(chan struct{})
	go func() {
		defer close(c.done)
		t := time.NewTicker(c.interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				c.load()
			}
		}
	}()
}

func (c *countryReader) close() {
	c.cancel()
	<-c.done
}

// load installs a changed file. Any failure keeps the database in memory. Only
// a file whose content was refused is remembered: open, stat and read errors
// can pass without the file changing.
func (c *countryReader) load() {
	f, info, err := openCountryFile(c.path)
	if err != nil {
		c.fail("could not open the country database")
		return
	}
	defer f.Close()
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		c.fail("could not read the country database")
		return
	}
	id := countryIdentity{uint64(st.Dev), uint64(st.Ino), info.Size(), info.ModTime().UnixNano()}
	switch {
	case c.db.Load() != nil && id == c.loaded:
		c.failing = false
		return
	case id == c.rejected:
		return
	}
	// One byte over the limit is enough for parseCountryDB to refuse it.
	data, err := c.read(io.LimitReader(f, countryDBMaxBytes+1))
	if err != nil {
		c.fail("could not read the country database")
		return
	}
	db, err := parseCountryDB(data)
	if err != nil {
		// Once per file, also when an earlier failure was logged.
		c.rejected, c.failing = id, false
		c.fail("the country database is not valid")
		return
	}
	c.db.Store(db)
	c.loaded, c.rejected, c.failing = id, countryIdentity{}, false
}

// fail logs the first failure of a streak only, because load runs every minute.
func (c *countryReader) fail(problem string) {
	if !c.failing {
		c.failing = true
		auditLine("geoip", 500, "", "", problem)
	}
}
