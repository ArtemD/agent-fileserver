package main

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	uaChromeWin = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	uaIPhone    = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1"
	visitToken  = "AAAAAAAAAAAAAAAAAAAAAA"
)

var visitStart = time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)

type visitFixture struct {
	t           *testing.T
	dir, public string
	now         time.Time
	l           *visitLog
	m           manifest
}

// newVisitFixture drives the worker's methods from the test goroutine, so
// nothing needs to wait. Tests of the running worker call start.
func newVisitFixture(t *testing.T) *visitFixture {
	t.Helper()
	root := t.TempDir()
	f := &visitFixture{t: t, dir: filepath.Join(root, "visits"), public: filepath.Join(root, "public"), now: visitStart,
		m: manifest{Token: visitToken, CreatedAt: visitStart.Add(-time.Hour)}}
	f.release(visitToken)
	f.open(true)
	return f
}

// open makes a new log over the same files, as a restart does.
func (f *visitFixture) open(enabled bool) {
	f.t.Helper()
	l, err := newVisitLog(f.dir, f.public, enabled, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	l.now = func() time.Time { return f.now }
	l.free = func() bool { return true }
	l.write = writeUnsynced
	l.mark()
	f.l = l
}

// writeUnsynced spares the many writes of these tests an fsync each. The tests
// about the file itself use writePrivateJSON.
func writeUnsynced(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0600)
}

func (f *visitFixture) file(name, data string) {
	f.t.Helper()
	p := filepath.Join(f.public, name)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *visitFixture) release(token string) { f.file(token+"/"+token+"/index.html", "<p>") }

func (f *visitFixture) event(token string) visitEvent {
	return visitEvent{token: token, root: token, slash: true, at: f.now.UTC().Truncate(time.Second), browser: "Chrome", os: "Windows"}
}

func (f *visitFixture) visit() { f.l.record(f.event(visitToken)) }

func (f *visitFixture) report() visitReport {
	f.t.Helper()
	r, err := f.l.report(f.m, visitMaxStored)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *visitFixture) recordPath(token string) string { return filepath.Join(f.dir, token+".json") }

func exists(path string) bool { _, err := os.Lstat(path); return err == nil }

func visitHeader(kv ...string) http.Header {
	h := http.Header{}
	for i := 0; i < len(kv); i += 2 {
		h.Add(kv[i], kv[i+1])
	}
	return h
}

