package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Visits to a release: reduced to a few fixed values on the visitor path,
// stored by one worker goroutine that owns every record, file and timer.

const (
	visitMaxStored       = 1000
	visitMaxDays         = 90
	visitDefaultReturned = 50
	visitFlushInterval   = 30 * time.Second
	visitSweepInterval   = time.Hour

	visitEventQueue     = 1024
	visitForgetQueue    = 64
	visitCacheSize      = 256
	visitEvictionWrites = 16 // per flush interval
	visitFileLimit      = 512 << 10
	visitFileVersion    = 1
	visitDayBuckets     = visitMaxDays + 1 // the cutoff falls inside a date
	visitMarkerName     = ".recording.json"
)

var errVisitsUnreadable = errors.New("could not read visit records")

// visitEvent holds no header or request memory: every string is a clone or a
// constant.
type visitEvent struct {
	token, root, rel                   string
	slash, bot                         bool
	at                                 time.Time
	country, browser, os, referrerHost string
}

// newVisitEvent reports whether the forwarded request can be an open of a
// document. It reads no disk; the worker checks that the path is served.
func newVisitEvent(h http.Header, m manifest, rel string, slash bool, ownHost string, now time.Time) (visitEvent, bool) {
	if h.Get("X-Forwarded-Method") != "GET" {
		return visitEvent{}, false
	}
	for _, name := range []string{"Sec-Purpose", "Purpose", "X-Moz"} {
		for _, v := range h.Values(name) {
			if strings.Contains(strings.ToLower(v), "prefetch") {
				return visitEvent{}, false
			}
		}
	}
	// A later range is the rest of a download that was already counted.
	if r := h.Get("Range"); r != "" && !strings.HasPrefix(r, "bytes=0-") {
		return visitEvent{}, false
	}
	rel = strings.Trim(rel, "/")
	dest := h.Values("Sec-Fetch-Dest")
	if len(dest) > 0 {
		if dest[0] != "document" {
			return visitEvent{}, false
		}
	} else {
		entry := rel == "" && slash || !slash && (rel == "index.html" || rel != "" && rel == m.OriginalFilename)
		if !entry && !strings.Contains(strings.ToLower(strings.Join(h.Values("Accept"), ",")), "text/html") {
			return visitEvent{}, false
		}
	}
	ua := h.Get("User-Agent")
	browser, system := parseBrowser(ua)
	return visitEvent{
		token: strings.Clone(m.Token), root: strings.Clone(m.contentRoot()), rel: strings.Clone(rel), slash: slash,
		bot: isBotUA(ua) || browser == "Other" && len(dest) == 0,
		at:  now.UTC().Truncate(time.Second), country: visitCountry(h), browser: browser, os: system,
		referrerHost: referrerDomain(h.Get("Referer"), ownHost),
	}, true
}

var (
	visitBrowsers = []string{"Edge", "Opera", "Samsung Internet", "Firefox", "Chrome", "Safari", "Other"}
	visitSystems  = []string{"iOS", "Android", "Windows", "macOS", "ChromeOS", "Linux", "Other"}
)

// parseBrowser answers only with the fixed names above, never with request text.
func parseBrowser(ua string) (browser, system string) {
	ua = strings.ToLower(ua)
	has := func(parts ...string) bool {
		return slices.ContainsFunc(parts, func(p string) bool { return strings.Contains(ua, p) })
	}
	// Order matters: most browsers also name Chrome and Safari.
	switch {
	case has("edg/", "edga/", "edgios/", "edge/"):
		browser = "Edge"
	case has("opr/", "opt/", "opera"):
		browser = "Opera"
	case has("samsungbrowser/"):
		browser = "Samsung Internet"
	case has("firefox/", "fxios/"):
		browser = "Firefox"
	case has("chrome/", "crios/", "chromium/"):
		browser = "Chrome"
	case has("safari/") && has("version/"):
		browser = "Safari"
	default:
		browser = "Other"
	}
	switch {
	case has("iphone", "ipad", "ipod"):
		system = "iOS"
	case has("android"):
		system = "Android"
	case has("windows"):
		system = "Windows"
	case has("; cros "):
		system = "ChromeOS"
	case has("macintosh", "mac os x"):
		system = "macOS"
	case has("linux", "x11"):
		system = "Linux"
	default:
		system = "Other"
	}
	return browser, system
}

