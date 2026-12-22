package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// countryBuilt is the fixture with another build date.
func countryBuilt(t testing.TB, day string) []byte {
	t.Helper()
	when, err := time.Parse(time.DateOnly, day)
	if err != nil {
		t.Fatal(err)
	}
	data := bytes.Clone(countryFixture(t))
	// The key, two control bytes of a uint64, then four bytes of value.
	at := bytes.Index(data, []byte("build_epoch"))
	if at < 0 || data[at+11] != 4 {
		t.Fatal("unexpected metadata")
	}
	binary.BigEndian.PutUint32(data[at+13:], uint32(when.Unix()))
	return data
}

func gzipped(t testing.TB, data []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	if _, err := z.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

type geoipTest struct {
	*geoipUpdater
	t        *testing.T
	clock    time.Time
	requests []string // months asked for
	logged   bytes.Buffer
}

// testUpdater serves what reply returns for a month; nil data is a 404.
func testUpdater(t *testing.T, now string, reply func(http.ResponseWriter, *http.Request, string)) *geoipTest {
	t.Helper()
	g := &geoipTest{t: t}
	var err error
	if g.clock, err = time.Parse(time.RFC3339, now); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		month := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/free/dbip-country-lite-"), ".mmdb.gz")
		if r.UserAgent() != "agent-fileserver" || r.Header.Get("Accept-Encoding") != "" {
			t.Error("unexpected request headers", r.Header)
		}
		g.requests = append(g.requests, month)
		reply(w, r, month)
	}))
	t.Cleanup(server.Close)
	g.geoipUpdater = newGeoipUpdater()
	g.dir, g.baseURL = t.TempDir(), server.URL+"/free/"
	// The production transport, trusting the test server too.
	transport := g.transport.(*http.Transport).Clone()
	transport.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig
	g.transport = transport
	g.now, g.log = func() time.Time { return g.clock }, &g.logged
	return g
}

func serveBytes(data []byte) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, _ *http.Request, _ string) { _, _ = w.Write(data) }
}

// published serves a database for each of the given months and 404 otherwise.
func published(t *testing.T, months ...string) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, r *http.Request, month string) {
		if !slices.Contains(months, month) {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(gzipped(t, countryBuilt(t, month+"-01")))
	}
}

func (g *geoipTest) path() string { return filepath.Join(g.dir, countryDBName) }

func (g *geoipTest) put(data []byte) {
	g.t.Helper()
	if err := os.WriteFile(g.path(), data, 0644); err != nil {
		g.t.Fatal(err)
	}
}

// checkOnce runs one check and returns its log line.
func (g *geoipTest) checkOnce() (result, date, problem string) {
	g.t.Helper()
	g.logged.Reset()
	g.requests = nil
	valid := g.check(context.Background())
	var line map[string]any
	if err := json.Unmarshal(g.logged.Bytes(), &line); err != nil || line["operation"] != "geoip-update" {
		g.t.Fatalf("log %q: %v", g.logged.String(), err)
	}
	day, present := line["database_date"]
	date, _ = day.(string)
	result, _ = line["result"].(string)
	problem, _ = line["error"].(string)
	if !present || valid != (date != "") || (result == "failed") != (problem != "") {
		g.t.Fatalf("inconsistent log line %q", g.logged.String())
	}
	return
}

func (g *geoipTest) expect(result, date, problem string, requests ...string) {
	g.t.Helper()
	r, d, p := g.checkOnce()
	if r != result || d != date || p != problem || !slices.Equal(g.requests, requests) {
		g.t.Fatalf("got %q %q %q %q, want %q %q %q %q", r, d, p, g.requests, result, date, problem, requests)
	}
	entries, _ := os.ReadDir(g.dir)
	for _, e := range entries {
		if countryTemp.MatchString(e.Name()) {
			g.t.Fatal("temporary file left:", e.Name())
		}
	}
}

func TestGeoipUpdateInstallsAndThenRests(t *testing.T) {
	g := testUpdater(t, "2026-03-15T12:00:00Z", published(t, "2026-03"))
	previous := syscall.Umask(0077)
	defer syscall.Umask(previous)
	g.expect("installed", "2026-03-01", "", "2026-03")
	got, err := os.ReadFile(g.path())
	info, statErr := os.Stat(g.path())
	if err != nil || statErr != nil || !bytes.Equal(got, countryFixture(t)) || info.Mode() != 0644 {
		t.Fatal(err, statErr, info.Mode())
	}
	g.expect("current", "2026-03-01", "")
	// A clock that went back does not ask for an older file.
	g.clock = g.clock.AddDate(0, -2, 0)
	g.expect("current", "2026-03-01", "")
}