func TestBrowserAndBotUA(t *testing.T) {
	const webkit = " AppleWebKit/537.36 (KHTML, like Gecko) "
	for _, c := range []struct {
		name, ua, browser, os string
		bot                   bool
	}{
		{"Chrome Windows", uaChromeWin, "Chrome", "Windows", false},
		{"Chrome Android", "Mozilla/5.0 (Linux; Android 10; K)" + webkit + "Chrome/131.0.0.0 Mobile Safari/537.36", "Chrome", "Android", false},
		{"Chrome macOS", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)" + webkit + "Chrome/131.0.0.0 Safari/537.36", "Chrome", "macOS", false},
		{"Chrome iOS", "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/131.0.6778.73 Mobile/15E148 Safari/604.1", "Chrome", "iOS", false},
		{"Safari iPhone", uaIPhone, "Safari", "iOS", false},
		{"Safari Mac", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Safari/605.1.15", "Safari", "macOS", false},
		{"Firefox", "Mozilla/5.0 (X11; Linux x86_64; rv:133.0) Gecko/20100101 Firefox/133.0", "Firefox", "Linux", false},
		{"Edge", uaChromeWin + " Edg/131.0.0.0", "Edge", "Windows", false},
		{"Opera", uaChromeWin + " OPR/115.0.0.0", "Opera", "Windows", false},
		{"Samsung", "Mozilla/5.0 (Linux; Android 10; K)" + webkit + "SamsungBrowser/27.0 Chrome/125.0.0.0 Mobile Safari/537.36", "Samsung Internet", "Android", false},
		{"ChromeOS", "Mozilla/5.0 (X11; CrOS x86_64 14541.0.0)" + webkit + "Chrome/131.0.0.0 Safari/537.36", "Chrome", "ChromeOS", false},
		{"CUBOT phone", "Mozilla/5.0 (Linux; Android 11; CUBOT KINGKONG 5)" + webkit + "Chrome/120.0.0.0 Mobile Safari/537.36", "Chrome", "Android", false},
		{"Slackbot", "Slackbot-LinkExpanding 1.0 (+https://api.slack.com/robots)", "Other", "Other", true},
		{"WhatsApp", "WhatsApp/2.23.20.0 A", "Other", "Other", true},
		{"Discordbot", "Mozilla/5.0 (compatible; Discordbot/2.0; +https://discordapp.com)", "Other", "Other", true},
		{"Facebook", "facebookexternalhit/1.1 (+http://www.facebook.com/externalhit_uatext.php)", "Other", "Other", true},
		{"iMessage", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_11_1) AppleWebKit/601.2.4 (KHTML, like Gecko) Version/9.0.1 Safari/601.2.4 facebookexternalhit/1.1 Facebot Twitterbot/1.0", "Safari", "macOS", true},
		{"Googlebot", "Mozilla/5.0 (compatible; Googlebot/2.1; +http://www.google.com/bot.html)", "Other", "Other", true},
		{"curl", "curl/8.5.0", "Other", "Other", true},
		{"requests", "python-requests/2.32.3", "Other", "Other", true},
		{"Headless", "Mozilla/5.0 (X11; Linux x86_64)" + webkit + "HeadlessChrome/131.0.0.0 Safari/537.36", "Chrome", "Linux", true},
		{"empty", "", "Other", "Other", true},
	} {
		if b, o := parseBrowser(c.ua); b != c.browser || o != c.os || isBotUA(c.ua) != c.bot {
			t.Errorf("%s: %q %q bot=%v", c.name, b, o, isBotUA(c.ua))
		}
	}
}

func TestReferrerAndCountry(t *testing.T) {
	long := strings.Repeat("a", 63) + "."
	for raw, want := range map[string]string{
		"https://News.Example.ORG/path?q=secret#f":          "news.example.org",
		"http://www.example.org:8080/":                      "example.org",
		"https://example.org./":                             "example.org",
		"https://xn--bcher-kva.example/":                    "xn--bcher-kva.example",
		"":                                                  "",
		"example.org/x":                                     "",
		"ftp://example.org/":                                "",
		"android-app://com.example.app":                     "",
		"javascript:alert(1)":                               "",
		"https://user:pw@example.org/":                      "",
		"https://192.0.2.7/":                                "",
		"https://[2001:db8::1]/":                            "",
		"https://2130706433.1/":                             "",
		"https://localhost/":                                "",
		"https://www.localhost/":                            "",
		"https://printer.local/":                            "",
		"https://a.internal/":                               "",
		"https://a.lan/":                                    "",
		"https://a.home/":                                   "",
		"https://a.corp./":                                  "",
		"https://www.com/":                                  "",
		"https://-a.example/":                               "",
		"https://a-.example/":                               "",
		"https://a..example/":                               "",
		"https://a_b.example/":                              "",
		"https://<script>.example/":                         "",
		"https://a b.example/":                              "",
		"https://\u212a.example/":                           "",
		"https://b\u00fccher.example/":                      "",
		"https://" + long + long + long + long + "example/": "",
		"https://" + strings.Repeat("a", 64) + ".example/":  "",
		"https://files.example.com/x":                       "",
		"https://WWW.files.example.com./x":                  "",
		"https://sub.files.example.com/x":                   "sub.files.example.com",
	} {
		for _, own := range []string{"files.example.com", "Files.Example.com:8443"} {
			if got := referrerDomain(raw, own); got != want {
				t.Errorf("referrer %q = %q, want %q", raw, got, want)
			}
		}
	}
	for value, want := range map[string]string{"FI": "FI", "T1": "Tor", "XX": "", "fi": "", "FIN": "", "F1": "", "": "", "<b>": ""} {
		if got := visitCountry(visitHeader("CF-IPCountry", value)); got != want {
			t.Errorf("country %q = %q", value, got)
		}
	}
	if visitCountry(http.Header{}) != "" || visitCountry(visitHeader("CF-IPCountry", "FI", "CF-IPCountry", "SE")) != "" {
		t.Error("absent or repeated country accepted")
	}
}

func TestNewVisitEventRules(t *testing.T) {
	single := manifest{Token: visitToken, OriginalFilename: "report.pdf", Revision: "BBBBBBBBBBBBBBBBBBBBBB"}
	base := []string{"X-Forwarded-Method", "GET", "User-Agent", uaChromeWin}
	for _, c := range []struct {
		name  string
		extra []string
		rel   string
		slash bool
		want  bool
	}{
		{"root", nil, "", true, true},
		{"index", nil, "index.html", false, true},
		{"single file", nil, "report.pdf", false, true},
		{"asset without accept", nil, "app.js", false, false},
		{"root without slash and no accept", nil, "", false, false},
		{"page by accept", []string{"Accept", "text/html,*/*"}, "about.html", false, true},
		{"document", []string{"Sec-Fetch-Dest", "document"}, "about.html", false, true},
		{"image", []string{"Sec-Fetch-Dest", "image", "Accept", "text/html"}, "", true, false},
		{"iframe", []string{"Sec-Fetch-Dest", "iframe"}, "", true, false},
		{"sec-purpose", []string{"Sec-Purpose", "prefetch;prerender"}, "", true, false},
		{"purpose", []string{"Purpose", "Prefetch"}, "", true, false},
		{"x-moz", []string{"X-Moz", "prefetch"}, "", true, false},
		{"first range", []string{"Range", "bytes=0-1023"}, "", true, true},
		{"later range", []string{"Range", "bytes=1024-"}, "", true, false},
		{"suffix range", []string{"Range", "bytes=-500"}, "", true, false},
	} {
		if _, ok := newVisitEvent(visitHeader(append(slices.Clone(base), c.extra...)...), single, c.rel, c.slash, "", visitStart); ok != c.want {
			t.Errorf("%s: %v", c.name, ok)
		}
	}
	for _, method := range []string{"HEAD", "POST", ""} {
		if _, ok := newVisitEvent(visitHeader("X-Forwarded-Method", method), single, "", true, "", visitStart); ok {
			t.Errorf("method %q counted", method)
		}
	}
	e, ok := newVisitEvent(visitHeader("X-Forwarded-Method", "GET", "User-Agent", uaIPhone, "CF-IPCountry", "EE",
		"Referer", "https://www.example.org/p", "X-Forwarded-For", "192.0.2.9"), single, "", true, "files.example.com", visitStart.Add(1500*time.Millisecond).In(time.FixedZone("x", 3600)))
	want := visitEvent{token: visitToken, root: single.contentRoot(), slash: true, at: visitStart.Add(time.Second), country: "EE", browser: "Safari", os: "iOS", referrerHost: "example.org"}
	if !ok || e != want {
		t.Fatalf("%v %+v", ok, e)
	}
	// Without a browser name or fetch metadata it is a bot; with metadata it is not.
	for dest, bot := range map[string]bool{"": true, "document": false} {
		h := visitHeader("X-Forwarded-Method", "GET", "User-Agent", "SomeApp/1.0")
		if dest != "" {
			h.Set("Sec-Fetch-Dest", dest)
		}
		if e, ok := newVisitEvent(h, single, "", true, "", visitStart); !ok || e.bot != bot {
			t.Errorf("dest %q: %v %v", dest, ok, e.bot)
		}
	}
}

func TestVisitServedPaths(t *testing.T) {
	f := newVisitFixture(t)
	in := visitToken + "/" + visitToken + "/"
	f.file(in+"sub/index.html", "s")
	f.file(in+"empty/x.txt", "x")
	f.file(in+"plain", "p")
	f.file(in+"a.py", "p")
	if err := os.Symlink("index.html", filepath.Join(f.public, in, "link.html")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sub", filepath.Join(f.public, in, "linkdir")); err != nil {
		t.Fatal(err)
	}
	check := func(rel string, slash, want bool) {
		t.Helper()
		e := f.event(visitToken)
		e.rel, e.slash = rel, slash
		if got := f.l.served(e); got != want {
			t.Errorf("%q slash=%v: %v", rel, slash, got)
		}
	}
	check("", true, true)
	check("", false, false)
	check("index.html", false, true)
	check("index.html", true, false)
	check("sub", true, true)
	check("sub", false, false)
	check("empty", true, false)
	check("plain", false, true)
	check("plain", true, false)
	check("a.py", false, false)
	check("missing.html", false, false)
	check("route", false, false)
	check("link.html", false, false)
	check("linkdir", true, false)
	check("linkdir/index.html", false, false)
	check("../x", false, false)
	f.file(in+".fserver-spa", "")
	check("route", false, true)
	check("route/deep", true, true)
	check("plain/under", false, true)
	check("missing.js", false, false)
	check("v1.2/route", false, false)
	check("empty", true, false)
	// A revision that an update removed cannot be checked, SPA or not.
	e := f.event(visitToken)
	e.root = visitToken + "/.revisions/BBBBBBBBBBBBBBBBBBBBBB"
	if f.l.served(e) {
		t.Error("removed revision served")
	}
	f.file(e.root+"/"+visitToken+"/index.html", "r")
	if !f.l.served(e) {
		t.Error("revision not served")
	}
	legacy := f.event(visitToken)
	legacy.root = "."
	f.file(visitToken+"/index.html", "r")
	if !f.l.served(legacy) {
		t.Error("legacy tree not served")
	}
}

func TestVisitLimitsAndTotals(t *testing.T) {
	f := newVisitFixture(t)
	f.visit()
	rec := f.l.cache[visitToken].rec
	for range visitMaxStored {
		f.now = f.now.Add(time.Second)
		rec.add(f.event(visitToken))
		rec.prune(f.now)
	}
	r := f.report()
	if r.Stored != visitMaxStored || r.Total.Visits != visitMaxStored+1 || r.Returned != visitMaxStored {
		t.Fatalf("%+v %d", r.Total, r.Stored)
	}
	if !r.Visits[0].At.Equal(f.now) || !r.Visits[len(r.Visits)-1].At.Equal(visitStart.Add(time.Second)) {
		t.Fatal("not newest first, or the wrong one went")
	}
	for limit, want := range map[int]int{0: visitDefaultReturned, 1: 1, 5000: visitMaxStored} {
		if got, _ := f.l.report(f.m, limit); got.Returned != want || len(got.Visits) != want {
			t.Errorf("limit %d returned %d", limit, got.Returned)
		}
	}
	// Exactly 90 days old stays; a second older goes, with last_visit.
	last := f.now
	f.now = last.Add(visitMaxDays * 24 * time.Hour)
	if r = f.report(); r.Stored != 1 || r.LastVisit == nil {
		t.Fatalf("at the cutoff: %d %v", r.Stored, r.LastVisit)
	}
	f.now = f.now.Add(time.Second)
	if r = f.report(); r.Stored != 0 || r.LastVisit != nil || r.Total.Visits != visitMaxStored+1 || len(r.Days) != 1 {
		t.Fatalf("past the cutoff: %+v", r)
	}
	f.now = f.now.Add(24 * time.Hour)
	if r = f.report(); len(r.Days) != 0 || r.Total.Visits != visitMaxStored+1 {
		t.Fatalf("day kept: %+v", r.Days)
	}
}

func TestVisitAnswer(t *testing.T) {
	f := newVisitFixture(t)
	add := func(ago int, bot bool, country, referrer string) {
		e := f.event(visitToken)
		e.at = e.at.AddDate(0, 0, -ago)
		e.bot, e.country, e.referrerHost = bot, country, referrer
		f.l.record(e)
	}
	add(40, false, "FI", "")
	add(29, false, "SE", "b.example")
	add(30, true, "", "")
	add(6, false, "FI", "a.example")
	add(7, false, "", "")
	add(0, false, "FI", "")
	add(0, true, "", "")
	r := f.report()
	if r.Total != (visitCounts{5, 2}) || r.Last7Days != (visitCounts{2, 1}) || r.Last30Days != (visitCounts{4, 1}) || len(r.Days) != 6 || r.Stored != 5 {
		t.Fatalf("%+v %+v %+v %d", r.Total, r.Last7Days, r.Last30Days, len(r.Days))
	}
	got, _ := json.Marshal(r.Breakdown)
	want := `{"countries":[{"name":"FI","visits":3},{"name":null,"visits":1},{"name":"SE","visits":1}],` +
		`"browsers":[{"name":"Chrome","visits":5}],"systems":[{"name":"Windows","visits":5}],` +
		`"referrers":[{"name":null,"visits":3},{"name":"a.example","visits":1},{"name":"b.example","visits":1}]}`
	if string(got) != want {
		t.Fatalf("%s", got)
	}
	if first, _ := f.l.report(f.m, 1); len(first.Visits) != 1 || first.Stored != 5 || first.Breakdown.Browsers[0].Visits != 5 {
		t.Fatal("breakdown followed the limit")
	}
	for i := range 25 {
		add(0, false, "", string(rune('a'+i))+".test")
	}
	if n := len(f.report().Breakdown.Referrers); n != 20 {
		t.Fatalf("%d referrers", n)
	}
	other := manifest{Token: "CCCCCCCCCCCCCCCCCCCCCC", CreatedAt: visitStart}
	empty, err := f.l.report(other, 0)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(empty)
	for _, part := range []string{`"last_visit":null`, `"gap":null`, `"days":[]`, `"visits":[]`, `"countries":[]`, `"referrers":[]`,
		`"last_7_days":{"visits":0,"bots":0}`, `"limits":{"max_visits":1000,"max_days":90}`, `"recording":true`, `"recorded_since":"2026-03-10T12:00:00Z"`, `"notice":"Times are UTC`} {
		if !strings.Contains(string(data), part) {
			t.Errorf("missing %s in %s", part, data)
		}
	}
	if len(f.l.cache) != 1 {
		t.Error("a read without a record filled the cache")
	}
}

func TestVisitFlushReloadAndPrivacy(t *testing.T) {
	f := newVisitFixture(t)
	f.l.write, f.l.markerDirty = writePrivateJSON, true
	e, _ := newVisitEvent(visitHeader("X-Forwarded-Method", "GET", "User-Agent", uaIPhone, "X-Forwarded-For", "192.0.2.9",
		"Referer", "https://example.org/private?token=s3cret"), f.m, "", true, "", f.now)
	e.root = visitToken
	f.l.record(e)
	if !f.l.flush() {
		t.Fatal("flush failed")
	}
	data, err := os.ReadFile(f.recordPath(visitToken))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{f.dir, f.recordPath(visitToken), filepath.Join(f.dir, visitMarkerName)} {
		st, _ := os.Stat(path)
		want := fs.FileMode(0600)
		if st.IsDir() {
			want = 0700
		}
		if st.Mode().Perm() != want {
			t.Errorf("%s mode %v", path, st.Mode())
		}
	}
	f.open(true)
	r := f.report()
	// The notice is fixed text with the credit links.
	scanned := r
	scanned.Notice = ""
	answer, _ := json.Marshal(scanned)
	for _, text := range []string{string(data), string(answer)} {
		for _, secret := range []string{"192.0.2.9", "Mozilla", "s3cret", "private?", "https://"} {
			if strings.Contains(text, secret) {
				t.Errorf("%q kept in %s", secret, text)
			}
		}
	}
	if r.Total.Visits != 1 || r.Visits[0].Referrer == nil || *r.Visits[0].Referrer != "example.org" || r.Visits[0].Country != nil {
		t.Fatalf("%+v", r)
	}
}

func TestVisitFailedAndFullDiskKeepData(t *testing.T) {
	f := newVisitFixture(t)
	failing := true
	f.l.write = func(path string, v any) error {
		if failing {
			return errors.New("disk")
		}
		return writePrivateJSON(path, v)
	}
	f.visit()
	if f.l.flush() {
		t.Fatal("failure not reported")
	}
	// Renamed into place but reported as failed: written again, counted once.
	f.l.write = func(path string, v any) error { _ = writePrivateJSON(path, v); return errors.New("sync") }
	f.visit()
	f.l.flush()
	failing, f.l.write = false, writePrivateJSON
	f.l.free = func() bool { return false }
	f.visit()
	before, _ := os.ReadFile(f.recordPath(visitToken))
	if f.l.flush() {
		t.Fatal("wrote into the reserve")
	}
	if after, _ := os.ReadFile(f.recordPath(visitToken)); string(after) != string(before) {
		t.Fatal("file changed without space")
	}
	f.l.free = func() bool { return true }
	if !f.l.flush() {
		t.Fatal("no recovery")
	}
	f.open(true)
	if r := f.report(); r.Total.Visits != 3 || r.Stored != 3 {
		t.Fatalf("%+v %d", r.Total, r.Stored)
	}
	if !visitDiskFree(f.dir, 0) || visitDiskFree(f.dir, ^uint64(0)) {
		t.Fatal("free space check")
	}
}

func TestVisitCacheBound(t *testing.T) {
	f := newVisitFixture(t)
	tokens := make([]string, visitCacheSize+visitEvictionWrites+2)
	for i := range tokens {
		tokens[i] = strings.Repeat("A", 20) + string(rune('A'+i/26)) + string(rune('a'+i%26))
		f.release(tokens[i])
	}
	writes := 0
	f.l.write = func(path string, v any) error { writes++; return writeUnsynced(path, v) }
	for _, token := range tokens[:visitCacheSize] {
		f.l.record(f.event(token))
	}
	f.l.record(f.event(tokens[0])) // now tokens[1] is the oldest
	f.l.record(f.event(tokens[visitCacheSize]))
	if writes != 1 || len(f.l.cache) != visitCacheSize || f.l.cache[tokens[1]] != nil || !exists(f.recordPath(tokens[1])) {
		t.Fatalf("eviction of the oldest: %d writes, %d cached", writes, len(f.l.cache))
	}
	for _, token := range tokens[visitCacheSize+1:] {
		f.l.record(f.event(token))
	}
	if writes != visitEvictionWrites || f.l.dropped.Load() != 2 {
		t.Fatalf("budget: %d writes, %d dropped", writes, f.l.dropped.Load())
	}
	f.l.flush()
	if f.l.evictions != 0 || f.l.dropped.Load() != 0 {
		t.Fatal("interval not reset")
	}
	// All clean now: no write is needed to make room.
	writes = 0
	f.l.record(f.event(tokens[len(tokens)-1]))
	if writes != 0 || f.l.cache[tokens[len(tokens)-1]] == nil {
		t.Fatal("clean record not evicted first")
	}
	// Unsaved data is never given up for a new record.
	for _, c := range f.l.cache {
		c.dirty = true
	}
	f.l.write = func(string, any) error { return errors.New("disk") }
	evicted := tokens[1]
	f.l.record(f.event(evicted))
	if f.l.cache[evicted] != nil || len(f.l.cache) != visitCacheSize || f.l.dropped.Load() != 1 {
		t.Fatal("lost unsaved data for a new record")
	}
}

func TestVisitDamagedAndUnreadableFiles(t *testing.T) {
	valid := `{"version":1,"total_visits":5,"total_bots":0}`
	for name, data := range map[string]string{
		"garbage":       "{",
		"unknown field": `{"version":1,"total_visits":1,"total_bots":0,"ip":"x"}`,
		"null list":     `{"version":1,"total_visits":1,"total_bots":0,"visits":null}`,
		"no version":    `{"total_visits":1}`,
		"negative":      `{"version":1,"total_visits":-1,"total_bots":0}`,
		"browser":       `{"version":1,"visits":[{"at":"2026-03-10T00:00:00Z","browser":"x","os":"iOS"}]}`,
		"country":       `{"version":1,"visits":[{"at":"2026-03-10T00:00:00Z","country":"xx","browser":"Chrome","os":"iOS"}]}`,
		"referrer":      `{"version":1,"visits":[{"at":"2026-03-10T00:00:00Z","browser":"Chrome","os":"iOS","referrer":"a b"}]}`,
		"unsorted days": `{"version":1,"days":[{"date":"2026-03-02","visits":1,"bots":0},{"date":"2026-03-01","visits":1,"bots":0}]}`,
		"oversized":     valid + strings.Repeat(" ", visitFileLimit),
		"link":          "",
	} {
		t.Run(name, func(t *testing.T) {
			f := newVisitFixture(t)
			path := f.recordPath(visitToken)
			if name == "link" {
				target := filepath.Join(f.public, "target")
				f.file("target", valid)
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if !exists(target) {
						t.Error("link followed")
					}
				}()
			} else if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			f.now = f.now.Add(time.Hour)
			r := f.report()
			if r.Total.Visits != 0 || !r.RecordedSince.Equal(f.now) || exists(path) {
				t.Fatalf("%+v %v", r.Total, r.RecordedSince)
			}
			damaged := f.now
			f.now = f.now.Add(time.Hour)
			f.visit()
			f.l.flush()
			f.open(true)
			if r = f.report(); r.Total.Visits != 1 || !r.RecordedSince.Equal(damaged) {
				t.Fatalf("after restart: %+v %v", r.Total, r.RecordedSince)
			}
		})
	}
	for name, mode := range map[string]fs.FileMode{`{"version":2,"future":true}`: 0600, valid: 0644} {
		f := newVisitFixture(t)
		path := f.recordPath(visitToken)
		if err := os.WriteFile(path, []byte(name), mode); err != nil {
			t.Fatal(err)
		}
		f.visit()
		f.l.startSweep()
		for len(f.l.sweeping) > 0 {
			f.l.sweepStep()
		}
		f.l.flush()
		if _, err := f.l.report(f.m, 0); !errors.Is(err, errVisitsUnreadable) {
			t.Errorf("%s: %v", name, err)
		}
		if data, _ := os.ReadFile(path); string(data) != name {
			t.Errorf("%s: changed to %s", name, data)
		}
	}
}