var botMarks = []string{
	// crawlers and link previews
	"bot", "crawler", "spider", "slurp", "preview", "fetcher", "facebookexternalhit", "facebookcatalog", "whatsapp",
	"slack-imgproxy", "embedly", "vkshare", "mediapartners-google", "apis-google", "google-inspectiontool",
	// HTTP libraries and tools
	"curl/", "wget", "python-requests", "python-urllib", "aiohttp", "httpx", "go-http-client", "okhttp", "java/",
	"libwww", "node-fetch", "undici", "axios", "ruby", "php", "postman", "insomnia", "httpie", "httpclient",
	"http-client", "guzzle", "powershell", "reqwest",
	// automation, monitors and scanners
	"headless", "phantomjs", "selenium", "puppeteer", "playwright", "lighthouse", "pingdom", "uptime", "monitor",
	"scan", "nmap", "nikto", "zgrab", "nuclei", "censys", "expanse", "qualys", "virustotal", "safebrowsing",
	"proofpoint", "barracuda", "mimecast",
	// AI fetchers
	"chatgpt", "claude-user", "claude-web", "anthropic", "perplexity", "cohere", "meta-externalagent",
}

func isBotUA(ua string) bool {
	// CUBOT is a phone maker.
	ua = strings.ReplaceAll(strings.ToLower(ua), "cubot", "")
	return strings.TrimSpace(ua) == "" || slices.ContainsFunc(botMarks, func(p string) bool { return strings.Contains(ua, p) })
}

var hostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// publicDomain accepts a normalised hostname that is not an address or a name
// of a local network.
func publicDomain(host string) bool {
	if len(host) > 253 || net.ParseIP(host) != nil {
		return false
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 || slices.ContainsFunc(labels, func(l string) bool { return !hostLabel.MatchString(l) }) {
		return false
	}
	last := labels[len(labels)-1]
	switch last {
	case "local", "internal", "lan", "home", "corp", "localhost":
		return false
	}
	return strings.Trim(last, "0123456789") != ""
}

func normalHost(host string) string {
	// ASCII only: Unicode lower-casing turns some letters into ASCII ones.
	for i := 0; i < len(host); i++ {
		if host[i] >= 0x80 {
			return ""
		}
	}
	return strings.TrimPrefix(strings.TrimSuffix(strings.ToLower(host), "."), "www.")
}

// referrerDomain keeps only the hostname of a foreign, public web referrer.
func referrerDomain(raw, ownHost string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return ""
	}
	if h, _, e := net.SplitHostPort(ownHost); e == nil {
		ownHost = h
	}
	host := normalHost(u.Hostname())
	if !publicDomain(host) || host == normalHost(ownHost) {
		return ""
	}
	return strings.Clone(host)
}

func countryCode(c string) bool {
	return len(c) == 2 && c != "XX" && c[0] >= 'A' && c[0] <= 'Z' && c[1] >= 'A' && c[1] <= 'Z'
}

// visitCountry is what Cloudflare says, or anyone who reaches the origin
// without it. With a country database, authorize replaces it.
func visitCountry(h http.Header) string {
	v := h.Values("CF-IPCountry")
	switch {
	case len(v) != 1:
		return ""
	case v[0] == "T1":
		return "Tor"
	case countryCode(v[0]):
		return strings.Clone(v[0])
	}
	return ""
}

type storedVisit struct {
	At       time.Time `json:"at"`
	Country  string    `json:"country,omitempty"`
	Browser  string    `json:"browser"`
	OS       string    `json:"os"`
	Referrer string    `json:"referrer,omitempty"`
}

type visitDay struct {
	Date   string `json:"date"`
	Visits int64  `json:"visits"`
	Bots   int64  `json:"bots"`
}

