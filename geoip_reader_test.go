package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// install replaces path by rename, as the updater does.
func install(t *testing.T, path string, data []byte) {
	t.Helper()
	tmp := path + ".new"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// otherFixture is a second valid database: the same, with FI renamed to NO.
func otherFixture(t *testing.T) []byte {
	t.Helper()
	data := bytes.ReplaceAll(countryFixture(t), []byte("FI"), []byte("NO"))
	if _, err := parseCountryDB(bytes.Clone(data)); err != nil {
		t.Fatal(err)
	}
	return data
}

// countedReader counts the files it reads in full.
func countedReader(path string) (*countryReader, *int) {
	c, reads := newCountryReader(path), new(int)
	c.read = func(r io.Reader) ([]byte, error) {
		*reads++
		return io.ReadAll(r)
	}
	return c, reads
}

const fixtureIP = "203.0.113.9"

func TestCountryReaderFollowsReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "country.mmdb")
	c, reads := countedReader(path)
	lines := auditLines(t, func() {
		c.load() // missing
		c.load()
		if c.lookup(fixtureIP) != "" {
			t.Fatal("country without a database")
		}
		install(t, path, countryFixture(t))
		c.load()
		c.load()
		if c.lookup(fixtureIP) != "FI" || c.lookup("unknown") != "" || *reads != 1 {
			t.Fatal("first load:", c.lookup(fixtureIP), *reads)
		}
		install(t, path, otherFixture(t))
		c.load()
		if c.lookup(fixtureIP) != "NO" || *reads != 2 {
			t.Fatal("replacement:", c.lookup(fixtureIP), *reads)
		}
		install(t, path, []byte("<html>not found</html>"))
		for range 3 {
			c.load()
		}
		if c.lookup(fixtureIP) != "NO" || *reads != 3 {
			t.Fatal("invalid file:", c.lookup(fixtureIP), *reads)
		}
	})
	// One line for the missing file, one for the invalid one.
	if len(lines) != 2 {
		t.Fatal(lines)
	}
	for _, line := range lines {
		if line["operation"] != "geoip" || strings.Contains(line["error"].(string), "/") {
			t.Fatal(line)
		}
	}
}

func TestCountryReaderLogsInvalidAfterMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "country.mmdb")
	c := newCountryReader(path)
	lines := auditLines(t, func() {
		c.load()
		install(t, path, []byte("not a database"))
		c.load()
		c.load()
	})
	if len(lines) != 2 || lines[1]["error"] != "the country database is not valid" {
		t.Fatal(lines)
	}
}

func TestCountryReaderRetriesReadErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "country.mmdb")
	install(t, path, countryFixture(t))
	c := newCountryReader(path)
	c.read = func(io.Reader) ([]byte, error) { return nil, errors.New("input/output error") }
	lines := auditLines(t, func() {
		c.load()
		c.load()
		c.read = io.ReadAll
		c.load()
	})
	if len(lines) != 1 || c.lookup(fixtureIP) != "FI" {
		t.Fatal("not retried:", lines)
	}
}

func TestCountryReaderRefusesWhatIsNotAFile(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good")
	install(t, good, countryFixture(t))
	for name, create := range map[string]func(string) error{
		"FIFO":      func(p string) error { return syscall.Mkfifo(p, 0644) },
		"symlink":   func(p string) error { return os.Symlink(good, p) },
		"directory": func(p string) error { return os.Mkdir(p, 0755) },
		"oversize": func(p string) error {
			if err := os.WriteFile(p, countryFixture(t), 0644); err != nil {
				return err
			}
			return os.Truncate(p, 4*countryDBMaxBytes)
		},
	} {
		path := filepath.Join(dir, name)
		if err := create(path); err != nil {
			t.Fatal(err)
		}
		c := newCountryReader(path)
		c.read = func(r io.Reader) ([]byte, error) {
			data, err := io.ReadAll(r)
			if len(data) > countryDBMaxBytes+1 {
				t.Error(name, "read past the limit:", len(data))
			}
			return data, err
		}
		done := make(chan []map[string]any)
		go func() { done <- auditLines(t, c.load) }()
		select {
		case lines := <-done:
			if len(lines) != 1 || c.db.Load() != nil {
				t.Error(name, lines)
			}
		case <-time.After(10 * time.Second):
			t.Fatal(name, "hangs")
		}
	}
}

func TestCountryReaderSwapsUnderLookups(t *testing.T) {
	path := filepath.Join(t.TempDir(), "country.mmdb")
	install(t, path, countryFixture(t))
	other := otherFixture(t)
	c := newCountryReader(path)
	c.interval = time.Millisecond
	c.start()
	defer c.close()
	if c.lookup(fixtureIP) != "FI" {
		t.Fatal("not loaded when start returns")
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if got := c.lookup(fixtureIP); got != "FI" && got != "NO" {
					t.Error("lookup:", got)
					return
				}
			}
		}()
	}
	for _, step := range []struct {
		data []byte
		want string
	}{{other, "NO"}, {countryFixture(t), "FI"}, {other, "NO"}} {
		install(t, path, step.data)
		waitFor(t, "the reload", func() bool { return c.lookup(fixtureIP) == step.want })
	}
	close(stop)
	wg.Wait()
}