func TestVisitLargestRecordFits(t *testing.T) {
	f := newVisitFixture(t)
	label := strings.Repeat("a", 63)
	host := label + "." + label + "." + label + "." + strings.Repeat("b", 61)
	if len(host) != 253 || !publicDomain(host) {
		t.Fatal("not the longest host")
	}
	const huge = 1<<63 - 1
	at := f.now
	rec := &visitRecord{Version: 1, TotalVisits: huge, TotalBots: huge, Since: &at, LastVisit: &at}
	for i := visitDayBuckets - 1; i >= 0; i-- {
		rec.Days = append(rec.Days, visitDay{at.AddDate(0, 0, -i).Format(time.DateOnly), huge, huge})
	}
	for range visitMaxStored {
		rec.Visits = append(rec.Visits, storedVisit{At: at, Country: "Tor", Browser: "Samsung Internet", OS: "ChromeOS", Referrer: host})
	}
	if !rec.valid() {
		t.Fatal("invalid")
	}
	if err := writePrivateJSON(f.recordPath(visitToken), rec); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(f.recordPath(visitToken))
	if st.Size() > visitFileLimit {
		t.Fatalf("%d bytes", st.Size())
	}
	if got, fresh, err := f.l.load(visitToken); err != nil || fresh || len(got.Visits) != visitMaxStored {
		t.Fatal(fresh, err)
	}
	rec.Visits = append(rec.Visits, rec.Visits[0])
	if rec.valid() {
		t.Fatal("1001 visits valid")
	}
}