func TestGeoipUpdatePreviousMonth(t *testing.T) {
	for now, months := range map[string][]string{
		"2026-03-01T00:00:00Z": {"2026-03", "2026-02"},
		"2027-01-01T03:00:00Z": {"2027-01", "2026-12"},
		"2026-03-31T23:59:59Z": {"2026-03", "2026-02"},
		"2026-05-31T12:00:00Z": {"2026-05", "2026-04"},
	} {
		g := testUpdater(t, now, published(t, months[1]))
		g.expect("installed", months[1]+"-01", "", months...)
	}
	g := testUpdater(t, "2026-03-15T00:00:00Z", published(t))
	g.expect("failed", "", "unexpected HTTP status 404", "2026-03", "2026-02")
}

func TestGeoipUpdateKeepsWhatIsInstalled(t *testing.T) {
	old := countryBuilt(t, "2026-02-01")
	g := testUpdater(t, "2026-03-01T01:00:00Z", published(t, "2026-01"))
	g.put(old)
	g.expect("failed", "2026-02-01", "unexpected HTTP status 404", "2026-03")
	if got, _ := os.ReadFile(g.path()); !bytes.Equal(got, old) {
		t.Fatal("installed database changed")
	}
}

func TestGeoipUpdateRefusesBadResponses(t *testing.T) {
	good := gzipped(t, countryFixture(t))
	crc := bytes.Clone(good)
	crc[len(crc)-8] ^= 1
	status := func(code int) func(http.ResponseWriter, *http.Request, string) {
		return func(w http.ResponseWriter, _ *http.Request, _ string) {
			w.WriteHeader(code)
			_, _ = w.Write(good)
		}
	}
	const gz = "download is not a single intact gzip file"
	const invalid = "not a valid DB-IP Lite country database"
	for name, c := range map[string]struct {
		reply   func(http.ResponseWriter, *http.Request, string)
		problem string
		limits  [2]int64
	}{
		"500": {reply: status(500), problem: "unexpected HTTP status 500"},
		"206": {reply: status(206), problem: "unexpected HTTP status 206"},
		"encoded": {reply: func(w http.ResponseWriter, _ *http.Request, _ string) {
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(good)
		}, problem: "response has a content encoding"},
		"compressed size": {reply: serveBytes(good), problem: "download is too large", limits: [2]int64{int64(len(good)) - 1, countryDBMaxBytes}},
		"unpacked size":   {reply: serveBytes(good), problem: "unpacked database is too large", limits: [2]int64{countryGzipMax, int64(len(countryFixture(t))) - 1}},
		"second member":   {reply: serveBytes(append(bytes.Clone(good), good...)), problem: gz},
		"trailing byte":   {reply: serveBytes(append(bytes.Clone(good), 0)), problem: gz},
		"bad CRC":         {reply: serveBytes(crc), problem: gz},
		"truncated":       {reply: serveBytes(good[:len(good)-1]), problem: gz},
		"not gzip":        {reply: serveBytes([]byte("secret page")), problem: gz},
		"short body": {reply: func(w http.ResponseWriter, _ *http.Request, _ string) {
			w.Header().Set("Content-Length", "100000")
			_, _ = w.Write(good)
		}, problem: "download failed"},
		"wrong type": {reply: serveBytes(gzipped(t, bytes.Replace(countryFixture(t), []byte("DBIP-Country-Lite"), []byte("DBIP-Country-Life"), 1))), problem: invalid},
		"old month":  {reply: serveBytes(gzipped(t, countryBuilt(t, "2026-02-28"))), problem: "database is from another month"},
		"next month": {reply: serveBytes(gzipped(t, countryBuilt(t, "2026-04-01"))), problem: "database is from another month"},
		"other year": {reply: serveBytes(gzipped(t, countryBuilt(t, "2025-03-01"))), problem: "database is from another month"},
	} {
		t.Run(name, func(t *testing.T) {
			g := testUpdater(t, "2026-03-15T00:00:00Z", c.reply)
			if c.limits[0] != 0 {
				g.gzipMax, g.unpackMax = c.limits[0], c.limits[1]
			}
			// Only a 404 leads to the previous month.
			g.expect("failed", "", c.problem, "2026-03")
			if _, err := os.Lstat(g.path()); !os.IsNotExist(err) {
				t.Fatal("something was installed", err)
			}
		})
	}
	// The limits themselves are accepted.
	g := testUpdater(t, "2026-03-15T00:00:00Z", serveBytes(good))
	g.gzipMax, g.unpackMax = int64(len(good)), int64(len(countryFixture(t)))
	g.expect("installed", "2026-03-01", "", "2026-03")
}

func TestGeoipUpdateRefusesRedirect(t *testing.T) {
	target := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("redirect was followed")
	}))
	defer target.Close()
	g := testUpdater(t, "2026-03-15T00:00:00Z", func(w http.ResponseWriter, r *http.Request, _ string) {
		http.Redirect(w, r, target.URL+"/x", http.StatusFound)
	})
	g.expect("failed", "", "unexpected HTTP status 302", "2026-03")
}