// countryAPI is a server on the fixture database, with visits recording.
func countryAPI(t *testing.T, path string) apiFixture {
	t.Helper()
	f := testAPIWithConfig(t, apiConfig{MaxUploadBytes: 2 << 20, MaxExtractBytes: 1 << 20, MaxEntries: 100, MinFreeBytes: 1, PublishLimit: 1000, CountryFile: path})
	f.a.country.load()
	startVisits(t, f)
	return f
}

func fixtureFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "country.mmdb")
	install(t, path, countryFixture(t))
	return path
}

func visitFrom(ip, header string) func(*http.Request) {
	return func(r *http.Request) {
		r.Header.Set("X-Fserver-Client-IP", ip)
		if header != "" {
			r.Header.Set("CF-IPCountry", header)
		}
	}
}

func newestCountry(t *testing.T, f apiFixture, token string) string {
	t.Helper()
	v := listVisits(t, f, token).Visits[0]
	if v.Country == nil {
		return ""
	}
	return *v.Country
}

func TestVisitCountryFromDatabase(t *testing.T) {
	f := countryAPI(t, fixtureFile(t))
	v := siteRelease(t, f, nil)
	for _, c := range []struct{ ip, header, want string }{
		{fixtureIP, "", "FI"},
		{"::ffff:203.0.113.9", "", "FI"},
		{"2001:db8::1", "", "EE"},
		{fixtureIP, "SE", "FI"},
		{"192.0.2.77", "SE", ""},
		{"192.0.2.77", "T1", ""},
		{"not an address", "SE", ""},
	} {
		if code := openLink(f, "/"+v.Token+"/", visitFrom(c.ip, c.header)); code != 204 {
			t.Fatal(code)
		}
		if got := newestCountry(t, f, v.Token); got != c.want {
			t.Errorf("%s with header %q = %q, want %q", c.ip, c.header, got, c.want)
		}
	}
}

func TestVisitCountryWithoutDatabase(t *testing.T) {
	f := countryAPI(t, filepath.Join(t.TempDir(), "country.mmdb"))
	v := siteRelease(t, f, nil)
	if code := openLink(f, "/"+v.Token+"/", visitFrom(fixtureIP, "SE")); code != 204 {
		t.Fatal(code)
	}
	if got := newestCountry(t, f, v.Token); got != "" {
		t.Fatal(got)
	}
}

func TestVisitCountryHeaderModeUnchanged(t *testing.T) {
	f := visitsAPI(t)
	v := siteRelease(t, f, nil)
	for header, want := range map[string]string{"SE": "SE", "T1": "Tor", "": ""} {
		openLink(f, "/"+v.Token+"/", visitFrom(fixtureIP, header))
		if got := newestCountry(t, f, v.Token); got != want {
			t.Errorf("%q = %q, want %q", header, got, want)
		}
	}
}

func TestVisitCountryLooksUpOnlyListedVisits(t *testing.T) {
	f := countryAPI(t, fixtureFile(t))
	var asked []netip.Addr
	f.a.country.find = func(db *countryDB, ip netip.Addr) string {
		asked = append(asked, ip)
		return db.country(ip)
	}
	v := siteRelease(t, f, nil)
	uri := "/" + v.Token + "/"
	bot := func(r *http.Request) { r.Header.Set("User-Agent", "Slackbot-LinkExpanding 1.0") }
	openLink(f, uri, visitFrom(fixtureIP, "SE"), bot)
	openLink(f, uri, visitFrom("2001:db8::1:2:3:4", ""))
	// The whole address, not the /64 of the rate limits.
	if len(asked) != 1 || asked[0] != netip.MustParseAddr("2001:db8::1:2:3:4") {
		t.Fatal("looked up:", asked)
	}
	settle(t, f)
	f = restartVisits(t, f, true)
	f.a.country.load()
	f.a.country.find = func(*countryDB, netip.Addr) string {
		t.Error("looked up with recording off")
		return ""
	}
	if openLink(f, uri, visitFrom(fixtureIP, "")) != 204 {
		t.Fatal("link refused")
	}
}

func TestVisitCountryKeepsOlderRecords(t *testing.T) {
	f := testAPI(t)
	v := siteRelease(t, f, nil)
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	old := &visitRecord{Version: 1, TotalVisits: 7, TotalBots: 3, Since: &at, LastVisit: &at,
		Days: []visitDay{{at.Format(time.DateOnly), 7, 3}}}
	for _, code := range []string{"ZZ", "Tor"} {
		old.Visits = append(old.Visits, storedVisit{At: at, Country: code, Browser: "Firefox", OS: "Linux"})
	}
	if err := writePrivateJSON(filepath.Join(f.a.s.root, "visits", v.Token+".json"), old); err != nil {
		t.Fatal(err)
	}
	startVisits(t, f)
	restart := func(path string) {
		t.Helper()
		f.a.cfg.CountryFile = path
		f = restartVisits(t, f, false)
		if f.a.country != nil {
			f.a.country.load()
		}
	}
	countries := func(total, bots int64, want ...string) {
		t.Helper()
		r := listVisits(t, f, v.Token)
		var got []string
		for _, visit := range r.Visits {
			if visit.Country != nil {
				got = append(got, *visit.Country)
			}
		}
		if r.Total != (visitCounts{total, bots}) || strings.Join(got, " ") != strings.Join(want, " ") {
			t.Fatal(r.Total, got)
		}
	}
	path := fixtureFile(t)
	restart(path)
	openLink(f, "/"+v.Token+"/", visitFrom(fixtureIP, "SE"))
	countries(8, 3, "FI", "Tor", "ZZ")
	restart(path)
	countries(8, 3, "FI", "Tor", "ZZ")
	restart("")
	countries(8, 3, "FI", "Tor", "ZZ")
}

