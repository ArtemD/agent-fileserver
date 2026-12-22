package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const visitUA = "Mozilla/5.0 (X11; Linux x86_64; rv:130.0) Gecko/20100101 SecretAgentText/1 Firefox/130.0"

func startVisits(t *testing.T, f apiFixture) {
	t.Helper()
	f.a.visits.start()
	t.Cleanup(func() { _ = f.a.visits.close(5 * time.Second) })
}

func visitsAPI(t *testing.T) apiFixture {
	t.Helper()
	f := testAPI(t)
	startVisits(t, f)
	return f
}

// restartVisits is a new server object on the same data, as after a restart.
func restartVisits(t *testing.T, f apiFixture, off bool) apiFixture {
	t.Helper()
	if err := f.a.visits.close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	cfg := f.a.cfg
	cfg.DisableVisits = off
	a, err := newAPIServer(f.a.s, f.tokens, cfg)
	if err != nil {
		t.Fatal(err)
	}
	f.a = a
	startVisits(t, f)
	return f
}

// openLink is the forward_auth request Caddy makes for a visitor's GET.
func openLink(f apiFixture, uri string, edit ...func(*http.Request)) int {
	r := httptest.NewRequest("GET", "/_internal/authorize", nil)
	r.Header.Set("X-Forwarded-Method", "GET")
	r.Header.Set("X-Forwarded-Uri", uri)
	r.Header.Set("X-Fserver-Client-IP", "192.0.2.77")
	r.Header.Set("User-Agent", visitUA)
	for _, e := range edit {
		e(r)
	}
	w := httptest.NewRecorder()
	f.a.ServeHTTP(w, r)
	return w.Code
}

// settle waits until the worker has taken every offered event and forgotten
// release. It takes nothing else before it is done with what it has.
func settle(t *testing.T, f apiFixture) {
	t.Helper()
	waitFor(t, "the visit worker", func() bool { return len(f.a.visits.events) == 0 && len(f.a.visits.forgets) == 0 })
}