// visitRecord is the file of one release. Lists are omitted when empty, because
// strictJSON refuses null.
type visitRecord struct {
	Version     int   `json:"version"`
	TotalVisits int64 `json:"total_visits"`
	TotalBots   int64 `json:"total_bots"`
	// Since is set when a damaged file was replaced: nothing older is known.
	Since     *time.Time    `json:"since,omitempty"`
	LastVisit *time.Time    `json:"last_visit,omitempty"`
	Days      []visitDay    `json:"days,omitempty"`
	Visits    []storedVisit `json:"visits,omitempty"`
}

func (r *visitRecord) valid() bool {
	if r.Version != visitFileVersion || r.TotalVisits < 0 || r.TotalBots < 0 || len(r.Visits) > visitMaxStored || len(r.Days) > visitDayBuckets {
		return false
	}
	previous := ""
	for _, d := range r.Days {
		t, err := time.Parse(time.DateOnly, d.Date)
		if err != nil || t.Format(time.DateOnly) != d.Date || d.Date <= previous || d.Visits < 0 || d.Bots < 0 {
			return false
		}
		previous = d.Date
	}
	for _, v := range r.Visits {
		if v.At.IsZero() || !slices.Contains(visitBrowsers, v.Browser) || !slices.Contains(visitSystems, v.OS) ||
			v.Country != "" && v.Country != "Tor" && !countryCode(v.Country) || v.Referrer != "" && !publicDomain(v.Referrer) {
			return false
		}
	}
	return true
}

// prune applies the retention limits and reports whether anything went. Totals stay.
func (r *visitRecord) prune(now time.Time) bool {
	cutoff := now.UTC().Add(-visitMaxDays * 24 * time.Hour)
	visits, days, changed := len(r.Visits), len(r.Days), false
	r.Visits = slices.DeleteFunc(r.Visits, func(v storedVisit) bool { return v.At.Before(cutoff) })
	if n := len(r.Visits) - visitMaxStored; n > 0 {
		r.Visits = slices.Delete(r.Visits, 0, n)
	}
	first := cutoff.Format(time.DateOnly)
	r.Days = slices.DeleteFunc(r.Days, func(d visitDay) bool { return d.Date < first })
	// A clock set back can leave later dates; the file must stay loadable.
	if n := len(r.Days) - visitDayBuckets; n > 0 {
		r.Days = slices.Delete(r.Days, 0, n)
	}
	if r.LastVisit != nil && r.LastVisit.Before(cutoff) {
		r.LastVisit, changed = nil, true
	}
	return changed || visits != len(r.Visits) || days != len(r.Days)
}

func (r *visitRecord) add(e visitEvent) {
	date := e.at.Format(time.DateOnly)
	i, found := slices.BinarySearchFunc(r.Days, date, func(d visitDay, date string) int { return strings.Compare(d.Date, date) })
	if !found {
		r.Days = slices.Insert(r.Days, i, visitDay{Date: date})
	}
	if e.bot {
		r.TotalBots++
		r.Days[i].Bots++
		return
	}
	r.TotalVisits++
	r.Days[i].Visits++
	at := e.at
	if r.LastVisit == nil || at.After(*r.LastVisit) {
		r.LastVisit = &at
	}
	j := sort.Search(len(r.Visits), func(j int) bool { return r.Visits[j].At.After(at) })
	r.Visits = slices.Insert(r.Visits, j, storedVisit{At: at, Country: e.country, Browser: e.browser, OS: e.os, Referrer: e.referrerHost})
}

type visitMarker struct {
	StartedAt *time.Time `json:"started_at,omitempty"`
	StoppedAt *time.Time `json:"stopped_at,omitempty"`
	ResumedAt *time.Time `json:"resumed_at,omitempty"`
}

type visitCounts struct {
	Visits int64 `json:"visits"`
	Bots   int64 `json:"bots"`
}

type visitTally struct {
	Name   *string `json:"name"`
	Visits int     `json:"visits"`
}

type visitBreakdown struct {
	Countries []visitTally `json:"countries"`
	Browsers  []visitTally `json:"browsers"`
	Systems   []visitTally `json:"systems"`
	Referrers []visitTally `json:"referrers"`
}

type visitListed struct {
	At       time.Time `json:"at"`
	Country  *string   `json:"country"`
	Browser  string    `json:"browser"`
	OS       string    `json:"os"`
	Referrer *string   `json:"referrer"`
}