func TestGeoipUpdateReplacesWhatIsNotADatabase(t *testing.T) {
	for name, setup := range map[string]func(string) error{
		"damaged": func(p string) error { return os.WriteFile(p, []byte("junk"), 0644) },
		"symlink": func(p string) error {
			other := p + ".real"
			if err := os.WriteFile(other, countryBuilt(t, "2026-03-01"), 0644); err != nil {
				return err
			}
			return os.Symlink(other, p)
		},
		"FIFO":      func(p string) error { return syscall.Mkfifo(p, 0644) },
		"directory": func(p string) error { return os.Mkdir(p, 0755) },
		"oversize": func(p string) error {
			if err := os.WriteFile(p, nil, 0644); err != nil {
				return err
			}
			return os.Truncate(p, countryDBMaxBytes+1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := testUpdater(t, "2026-03-15T00:00:00Z", published(t, "2026-03"))
			if err := setup(g.path()); err != nil {
				t.Fatal(err)
			}
			if g.installed() != nil {
				t.Fatal("counts as installed")
			}
			if name == "directory" { // cannot be replaced, and must not crash
				g.expect("failed", "", "could not write the database", "2026-03")
				return
			}
			g.expect("installed", "2026-03-01", "", "2026-03")
		})
	}
}

func TestGeoipUpdateRemovesOnlyItsLeftovers(t *testing.T) {
	g := testUpdater(t, "2026-03-15T00:00:00Z", published(t))
	g.put(countryFixture(t))
	keep := []string{".country-x.tmp", ".country-1.tmp.bak", "country-1.tmp", ".country-.tmp", ".country-2.tmp", ".country-3.tmp", countryDBName}
	for _, name := range append([]string{".country-123.tmp"}, keep[:4]...) {
		if err := os.WriteFile(filepath.Join(g.dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(g.dir, ".country-2.tmp"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(countryDBName, filepath.Join(g.dir, ".country-3.tmp")); err != nil {
		t.Fatal(err)
	}
	g.wait = func(context.Context, time.Duration) bool { return false }
	g.run(context.Background())
	entries, err := os.ReadDir(g.dir)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	slices.Sort(keep)
	if !slices.Equal(left, keep) {
		t.Fatal(left)
	}
}

func TestGeoipUpdateProductionClient(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://proxy.example:8080")
	u := newGeoipUpdater()
	transport, ok := u.transport.(*http.Transport)
	if !ok || transport.Proxy != nil || !transport.DisableCompression || transport.TLSClientConfig != nil {
		t.Fatalf("%+v", u.transport)
	}
	if u.baseURL != "https://download.db-ip.com/free/" || u.dir != "/geoip" ||
		u.gzipMax != 16<<20 || u.unpackMax != 32<<20 {
		t.Fatal(u.baseURL, u.dir, u.gzipMax, u.unpackMax)
	}
	for _, args := range [][]string{{"geoip-update", "https://example.com/"}, {"geoip-update", "--url=x"}} {
		if err := run(args, io.Discard, io.Discard); err == nil || err.Error() != usage {
			t.Fatal(args, err)
		}
	}
}

func TestGeoipUpdateWaits(t *testing.T) {
	available := false
	files := published(t, "2026-03")
	g := testUpdater(t, "2026-03-15T00:00:00Z", func(w http.ResponseWriter, r *http.Request, month string) {
		if !available {
			w.WriteHeader(500)
			return
		}
		files(w, r, month)
	})
	var waits []time.Duration
	g.wait = func(_ context.Context, d time.Duration) bool {
		waits = append(waits, d)
		available = len(waits) >= 7
		return len(waits) < 12
	}
	g.run(context.Background())
	m := time.Minute
	want := []time.Duration{15 * m, 30 * m, 60 * m, 120 * m, 240 * m, 360 * m, 360 * m}
	if len(waits) != 12 || !slices.Equal(waits[:7], want) {
		t.Fatal(waits)
	}
	for _, d := range waits[7:] {
		if d < 24*time.Hour || d >= 25*time.Hour {
			t.Fatal(waits)
		}
	}
}

func TestGeoipUpdateNewMonthWithoutRestart(t *testing.T) {
	g := testUpdater(t, "2026-03-30T00:00:00Z", published(t, "2026-03", "2026-04"))
	turns := 0
	g.wait = func(_ context.Context, d time.Duration) bool {
		g.clock = g.clock.Add(d)
		turns++
		return turns < 4
	}
	g.run(context.Background())
	if db := g.installed(); db == nil || db.built.Month() != time.April ||
		!slices.Equal(g.requests, []string{"2026-03", "2026-04"}) {
		t.Fatal(g.requests, g.logged.String())
	}
}

func TestGeoipUpdateStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	g := testUpdater(t, "2026-03-15T00:00:00Z", func(_ http.ResponseWriter, r *http.Request, _ string) {
		cancel() // in the middle of the download
		<-r.Context().Done()
	})
	g.run(ctx) // returns, and reports no failure
	if g.logged.Len() != 0 {
		t.Fatal(g.logged.String())
	}
	// The real wait ends with the context.
	if newGeoipUpdater().wait(ctx, time.Hour) {
		t.Fatal("waited after cancel")
	}
}