func listVisits(t *testing.T, f apiFixture, token string) visitReport {
	t.Helper()
	settle(t, f)
	var r visitReport
	if err := json.Unmarshal(mcpTool(t, f, "list_visits", map[string]any{"token": token}, false), &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func refusedVisits(t *testing.T, f apiFixture, args map[string]any, want string) {
	t.Helper()
	var e apiErrorBody
	raw := mcpTool(t, f, "list_visits", args, true)
	if err := json.Unmarshal(raw, &e); err != nil || e.Error != want || e.Hint == "" {
		t.Fatalf("list_visits %v: %s, want %q with a hint", args, raw, want)
	}
}

func siteRelease(t *testing.T, f apiFixture, extra map[string]any) releaseView {
	t.Helper()
	v, _ := mcpView(t, f, "publish_files", fileArgs("index.html", "<p>hello", extra))
	return v
}

func TestListVisitsArgumentsAndLimit(t *testing.T) {
	f := visitsAPI(t)
	v := siteRelease(t, f, nil)
	for i := 0; i < visitDefaultReturned+1; i++ {
		if code := openLink(f, "/"+v.Token+"/"); code != 204 {
			t.Fatal("authorize:", code)
		}
	}
	got := listVisits(t, f, v.Token)
	if got.Token != v.Token || !got.Recording || got.RecordedSince == nil || got.Total.Visits != 51 || got.Stored != 51 ||
		got.Returned != 50 || len(got.Visits) != 50 || got.Limits != (visitLimits{1000, 90}) || got.Notice == "" {
		t.Fatalf("default: %+v", got)
	}
	for limit, returned := range map[int]int{1: 1, 1000: 51} {
		var r visitReport
		raw := mcpTool(t, f, "list_visits", map[string]any{"token": v.Token, "limit": limit}, false)
		if err := json.Unmarshal(raw, &r); err != nil || r.Returned != returned || len(r.Visits) != returned {
			t.Fatalf("limit %d: %s", limit, raw)
		}
	}
	for _, limit := range []any{0, -1, 1001, "5", 1.5, nil, true} {
		refusedVisits(t, f, map[string]any{"token": v.Token, "limit": limit}, "invalid list_visits arguments")
	}
	for _, args := range []map[string]any{{}, {"token": "short"}, {"token": v.Token, "since": "yesterday"}} {
		refusedVisits(t, f, args, "invalid list_visits arguments")
	}
	refusedVisits(t, f, map[string]any{"token": strings.Repeat("A", 22)}, "release not found")

	// The route takes no query and only GET, and is not public.
	target := "/_api/v1/releases/" + v.Token + "/visits"
	if w := f.do("DELETE", target, nil, "", ""); w.Code != 405 || w.Header().Get("Allow") != "GET" {
		t.Fatal("DELETE:", w.Code)
	}
	if w := f.do("GET", target+"?limit=1", nil, "", ""); w.Code != 404 {
		t.Fatal("query:", w.Code)
	}
	r := httptest.NewRequest("GET", target, nil)
	r.Header.Set("Authorization", "Bearer "+f.key)
	w := httptest.NewRecorder()
	f.a.ServeHTTP(w, r)
	if w.Code != 404 {
		t.Fatal("public:", w.Code)
	}
}

func TestListVisitsKeepsAccountsApart(t *testing.T) {
	f := visitsAPI(t)
	v := siteRelease(t, f, nil)
	openLink(f, "/"+v.Token+"/")
	settle(t, f)
	key := func(label, account string) apiFixture {
		_, k, err := f.tokens.Create(label, account, 0)
		if err != nil {
			t.Fatal(err)
		}
		return apiFixture{f.a, k, f.tokens}
	}
	refusedVisits(t, key("teammate", "teammate"), map[string]any{"token": v.Token}, "release not found")
	if got := listVisits(t, key("second", defaultAccount), v.Token); got.Total.Visits != 1 {
		t.Fatalf("second key of the account: %+v", got)
	}
}

func TestListVisitsCountsOnlyAllowedRequests(t *testing.T) {
	f := visitsAPI(t)
	v := siteRelease(t, f, map[string]any{"password": "test-password"})
	uri := "/" + v.Token + "/"
	auth := func(password string) func(*http.Request) {
		return func(r *http.Request) { r.SetBasicAuth("viewer", password) }
	}
	for _, got := range []int{openLink(f, uri), openLink(f, uri, auth("wrong-password"))} {
		if got != 401 {
			t.Fatal("refusal:", got)
		}
	}
	if got := listVisits(t, f, v.Token); got.Total != (visitCounts{}) {
		t.Fatalf("refused requests counted: %+v", got)
	}
	if openLink(f, uri, auth("test-password")) != 204 {
		t.Fatal("password refused")
	}
	if got := listVisits(t, f, v.Token); got.Total.Visits != 1 {
		t.Fatalf("allowed request: %+v", got)
	}

	// Expired and not yet swept: refused, so not counted, but still listed.
	m, err := f.a.s.info(v.Token)
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	m.ExpiresAt = &past
	if err = f.a.s.writeManifest(m); err != nil {
		t.Fatal(err)
	}
	if got := openLink(f, uri, auth("test-password")); got != 404 {
		t.Fatal("expired:", got)
	}
	if got := listVisits(t, f, v.Token); got.Total.Visits != 1 {
		t.Fatalf("expired request counted: %+v", got)
	}
}

func TestVisitAnswerAndFileHoldNoRequestText(t *testing.T) {
	f := visitsAPI(t)
	v := siteRelease(t, f, nil)
	openLink(f, "/"+v.Token+"/", func(r *http.Request) {
		r.Header.Set("Referer", "https://news.example.com/private-path?q=private-query")
		r.Header.Set("CF-IPCountry", "FI")
		r.Header.Set("X-Forwarded-For", "203.0.113.9")
		r.Header.Set("Cookie", "session=private-cookie")
	})
	settle(t, f)
	answer := string(mcpTool(t, f, "list_visits", map[string]any{"token": v.Token}, false))
	if err := f.a.visits.close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	file, err := os.ReadFile(filepath.Join(f.a.s.root, "visits", v.Token+".json"))
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"answer": answer, "file": string(file)} {
		if !strings.Contains(text, `"news.example.com"`) || !strings.Contains(text, `"FI"`) || !strings.Contains(text, `"Firefox"`) {
			t.Fatal(name, "misses the reduced values:", text)
		}
		for _, private := range []string{"192.0.2.77", "203.0.113.9", "SecretAgentText", "Mozilla", "private-"} {
			if strings.Contains(text, private) {
				t.Fatalf("%s holds %q: %s", name, private, text)
			}
		}
	}
}

func TestVisitsFollowTheRelease(t *testing.T) {
	f := visitsAPI(t)
	kept, deleted, expired := siteRelease(t, f, nil), siteRelease(t, f, nil), siteRelease(t, f, nil)
	for _, v := range []releaseView{kept, deleted, expired} {
		openLink(f, "/"+v.Token+"/")
	}
	// Update in place keeps the visits, and a restart reads them back.
	mcpView(t, f, "publish_files", fileArgs("index.html", "<p>new", map[string]any{"token": kept.Token}))
	openLink(f, "/"+kept.Token+"/")
	if got := listVisits(t, f, kept.Token); got.Total.Visits != 2 {
		t.Fatalf("after update: %+v", got)
	}
	f = restartVisits(t, f, false)
	if got := listVisits(t, f, kept.Token); got.Total.Visits != 2 || got.Stored != 2 {
		t.Fatalf("after restart: %+v", got)
	}

	path := func(v releaseView) string { return filepath.Join(f.a.s.root, "visits", v.Token+".json") }
	for _, v := range []releaseView{deleted, expired} {
		if _, err := os.Stat(path(v)); err != nil {
			t.Fatal(err)
		}
	}
	gone := func(v releaseView) {
		t.Helper()
		waitFor(t, "the visit record to go", func() bool { return !exists(path(v)) })
		refusedVisits(t, f, map[string]any{"token": v.Token}, "release not found")
	}
	mcpTool(t, f, "delete_release", map[string]any{"token": deleted.Token}, false)
	gone(deleted)
	m, err := f.a.s.info(expired.Token)
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	m.ExpiresAt = &past
	if err = f.a.s.writeManifest(m); err != nil {
		t.Fatal(err)
	}
	// A kept release holds on to its visits after expiry.
	if n, err := f.a.sweepExpired(time.Now()); n != 0 || err != nil || !exists(path(expired)) {
		t.Fatal("kept release swept or visits lost:", n, err)
	}
	m.AfterExpiry = afterExpiryDelete
	if err = f.a.s.writeManifest(m); err != nil {
		t.Fatal(err)
	}
	if n, err := f.a.sweepExpired(time.Now()); n != 1 || err != nil {
		t.Fatal("sweep:", n, err)
	}
	gone(expired)
	if !exists(path(kept)) {
		t.Fatal("the other release lost its visits")
	}
}

func TestVisitsRecordingOff(t *testing.T) {
	f := visitsAPI(t)
	v := siteRelease(t, f, nil)
	openLink(f, "/"+v.Token+"/")
	settle(t, f)
	info := func() string { return string(mcpTool(t, f, "server_info", map[string]any{}, false)) }
	if got := info(); !strings.Contains(got, `"visits":{"country":{"database_date":null,"database_old":false,"source":"header"},"max_days":90,"max_visits":1000,"recording":true}`) {
		t.Fatal(got)
	}
	f = restartVisits(t, f, true)
	if got := info(); !strings.Contains(got, `"visits":{"country":{"database_date":null,"database_old":false,"source":"header"},"max_days":90,"max_visits":1000,"recording":false}`) {
		t.Fatal(got)
	}
	if openLink(f, "/"+v.Token+"/") != 204 {
		t.Fatal("link refused")
	}
	if got := listVisits(t, f, v.Token); got.Recording || got.Total.Visits != 1 || got.Stored != 1 || got.Gap == nil || got.Gap.To != nil {
		t.Fatalf("recording off: %+v", got)
	}
}

func TestAuthorizeNeverWaitsForTheVisitWorker(t *testing.T) {
	f := testAPI(t)
	v := siteRelease(t, f, nil)
	entered, resume := make(chan struct{}, 1), make(chan struct{})
	now := f.a.visits.now
	f.a.visits.now = func() time.Time {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-resume
		return now()
	}
	startVisits(t, f)
	defer close(resume)
	<-entered
	done := make(chan int)
	go func() {
		allowed := 0
		for i := 0; i < visitEventQueue+10; i++ {
			if openLink(f, "/"+v.Token+"/") == 204 {
				allowed++
			}
		}
		done <- allowed
	}()
	select {
	case n := <-done:
		if n != visitEventQueue+10 || f.a.visits.dropped.Load() == 0 {
			t.Fatal("allowed:", n, "dropped:", f.a.visits.dropped.Load())
		}
	case <-time.After(30 * time.Second):
		t.Fatal("authorization waited for the visit worker")
	}
}

func TestListVisitsUnreadableRecord(t *testing.T) {
	f := visitsAPI(t)
	v := siteRelease(t, f, nil)
	// A newer version's file is left alone and cannot be answered from.
	path := filepath.Join(f.a.s.root, "visits", v.Token+".json")
	if err := os.WriteFile(path, []byte(`{"version":2}`), 0600); err != nil {
		t.Fatal(err)
	}
	refusedVisits(t, f, map[string]any{"token": v.Token}, "could not read visit records")
	if !exists(path) {
		t.Fatal("record removed")
	}
}

func TestServeServiceSavesVisitsAtStop(t *testing.T) {
	f := testAPI(t)
	v := siteRelease(t, f, nil)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "http.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- serveService(ctx, socket, f.a) }()
	waitFor(t, "the service", func() bool { return healthcheck(socket) == nil })
	openLink(f, "/"+v.Token+"/")
	cancel()
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("serve did not stop")
	}
	// Well before the first periodic flush, so only the stop can have written it.
	data, err := os.ReadFile(filepath.Join(f.a.s.root, "visits", v.Token+".json"))
	if err != nil || !strings.Contains(string(data), `"total_visits":1`) {
		t.Fatalf("record at stop: %s %v", data, err)
	}
}

func TestServeRefusesUnclearVisitSetting(t *testing.T) {
	for raw, want := range map[string]bool{"": true, "true": true, "false": false} {
		t.Setenv("FSERVER_RECORD_VISITS", raw)
		if on, err := envSwitch("FSERVER_RECORD_VISITS"); err != nil || on != want {
			t.Fatal(raw, on, err)
		}
	}
	s := testStore(t)
	t.Setenv("FSERVER_ROOT", s.root)
	t.Setenv("FSERVER_BASE_URL", s.baseURL)
	for _, raw := range []string{"False", "0", "off", "yes", " false"} {
		t.Setenv("FSERVER_RECORD_VISITS", raw)
		dir := t.TempDir()
		err := run([]string{"serve", "--socket", filepath.Join(dir, "http.sock"), "--token-file", filepath.Join(dir, "tokens.json")}, os.Stdout, os.Stderr)
		if err == nil || err.Error() != "FSERVER_RECORD_VISITS must be true or false" {
			t.Fatalf("%q: %v", raw, err)
		}
	}
}