type visitGap struct {
	From time.Time  `json:"from"`
	To   *time.Time `json:"to"`
}

type visitLimits struct {
	MaxVisits int `json:"max_visits"`
	MaxDays   int `json:"max_days"`
}

type visitReport struct {
	Token         string         `json:"token"`
	Recording     bool           `json:"recording"`
	RecordedSince *time.Time     `json:"recorded_since"`
	Gap           *visitGap      `json:"gap"`
	Total         visitCounts    `json:"total"`
	Last7Days     visitCounts    `json:"last_7_days"`
	Last30Days    visitCounts    `json:"last_30_days"`
	LastVisit     *time.Time     `json:"last_visit"`
	Days          []visitDay     `json:"days"`
	Breakdown     visitBreakdown `json:"breakdown"`
	Visits        []visitListed  `json:"visits"`
	Stored        int            `json:"stored"`
	Returned      int            `json:"returned"`
	Limits        visitLimits    `json:"limits"`
	Notice        string         `json:"notice"`
}

var visitNotice = fmt.Sprintf("Times are UTC. Each link keeps at most %d visits from the last %d days; totals keep counting, and bots are counted but not listed. "+
	"The numbers are estimates: a reload counts again and some scanners look like people. Browser, system and referrer come from the request and are not verified. "+
	"Country is an estimate, from the visitor's address (IP Geolocation by DB-IP, https://db-ip.com, CC BY 4.0, https://creativecommons.org/licenses/by/4.0/) "+
	"or from Cloudflare's header; which one is not recorded for each visit.",
	visitMaxStored, visitMaxDays)

type cachedVisits struct {
	rec   *visitRecord
	dirty bool
	used  uint64
}

type visitRead struct {
	m     manifest
	limit int
	reply chan visitAnswer
}

type visitAnswer struct {
	report visitReport
	err    error
}

type visitLog struct {
	dir, public string
	enabled     bool

	now                    func() time.Time        // replaced in tests
	write                  func(string, any) error // replaced in tests
	free                   func() bool             // replaced in tests
	flushEvery, sweepEvery time.Duration           // replaced in tests

	events     chan visitEvent
	forgets    chan string
	reads      chan visitRead
	stop, done chan struct{}
	startOnce  sync.Once
	stopOnce   sync.Once
	running    atomic.Bool
	dropped    atomic.Uint64
	closeErr   error // set before done closes

	// Owned by the worker.
	cache       map[string]*cachedVisits
	clock       uint64 // orders cache use
	evictions   int
	failed      bool
	marker      visitMarker
	markerDirty bool
	sweeping    []string
}

// newVisitLog prepares the directory and starts nothing.
func newVisitLog(dir, public string, enabled bool, minFreeBytes uint64) (*visitLog, error) {
	if err := mkdirPrivateTree(dir, 0700); err != nil {
		return nil, err
	}
	return &visitLog{
		dir: dir, public: public, enabled: enabled,
		now: time.Now, write: writePrivateJSON,
		free:       func() bool { return visitDiskFree(dir, minFreeBytes) },
		flushEvery: visitFlushInterval, sweepEvery: visitSweepInterval,
		events: make(chan visitEvent, visitEventQueue), forgets: make(chan string, visitForgetQueue),
		reads: make(chan visitRead), stop: make(chan struct{}), done: make(chan struct{}),
		cache: map[string]*cachedVisits{},
	}, nil
}

// visitDiskFree keeps visit records out of the publishing reserve.
func visitDiskFree(dir string, minFreeBytes uint64) bool {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil || st.Bsize <= 0 {
		return false
	}
	free := ^uint64(0)
	if st.Bavail <= free/uint64(st.Bsize) {
		free = st.Bavail * uint64(st.Bsize)
	}
	return free >= minFreeBytes && (st.Files == 0 || st.Ffree >= minFreeInodes)
}

func (l *visitLog) start() {
	l.startOnce.Do(func() {
		l.running.Store(true)
		go l.run()
	})
}

func (l *visitLog) offer(e visitEvent) {
	if !l.enabled || !l.running.Load() {
		return
	}
	select {
	case l.events <- e:
	default:
		l.dropped.Add(1)
	}
}

