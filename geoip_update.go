package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// The updater of the local DB-IP Lite database: the only part with a network.
// Its address is a constant, so no setting, argument, proxy variable or
// redirect can point it elsewhere. Error texts are fixed phrases: they never
// repeat what the server sent.

const (
	countryDownloadURL = "https://download.db-ip.com/free/"
	countryGzipMax     = 16 << 20
	countryRetryFirst  = 15 * time.Minute
	countryRetryMax    = 6 * time.Hour
)

// countryTemp is what os.CreateTemp makes of ".country-*.tmp".
var countryTemp = regexp.MustCompile(`^\.country-[0-9]+\.tmp$`)

// The fields are changed only by tests.
type geoipUpdater struct {
	dir, baseURL       string
	transport          http.RoundTripper
	now                func() time.Time
	log                io.Writer
	wait               func(context.Context, time.Duration) bool // false: stop
	gzipMax, unpackMax int64
}

func newGeoipUpdater() *geoipUpdater {
	return &geoipUpdater{
		dir: countryDBDir, baseURL: countryDownloadURL, now: time.Now, log: os.Stderr,
		gzipMax: countryGzipMax, unpackMax: countryDBMaxBytes,
		// Proxy stays nil, and TLS verification is the default.
		transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout: 30 * time.Second, ResponseHeaderTimeout: 30 * time.Second,
			DisableCompression: true, DisableKeepAlives: true, // the next request is a month away
		},
		wait: func(ctx context.Context, d time.Duration) bool {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(d):
				return true
			}
		},
	}
}

// run checks now and then for as long as ctx lives. A failed check never ends
// the process.
func (u *geoipUpdater) run(ctx context.Context) {
	u.removeLeftovers()
	retry := countryRetryFirst
	for ctx.Err() == nil {
		installed := u.check(ctx)
		var pause time.Duration
		if installed {
			pause, retry = 24*time.Hour+rand.N(time.Hour), countryRetryFirst
		} else {
			pause, retry = retry, min(2*retry, countryRetryMax)
		}
		if ctx.Err() != nil || !u.wait(ctx, pause) {
			return
		}
	}
}

// check reports whether a valid database is installed when it is done.
func (u *geoipUpdater) check(ctx context.Context) bool {
	now := u.now().UTC()
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	db := u.installed()
	result, problem := "current", ""
	if db == nil || db.built.Before(month) {
		err := u.update(ctx, month)
		// The month's file appears some hours into the 1st. Last month's is
		// only for an empty volume, so it can never replace a newer one.
		var status httpStatus
		if db == nil && errors.As(err, &status) && status == http.StatusNotFound {
			err = u.update(ctx, month.AddDate(0, -1, 0))
		}
		if ctx.Err() != nil {
			return db != nil // stopped, not failed
		}
		result = "installed"
		if err != nil {
			result, problem = "failed", err.Error()
		}
		// Report what is in place now, whatever happened.
		db = u.installed()
	}
	var date *string
	if db != nil {
		day := db.built.Format(time.DateOnly)
		date = &day
	}
	_ = json.NewEncoder(u.log).Encode(struct {
		Operation string  `json:"operation"`
		Result    string  `json:"result"`
		Date      *string `json:"database_date"`
		Error     string  `json:"error,omitempty"`
	}{"geoip-update", result, date, problem})
	return db != nil
}

// installed is nil for anything that the service would not load.
func (u *geoipUpdater) installed() *countryDB {
	f, _, err := openCountryFile(filepath.Join(u.dir, countryDBName))
	if err != nil {
		return nil
	}
	defer f.Close()
	// One byte over the limit is enough for parseCountryDB to refuse it.
	data, err := io.ReadAll(io.LimitReader(f, countryDBMaxBytes+1))
	if err != nil {
		return nil
	}
	db, err := parseCountryDB(data)
	if err != nil {
		return nil
	}
	return db
}

type httpStatus int

func (s httpStatus) Error() string { return fmt.Sprintf("unexpected HTTP status %d", int(s)) }

// update downloads, checks and installs the database of one month.
func (u *geoipUpdater) update(ctx context.Context, month time.Time) error {
	packed, err := u.download(ctx, u.baseURL+"dbip-country-lite-"+month.Format("2006-01")+".mmdb.gz")
	if err != nil {
		return err
	}
	data, err := u.unpack(packed)
	if err != nil {
		return err
	}
	db, err := parseCountryDB(data)
	if err != nil {
		return err
	}
	if db.built.Format("2006-01") != month.Format("2006-01") {
		return errors.New("database is from another month")
	}
	return u.install(data)
}

func (u *geoipUpdater) download(ctx context.Context, url string) ([]byte, error) {
	failed := errors.New("download failed")
	client := &http.Client{
		Transport: u.transport, Timeout: 5 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, failed
	}
	req.Header.Set("User-Agent", "agent-fileserver")
	resp, err := client.Do(req)
	if err != nil {
		return nil, failed
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, httpStatus(resp.StatusCode)
	}
	if len(resp.Header.Values("Content-Encoding")) != 0 {
		return nil, errors.New("response has a content encoding")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, u.gzipMax+1))
	if err != nil {
		return nil, failed
	}
	if int64(len(data)) > u.gzipMax {
		return nil, errors.New("download is too large")
	}
	return data, nil
}

// unpack accepts exactly one gzip member and nothing after it.
func (u *geoipUpdater) unpack(packed []byte) ([]byte, error) {
	damaged := errors.New("download is not a single intact gzip file")
	// A bytes.Reader is read without look-ahead, so what is left is trailing.
	in := bytes.NewReader(packed)
	z, err := gzip.NewReader(in)
	if err != nil {
		return nil, damaged
	}
	z.Multistream(false)
	// Reading to the end checks the CRC.
	data, err := io.ReadAll(io.LimitReader(z, u.unpackMax+1))
	if int64(len(data)) > u.unpackMax {
		return nil, errors.New("unpacked database is too large")
	}
	if err != nil || in.Len() != 0 {
		return nil, damaged
	}
	return data, nil
}

// install replaces the database in one step, so a reader sees a whole file.
func (u *geoipUpdater) install(data []byte) (err error) {
	defer func() {
		if err != nil {
			err = errors.New("could not write the database")
		}
	}()
	f, err := os.CreateTemp(u.dir, ".country-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // nothing is left to remove after the rename
	defer f.Close()
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Chmod(0644); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(u.dir, countryDBName)); err != nil {
		return err
	}
	dir, err := os.Open(u.dir)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// removeLeftovers deletes the temporary files of an interrupted install.
func (u *geoipUpdater) removeLeftovers() {
	entries, _ := os.ReadDir(u.dir)
	for _, e := range entries {
		if e.Type().IsRegular() && countryTemp.MatchString(e.Name()) {
			_ = os.Remove(filepath.Join(u.dir, e.Name()))
		}
	}
}