func TestVisitCountryNeverKeepsTheAddress(t *testing.T) {
	f := countryAPI(t, fixtureFile(t))
	v := siteRelease(t, f, nil)
	openLink(f, "/"+v.Token+"/", visitFrom(fixtureIP, ""))
	openLink(f, "/"+v.Token+"/", visitFrom("2001:db8::abcd", ""))
	settle(t, f)
	answer := string(mcpTool(t, f, "list_visits", map[string]any{"token": v.Token}, false))
	info := string(mcpTool(t, f, "server_info", map[string]any{}, false))
	if err := f.a.visits.close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	file, err := os.ReadFile(filepath.Join(f.a.s.root, "visits", v.Token+".json"))
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"answer": answer, "file": string(file), "server_info": info} {
		for _, private := range []string{"203.0.113", "2001:db8", "abcd"} {
			if strings.Contains(text, private) {
				t.Fatalf("%s holds %q: %s", name, private, text)
			}
		}
	}
	if !strings.Contains(string(file), `"FI"`) || !strings.Contains(string(file), `"EE"`) {
		t.Fatal(string(file))
	}
}

func TestServerInfoCountry(t *testing.T) {
	info := func(f apiFixture, want string) {
		t.Helper()
		if got := string(mcpTool(t, f, "server_info", map[string]any{}, false)); !strings.Contains(got, `"country":`+want) {
			t.Fatal(got)
		}
	}
	info(testAPI(t), `{"database_date":null,"database_old":false,"source":"header"}`)
	info(countryAPI(t, filepath.Join(t.TempDir(), "none")), `{"database_date":null,"database_old":false,"source":"dbip"}`)
	f := countryAPI(t, fixtureFile(t))
	built := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	for age, old := range map[time.Duration]string{90 * 24 * time.Hour: "false", 90*24*time.Hour + time.Second: "true"} {
		f.a.country.now = func() time.Time { return built.Add(age) }
		info(f, `{"database_date":"2026-03-01","database_old":`+old+`,"source":"dbip"}`)
	}
}

func TestServeServiceFollowsTheCountryDatabase(t *testing.T) {
	path := fixtureFile(t)
	f := testAPIWithConfig(t, apiConfig{MinFreeBytes: 1, CountryFile: path})
	f.a.country.interval = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "http.sock")
	served := make(chan error, 1)
	go func() { served <- serveService(ctx, socket, f.a) }()
	waitFor(t, "the service", func() bool { return healthcheck(socket) == nil })
	if got := f.a.country.lookup(fixtureIP); got != "FI" {
		t.Fatal("not loaded before requests are served:", got)
	}
	install(t, path, otherFixture(t))
	waitFor(t, "the replaced database", func() bool { return f.a.country.lookup(fixtureIP) == "NO" })
	cancel()
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("serve did not stop")
	}
}

func TestServeCountrySource(t *testing.T) {
	for raw, want := range map[string]string{"": "", "header": "", "dbip": "/geoip/country.mmdb"} {
		t.Setenv("FSERVER_COUNTRY_SOURCE", raw)
		if path, err := envCountrySource("FSERVER_COUNTRY_SOURCE"); err != nil || path != want {
			t.Fatal(raw, path, err)
		}
	}
	s := testStore(t)
	t.Setenv("FSERVER_ROOT", s.root)
	t.Setenv("FSERVER_BASE_URL", s.baseURL)
	for _, raw := range []string{"DBIP", "cloudflare", "off", " dbip"} {
		t.Setenv("FSERVER_COUNTRY_SOURCE", raw)
		dir := t.TempDir()
		err := run([]string{"serve", "--socket", filepath.Join(dir, "http.sock"), "--token-file", filepath.Join(dir, "tokens.json")}, os.Stdout, os.Stderr)
		if err == nil || err.Error() != "FSERVER_COUNTRY_SOURCE must be header or dbip" {
			t.Fatalf("%q: %v", raw, err)
		}
	}
}

func TestVisitNoticeCreditsTheDatabaseInEveryMode(t *testing.T) {
	f := visitsAPI(t)
	v := siteRelease(t, f, nil)
	got := listVisits(t, f, v.Token).Notice
	for _, link := range []string{"IP Geolocation by DB-IP, https://db-ip.com,", "https://creativecommons.org/licenses/by/4.0/"} {
		if !strings.Contains(got, link) {
			t.Fatal(got)
		}
	}
}