// forget is for a deleted release. A lost request is made up by the sweep.
func (l *visitLog) forget(token string) {
	if !l.running.Load() {
		return
	}
	select {
	case l.forgets <- strings.Clone(token):
	default:
	}
}

func (l *visitLog) read(ctx context.Context, m manifest, limit int) (visitReport, error) {
	if !l.running.Load() {
		return visitReport{}, errVisitsUnreadable
	}
	req := visitRead{m: m, limit: limit, reply: make(chan visitAnswer, 1)}
	select {
	case l.reads <- req:
	case <-l.done:
		return visitReport{}, errVisitsUnreadable
	case <-ctx.Done():
		return visitReport{}, ctx.Err()
	}
	select {
	case a := <-req.reply:
		return a.report, a.err
	case <-l.done:
		return visitReport{}, errVisitsUnreadable
	case <-ctx.Done():
		return visitReport{}, ctx.Err()
	}
}

func (l *visitLog) close(timeout time.Duration) error {
	// Never started: there is nothing to wait for, and it must not start now.
	l.startOnce.Do(func() { close(l.done) })
	l.running.Store(false)
	l.stopOnce.Do(func() { close(l.stop) })
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-l.done:
		return l.closeErr
	case <-t.C:
		return errors.New("visit records were not saved in time")
	}
}

func (l *visitLog) run() {
	defer close(l.done)
	l.mark()
	l.startSweep()
	flush := time.NewTicker(l.flushEvery)
	defer flush.Stop()
	sweep := time.NewTicker(l.sweepEvery)
	defer sweep.Stop()
	ready := make(chan struct{})
	close(ready)
	for {
		// Reads and forgets go ahead of a queue of events.
		select {
		case r := <-l.reads:
			l.answer(r)
			continue
		case token := <-l.forgets:
			l.remove(token)
			continue
		default:
		}
		// The sweep takes one file a turn, so nobody waits for all of them.
		var step chan struct{}
		if len(l.sweeping) > 0 {
			step = ready
		}
		select {
		case r := <-l.reads:
			l.answer(r)
		case token := <-l.forgets:
			l.remove(token)
		case e := <-l.events:
			l.record(e)
		case <-step:
			l.sweepStep()
		case <-flush.C:
			l.flush()
		case <-sweep.C:
			l.startSweep()
		case <-l.stop:
			l.drain()
			return
		}
	}
}

func (l *visitLog) drain() {
	for {
		select {
		case token := <-l.forgets:
			l.remove(token)
			continue
		default:
		}
		select {
		case e := <-l.events:
			l.record(e)
		default:
			if !l.flush() {
				l.closeErr = errors.New("some visit records could not be saved")
			}
			return
		}
	}
}

// mark notes when recording started and the latest pause, so that no visits
// is not taken to mean that nobody came.
func (l *visitLog) mark() {
	path := filepath.Join(l.dir, visitMarkerName)
	var m visitMarker
	data, damaged, err := readVisitFile(path, 4096)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		// Keep what may be good on disk; answer from this start only.
		auditLine("visits", 500, "", "", "could not read the recording marker")
		if l.enabled {
			now := l.instant()
			l.marker.StartedAt = &now
		}
		return
	case damaged || strictJSON(data, &m) != nil:
		auditLine("visits", 500, "", "", "damaged recording marker replaced")
		m = visitMarker{}
	}
	now := l.instant()
	paused := m.StoppedAt != nil && m.ResumedAt == nil
	switch {
	case l.enabled && m.StartedAt == nil:
		m = visitMarker{StartedAt: &now}
	case l.enabled && paused:
		m.ResumedAt = &now
	case !l.enabled && m.StartedAt != nil && !paused:
		m.StoppedAt, m.ResumedAt = &now, nil
	default:
		l.marker = m
		return
	}
	l.marker, l.markerDirty = m, true
	l.saveMarker()
}

func (l *visitLog) saveMarker() bool {
	if l.markerDirty && l.free() && l.write(filepath.Join(l.dir, visitMarkerName), l.marker) == nil {
		l.markerDirty = false
	}
	return !l.markerDirty
}