func TestVisitForgetAndLateEvent(t *testing.T) {
	f := newVisitFixture(t)
	f.visit()
	f.l.flush()
	f.l.remove(visitToken) // still published
	if !exists(f.recordPath(visitToken)) || f.l.cache[visitToken] == nil {
		t.Fatal("removed a live release")
	}
	late := f.event(visitToken)
	if err := os.RemoveAll(filepath.Join(f.public, visitToken)); err != nil {
		t.Fatal(err)
	}
	f.l.remove("../" + visitToken)
	f.l.remove(visitToken)
	f.l.record(late)
	f.l.flush()
	if exists(f.recordPath(visitToken)) || len(f.l.cache) != 0 {
		t.Fatal("came back")
	}
}

func TestVisitSweep(t *testing.T) {
	f := newVisitFixture(t)
	const orphan, idle, broken = "BBBBBBBBBBBBBBBBBBBBBB", "CCCCCCCCCCCCCCCCCCCCCC", "DDDDDDDDDDDDDDDDDDDDDD"
	for _, token := range []string{orphan, idle, broken} {
		f.release(token)
	}
	f.l.record(f.event(orphan))
	f.l.record(f.event(idle))
	f.visit()
	f.l.flush()
	delete(f.l.cache, idle) // on disk only
	if err := os.RemoveAll(filepath.Join(f.public, orphan)); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{broken + ".json": "{", ".state-123": "x", "other.txt": "x"} {
		if err := os.WriteFile(filepath.Join(f.dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Recording off still ages old visits out.
	f.now = f.now.Add(91 * 24 * time.Hour)
	f.open(false)
	f.l.startSweep()
	for len(f.l.sweeping) > 0 {
		f.l.sweepStep()
	}
	f.l.flush()
	if exists(f.recordPath(orphan)) || exists(filepath.Join(f.dir, ".state-123")) || !exists(filepath.Join(f.dir, "other.txt")) || !exists(filepath.Join(f.dir, visitMarkerName)) {
		t.Fatal("orphans and leftovers")
	}
	for _, token := range []string{idle, visitToken} {
		data, _ := os.ReadFile(f.recordPath(token))
		if strings.Contains(string(data), `"at"`) || !strings.Contains(string(data), `"total_visits":1`) {
			t.Fatalf("not pruned: %s", data)
		}
	}
	if data, _ := os.ReadFile(f.recordPath(broken)); !strings.Contains(string(data), `"since"`) {
		t.Fatalf("damaged: %s", data)
	}
}

func TestVisitRecordingMarker(t *testing.T) {
	f := newVisitFixture(t)
	read := func() (visitReport, visitMarker) {
		t.Helper()
		var m visitMarker
		if err := readPrivateJSON(filepath.Join(f.dir, visitMarkerName), 4096, &m); err != nil {
			t.Fatal(err)
		}
		return f.report(), m
	}
	f.visit()
	f.l.flush()
	started := visitStart
	f.now = f.now.Add(time.Hour)
	f.open(true)
	r, m := read()
	if !m.StartedAt.Equal(started) || m.StoppedAt != nil || r.Gap != nil || !r.RecordedSince.Equal(started) {
		t.Fatalf("on, on: %+v %+v", m, r.Gap)
	}
	f.now = f.now.Add(time.Hour)
	stopped := f.now
	f.open(false)
	f.now = f.now.Add(time.Hour)
	f.open(false)
	r, m = read()
	if !m.StoppedAt.Equal(stopped) || m.ResumedAt != nil || r.Recording || !r.Gap.From.Equal(stopped) || r.Gap.To != nil || r.Total.Visits != 1 {
		t.Fatalf("off: %+v %+v", m, r)
	}
	f.now = f.now.Add(time.Hour)
	resumed := f.now
	f.open(true)
	f.visit()
	f.now = f.now.Add(time.Hour)
	f.open(true)
	r, m = read()
	if !m.StartedAt.Equal(started) || !m.ResumedAt.Equal(resumed) || !r.Gap.From.Equal(stopped) || !r.Gap.To.Equal(resumed) {
		t.Fatalf("on again: %+v %+v", m, r.Gap)
	}
	f.m.CreatedAt = resumed.Add(time.Minute)
	if r = f.report(); r.Gap != nil || !r.RecordedSince.Equal(f.m.CreatedAt) {
		t.Fatalf("release after the pause: %+v", r)
	}
	f.now = f.now.Add(time.Hour)
	f.open(false)
	if _, m = read(); !m.StoppedAt.Equal(f.now) || m.ResumedAt != nil {
		t.Fatalf("second pause: %+v", m)
	}
	never := newVisitFixture(t)
	if err := os.Remove(filepath.Join(never.dir, visitMarkerName)); err != nil {
		t.Fatal(err)
	}
	never.open(false)
	if r = never.report(); r.RecordedSince != nil || r.Gap != nil || exists(filepath.Join(never.dir, visitMarkerName)) {
		t.Fatalf("never ran: %+v", r)
	}
}

// running starts the worker with the real clock.
func running(t *testing.T, f *visitFixture, enabled bool) *visitLog {
	t.Helper()
	l, err := newVisitLog(f.dir, f.public, enabled, 0)
	if err != nil {
		t.Fatal(err)
	}
	l.free = func() bool { return true }
	l.write = writeUnsynced
	t.Cleanup(func() { _ = l.close(5 * time.Second) })
	return l
}

func TestVisitLogNotRunning(t *testing.T) {
	f := newVisitFixture(t)
	l := running(t, f, true)
	ctx := context.Background()
	for range 2 {
		f.now = time.Now()
		l.offer(f.event(visitToken))
		l.forget(visitToken)
		if _, err := l.read(ctx, f.m, 0); !errors.Is(err, errVisitsUnreadable) {
			t.Fatal(err)
		}
		if len(l.events) != 0 || len(l.forgets) != 0 {
			t.Fatal("queued without a worker")
		}
		if err := l.close(time.Second); err != nil {
			t.Fatal(err)
		}
		l.start() // after close: stays stopped
	}
}

func TestVisitLogCloseKeepsPendingAndOffSwitch(t *testing.T) {
	f := newVisitFixture(t)
	f.now = time.Now()
	l := running(t, f, true)
	l.start()
	for range 100 {
		l.offer(f.event(visitToken))
	}
	for range 2 {
		if err := l.close(5 * time.Second); err != nil {
			t.Fatal(err)
		}
	}
	off := running(t, f, false)
	off.start()
	off.offer(f.event(visitToken))
	r, err := off.read(context.Background(), f.m, 1)
	if err != nil || r.Total.Visits != 100 || r.Stored != 100 || r.Recording || r.Gap == nil {
		t.Fatal(err, r.Total, r.Gap)
	}
}

func TestVisitSlowWriterNeverBlocksVisitors(t *testing.T) {
	f := newVisitFixture(t)
	f.now = time.Now()
	l := running(t, f, true)
	l.flushEvery = time.Millisecond
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	l.write = func(path string, v any) error {
		if filepath.Base(path) != visitMarkerName {
			once.Do(func() { close(entered) })
			<-release
		}
		return writePrivateJSON(path, v)
	}
	l.start()
	l.offer(f.event(visitToken))
	<-entered
	for range visitEventQueue + 5 {
		l.offer(f.event(visitToken))
	}
	for range visitForgetQueue + 5 {
		l.forget(visitToken)
	}
	if n := l.dropped.Load(); n != 5 {
		t.Fatalf("%d dropped", n)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := l.read(ctx, f.m, 0); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := l.close(time.Millisecond); err == nil {
		t.Fatal("close did not time out")
	}
	close(release)
	if err := l.close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	f.open(true)
	if r := f.report(); r.Total.Visits != visitEventQueue+1 {
		t.Fatalf("%+v", r.Total)
	}
}

func TestVisitConcurrentUse(t *testing.T) {
	f := newVisitFixture(t)
	f.now = time.Now()
	l := running(t, f, true)
	l.flushEvery, l.sweepEvery, l.write = time.Millisecond, time.Millisecond, writeUnsynced
	l.start()
	var wg sync.WaitGroup
	var reads atomic.Int64
	e := f.event(visitToken)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				l.offer(e)
				l.forget(visitToken)
				if _, err := l.read(context.Background(), f.m, 5); err == nil {
					reads.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if reads.Load() != 400 {
		t.Fatalf("%d reads", reads.Load())
	}
	if err := l.close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
}