func (l *visitLog) instant() time.Time { return l.now().UTC().Truncate(time.Second) }

func (l *visitLog) path(token string) string { return filepath.Join(l.dir, token+".json") }

// gone is true only when the release is certainly not there.
func (l *visitLog) gone(token string) bool {
	_, err := os.Lstat(filepath.Join(l.public, token))
	return errors.Is(err, fs.ErrNotExist)
}

func (l *visitLog) remove(token string) {
	if !validToken(token) || !l.gone(token) {
		return
	}
	delete(l.cache, token)
	if err := os.Remove(l.path(token)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		auditLine("visits", 500, "", "", "could not remove a visit record")
	}
}

// readVisitFile tells a file that cannot be a record (damaged) from one that
// cannot be read now (err), which is left alone.
func readVisitFile(path string, limit int64) (data []byte, damaged bool, err error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, false, err
	}
	if !st.Mode().IsRegular() || st.Size() > limit {
		return nil, true, nil
	}
	data, err = readPrivateFile(path, limit)
	return data, false, err
}

// load reads a record from disk, nil when there is none. A damaged file is
// replaced by a new record, which fresh reports and the caller must keep.
func (l *visitLog) load(token string) (rec *visitRecord, fresh bool, err error) {
	data, damaged, err := readVisitFile(l.path(token), visitFileLimit)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, errVisitsUnreadable
	}
	if !damaged {
		var v struct {
			Version int `json:"version"`
		}
		// A newer version may have fields this one does not know.
		if json.Unmarshal(data, &v) == nil && v.Version > visitFileVersion {
			return nil, false, errVisitsUnreadable
		}
		rec = &visitRecord{}
		if strictJSON(data, rec) == nil && rec.valid() {
			sort.SliceStable(rec.Visits, func(i, j int) bool { return rec.Visits[i].At.Before(rec.Visits[j].At) })
			return rec, false, nil
		}
	}
	if err := os.Remove(l.path(token)); err != nil {
		return nil, false, errVisitsUnreadable
	}
	auditLine("visits", 500, "", "", "damaged visit record removed")
	now := l.instant()
	return &visitRecord{Version: visitFileVersion, Since: &now}, true, nil
}

// admit makes room in the cache without losing unsaved data.
func (l *visitLog) admit(token string, rec *visitRecord, dirty bool) *cachedVisits {
	if len(l.cache) >= visitCacheSize {
		var clean, oldest string
		for t, c := range l.cache {
			if oldest == "" || c.used < l.cache[oldest].used {
				oldest = t
			}
			if !c.dirty && (clean == "" || c.used < l.cache[clean].used) {
				clean = t
			}
		}
		if clean != "" {
			delete(l.cache, clean)
		} else {
			if l.evictions >= visitEvictionWrites {
				return nil
			}
			l.evictions++
			if !l.save(oldest, l.cache[oldest]) {
				return nil
			}
			delete(l.cache, oldest)
		}
	}
	l.clock++
	c := &cachedVisits{rec: rec, dirty: dirty, used: l.clock}
	l.cache[token] = c
	return c
}

func (l *visitLog) record(e visitEvent) {
	if !validToken(e.token) || l.gone(e.token) || !l.served(e) {
		return
	}
	c := l.cache[e.token]
	if c == nil {
		rec, fresh, err := l.load(e.token)
		if err != nil {
			l.dropped.Add(1)
			return
		}
		if rec == nil {
			rec = &visitRecord{Version: visitFileVersion}
		}
		if c = l.admit(e.token, rec, fresh); c == nil {
			l.dropped.Add(1)
			return
		}
	}
	l.clock++
	c.used, c.dirty = l.clock, true
	c.rec.add(e)
	c.rec.prune(l.now())
}

// The paths Caddy answers 404 before it looks at a release (routes.caddy).
var caddyHidden = regexp.MustCompile(`(?i)(^|/)\.[^/]*|\.(env|pem|key|p12|pfx|kdbx|keystore|map|php|php3|php4|php5|php7|php8|phtml|pht|phar|cgi|fcgi|pl|pm|py|pyc|pyo|rb|sh|bash|zsh|ps1)(/|$)`)

// lstatBelow looks a path up without following any link. A missing entry, or a
// file where a directory would be, is fs.ErrNotExist.
func lstatBelow(base string, parts []string) (fs.FileInfo, error) {
	var st fs.FileInfo
	for i, part := range parts {
		base = filepath.Join(base, part)
		var err error
		if st, err = os.Lstat(base); err != nil {
			return nil, err
		}
		if st.Mode()&fs.ModeSymlink != 0 {
			return nil, errors.New("link in release")
		}
		if i < len(parts)-1 && !st.IsDir() {
			return nil, fs.ErrNotExist
		}
	}
	return st, nil
}

// served reports whether Caddy answers the path with a document from the
// release, as routes.caddy defines it. Anything uncertain is not.
func (l *visitLog) served(e visitEvent) bool {
	if e.rel != "" && caddyHidden.MatchString(e.rel) {
		return false
	}
	var rootParts []string
	for _, p := range append(strings.Split(e.root, "/"), e.token) {
		if p != "." {
			rootParts = append(rootParts, p)
		}
	}
	// Gone after an update: the request cannot be checked any more.
	st, err := lstatBelow(l.public, rootParts)
	if err != nil || !st.IsDir() {
		return false
	}
	base := filepath.Join(append([]string{l.public}, rootParts...)...)
	regular := func(parts ...string) bool {
		st, err := lstatBelow(base, parts)
		return err == nil && st.Mode().IsRegular()
	}
	var parts []string
	if e.rel != "" {
		parts = strings.Split(e.rel, "/")
		if slices.ContainsFunc(parts, func(p string) bool { return p == "" || p == "." || p == ".." }) {
			return false
		}
		st, err = lstatBelow(base, parts)
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return !strings.Contains(e.rel, ".") && regular(".fserver-spa") && regular("index.html")
	case err != nil:
		return false
	case st.IsDir():
		// Without the slash Caddy redirects, and the next request counts.
		return e.slash && regular(append(parts, "index.html")...)
	}
	return !e.slash && st.Mode().IsRegular()
}

// save writes the whole record, so a retry never counts anything twice.
func (l *visitLog) save(token string, c *cachedVisits) bool {
	if l.gone(token) {
		l.remove(token)
		return true
	}
	c.rec.prune(l.now())
	if !l.free() || l.write(l.path(token), c.rec) != nil {
		l.failed = true
		return false
	}
	c.dirty = false
	return true
}

func (l *visitLog) flush() bool {
	l.evictions = 0
	ok := l.saveMarker()
	for token, c := range l.cache {
		if c.dirty && !l.save(token, c) {
			ok = false
		}
	}
	if !ok || l.failed {
		auditLine("visits", 500, "", "", "could not save visit records")
		l.failed = false
	}
	if l.dropped.Swap(0) > 0 {
		auditLine("visits", 500, "", "", "visit events were dropped")
	}
	return ok
}

func (l *visitLog) startSweep() {
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		auditLine("visits", 500, "", "", "could not list visit records")
	}
	tokens := map[string]bool{}
	for token := range l.cache {
		tokens[token] = true
	}
	for _, e := range entries {
		// Only this goroutine writes here, so none of these is in use.
		if strings.HasPrefix(e.Name(), ".state-") && e.Type().IsRegular() {
			if os.Remove(filepath.Join(l.dir, e.Name())) != nil {
				auditLine("visits", 500, "", "", "could not remove a crash leftover")
			}
		} else if t, ok := strings.CutSuffix(e.Name(), ".json"); ok && validToken(t) {
			tokens[t] = true
		}
	}
	l.sweeping = l.sweeping[:0]
	for t := range tokens {
		l.sweeping = append(l.sweeping, t)
	}
}

func (l *visitLog) sweepStep() {
	n := len(l.sweeping) - 1
	token := l.sweeping[n]
	l.sweeping = l.sweeping[:n]
	if l.gone(token) {
		l.remove(token)
		return
	}
	if c := l.cache[token]; c != nil {
		c.dirty = c.rec.prune(l.now()) || c.dirty
		return
	}
	rec, fresh, err := l.load(token)
	if err != nil || rec == nil {
		return
	}
	if fresh {
		l.admit(token, rec, true)
	} else if rec.prune(l.now()) {
		// Not cached: if this write fails, the next sweep finds the file again.
		l.save(token, &cachedVisits{rec: rec})
	}
}

func (l *visitLog) answer(r visitRead) {
	report, err := l.report(r.m, r.limit)
	r.reply <- visitAnswer{report, err}
}

func (l *visitLog) report(m manifest, limit int) (visitReport, error) {
	if !validToken(m.Token) {
		return visitReport{}, errVisitsUnreadable
	}
	var rec *visitRecord
	if c := l.cache[m.Token]; c != nil {
		c.dirty = c.rec.prune(l.now()) || c.dirty
		rec = c.rec
	} else {
		loaded, fresh, err := l.load(m.Token)
		if err != nil {
			return visitReport{}, err
		}
		if fresh {
			l.admit(m.Token, loaded, true)
		}
		if loaded == nil {
			loaded = &visitRecord{}
		}
		loaded.prune(l.now())
		rec = loaded
	}
	if limit <= 0 {
		limit = visitDefaultReturned
	}
	limit = min(limit, visitMaxStored, len(rec.Visits))

	out := visitReport{
		Token: m.Token, Recording: l.enabled,
		Total: visitCounts{rec.TotalVisits, rec.TotalBots},
		Days:  append([]visitDay{}, rec.Days...), Visits: make([]visitListed, 0, limit),
		Stored: len(rec.Visits), Returned: limit,
		Limits: visitLimits{visitMaxStored, visitMaxDays}, Notice: visitNotice,
	}
	if started := l.marker.StartedAt; started != nil {
		since := *started
		if m.CreatedAt.After(since) {
			since = m.CreatedAt.UTC().Truncate(time.Second)
		}
		if rec.Since != nil && rec.Since.After(since) {
			since = *rec.Since
		}
		out.RecordedSince = &since
	}
	if from, to := l.marker.StoppedAt, l.marker.ResumedAt; from != nil && (to == nil || to.After(m.CreatedAt)) {
		out.Gap = &visitGap{From: *from, To: to}
	}
	if rec.LastVisit != nil {
		at := *rec.LastVisit
		out.LastVisit = &at
	}
	now := l.now().UTC()
	today, week, month := now.Format(time.DateOnly), now.AddDate(0, 0, -6).Format(time.DateOnly), now.AddDate(0, 0, -29).Format(time.DateOnly)
	for _, d := range rec.Days {
		if d.Date > today {
			continue
		}
		if d.Date >= week {
			out.Last7Days.Visits += d.Visits
			out.Last7Days.Bots += d.Bots
		}
		if d.Date >= month {
			out.Last30Days.Visits += d.Visits
			out.Last30Days.Bots += d.Bots
		}
	}
	countries, browsers, systems, referrers := map[string]int{}, map[string]int{}, map[string]int{}, map[string]int{}
	for _, v := range rec.Visits {
		countries[v.Country]++
		browsers[v.Browser]++
		systems[v.OS]++
		referrers[v.Referrer]++
	}
	out.Breakdown = visitBreakdown{tally(countries), tally(browsers), tally(systems), tally(referrers)}
	out.Breakdown.Referrers = out.Breakdown.Referrers[:min(20, len(out.Breakdown.Referrers))]
	for i := len(rec.Visits) - 1; len(out.Visits) < limit; i-- {
		v := rec.Visits[i]
		out.Visits = append(out.Visits, visitListed{At: v.At, Country: known(v.Country), Browser: v.Browser, OS: v.OS, Referrer: known(v.Referrer)})
	}
	return out, nil
}

// known is null in the answer for a value that was not there.
func known(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// tally orders by count, then name; the unknown value counts too.
func tally(counts map[string]int) []visitTally {
	names := make([]string, 0, len(counts))
	for n := range counts {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool {
		if counts[names[i]] != counts[names[j]] {
			return counts[names[i]] > counts[names[j]]
		}
		return names[i] < names[j]
	})
	out := make([]visitTally, 0, len(names))
	for _, n := range names {
		out = append(out, visitTally{known(n), counts[n]})
	}
	return out
}
