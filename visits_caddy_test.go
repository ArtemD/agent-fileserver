package main

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// startVisitCaddy runs the repository's Caddyfile for mode over the store's
// public directory, in front of the service.
func startVisitCaddy(t *testing.T, binary, mode string, a *apiServer) string {
	t.Helper()
	upstream := httptest.NewServer(a)
	t.Cleanup(upstream.Close)
	dir := t.TempDir()
	addr := freeAddr(t)
	replace := strings.NewReplacer(
		"unix//run/agent-fileserver-api/http.sock", strings.TrimPrefix(upstream.URL, "http://"),
		"/var/log/agent-fileserver/access.json", filepath.Join(dir, "access.json"),
		"/data/caddy", filepath.Join(dir, "state"),
		"/srv/public", a.s.public,
		"http://:8000", "http://"+addr,
		"http://127.0.0.1:8000", "http://"+freeAddr(t),
	)
	for _, name := range []string{"Caddyfile." + mode, "routes.caddy"} {
		raw, err := os.ReadFile(filepath.Join("deploy", "caddy", name))
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(dir, name), []byte(replace.Replace(string(raw))), 0600); err != nil {
			t.Fatal(err)
		}
	}
	logs := &lockedBuffer{}
	cmd := exec.Command(binary, "run", "--config", filepath.Join(dir, "Caddyfile."+mode), "--adapter", "caddyfile")
	cmd.Env = append(os.Environ(), "FSERVER_DOMAIN=http://"+addr, "FSERVER_TRUSTED_PROXIES=127.0.0.1/32",
		"HOME="+dir, "XDG_DATA_HOME="+dir, "XDG_CONFIG_HOME="+dir)
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	client := &http.Client{Timeout: time.Second}
	waitFor(t, "Caddy to start", func() bool {
		res, err := client.Get("http://" + addr + "/robots.txt")
		if err == nil {
			_ = res.Body.Close()
		}
		return err == nil
	})
	return "http://" + addr
}

// visitRequest is a browser navigation unless head changes it: an empty value
// removes a header, several values are sent as several header lines.
type visitRequest struct {
	method, path string
	head         map[string][]string
	status       int
}

// Sending a request with real Caddy, then counting: forward_auth waits for the
// service's answer, so the visit has been offered when the response arrives.
func TestCaddyVisits(t *testing.T) {
	binary := os.Getenv("FSERVER_TEST_CADDY_BIN")
	if binary == "" {
		t.Skip("set FSERVER_TEST_CADDY_BIN to the pinned Caddy binary")
	}
	for _, mode := range []string{"proxy", "direct"} {
		t.Run(mode, func(t *testing.T) { checkCaddyVisits(t, binary, mode) })
	}
}

// Which address is looked up is decided by Caddy: a caller chooses neither it
// nor the country.
func TestCaddyVisitCountry(t *testing.T) {
	binary := os.Getenv("FSERVER_TEST_CADDY_BIN")
	if binary == "" {
		t.Skip("set FSERVER_TEST_CADDY_BIN to the pinned Caddy binary")
	}
	// The test reaches Caddy from 127.0.0.1, the trusted frontend of proxy mode;
	// its rightmost untrusted address is the visitor. Direct mode sees 127.0.0.1.
	for mode, want := range map[string]string{"proxy": "FI", "direct": ""} {
		t.Run(mode, func(t *testing.T) {
			f := countryAPI(t, fixtureFile(t))
			v := siteRelease(t, f, nil)
			base := startVisitCaddy(t, binary, mode, f.a)
			client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
			visit := func(forwarded, want string) {
				t.Helper()
				r, err := http.NewRequest("GET", base+"/"+v.Token+"/", nil)
				if err != nil {
					t.Fatal(err)
				}
				r.Header.Set("User-Agent", visitUA)
				r.Header.Set("Sec-Fetch-Dest", "document")
				r.Header.Set("X-Fserver-Client-IP", "2001:db8::1") // EE
				r.Header.Set("CF-IPCountry", "SE")
				r.Header.Set("X-Forwarded-For", forwarded)
				res, err := client.Do(r)
				if err != nil {
					t.Fatal(err)
				}
				_ = res.Body.Close()
				if res.StatusCode != 200 {
					t.Fatal(res.Status)
				}
				if got := newestCountry(t, f, v.Token); got != want {
					t.Errorf("X-Forwarded-For %q: country %q, want %q", forwarded, got, want)
				}
			}
			visit("203.0.113.9", want)
			// A forged prefix, then the address the frontend appended.
			visit("2001:db8::2, 203.0.113.9", want)
			visit("203.0.113.9, 192.0.2.1", "")
		})
	}
}

func checkCaddyVisits(t *testing.T, binary, mode string) {
	f := visitsAPI(t)
	publish := func(extra map[string]any, paths ...string) string {
		var files []any
		for _, p := range paths {
			files = append(files, map[string]any{"path": p, "content_base64": base64.StdEncoding.EncodeToString([]byte("<p>0123456789 " + p))})
		}
		args := map[string]any{"files": files, "idempotency_key": requestID()}
		for k, v := range extra {
			args[k] = v
		}
		v, _ := mcpView(t, f, "publish_files", args)
		return v.Token
	}
	site := publish(nil, "index.html", "style.css", "logo.png", "docs/index.html", "docs/page.html", "café page.html", "plain/data.txt", "noext")
	spa := publish(map[string]any{"spa": true}, "index.html", "app.js", "assets/data.txt")
	private := publish(map[string]any{"password": "test-password"}, "index.html")
	base := startVisitCaddy(t, binary, mode, f.a)

	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, DisableCompression: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	send := func(t *testing.T, q visitRequest) *http.Response {
		t.Helper()
		if q.method == "" {
			q.method = "GET"
		}
		r, err := http.NewRequest(q.method, base+q.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("User-Agent", visitUA)
		r.Header.Set("Accept", "text/html,application/xhtml+xml,*/*;q=0.8")
		r.Header.Set("Sec-Fetch-Dest", "document")
		for name, values := range q.head {
			r.Header.Del(name)
			for _, v := range values {
				if v != "" {
					r.Header.Add(name, v)
				}
			}
		}
		res, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		if res.StatusCode != q.status {
			t.Fatalf("%s %s: status %d (Location %q), want %d", q.method, q.path, res.StatusCode, res.Header.Get("Location"), q.status)
		}
		return res
	}
	h := func(pairs ...string) map[string][]string {
		m := map[string][]string{}
		for i := 0; i < len(pairs); i += 2 {
			m[pairs[i]] = append(m[pairs[i]], pairs[i+1])
		}
		return m
	}
	root, app := "/"+site+"/", "/"+spa+"/"
	etag := send(t, visitRequest{path: root, status: 200}).Header.Get("Etag")
	if etag == "" {
		t.Fatal("no ETag")
	}
	asset := h("Sec-Fetch-Dest", "style", "Accept", "text/css,*/*;q=0.1")
	old := h("Sec-Fetch-Dest", "", "Accept", "image/avif,*/*;q=0.8") // a browser without fetch metadata

	for _, c := range []struct {
		name         string
		token        string
		requests     []visitRequest
		visits, bots int64
	}{
		{"page with assets", site, []visitRequest{{path: root, status: 200}, {path: root + "style.css", head: asset, status: 200}, {path: root + "logo.png", head: old, status: 200}}, 1, 0},
		{"page and assets without fetch metadata", site, []visitRequest{{path: root, head: h("Sec-Fetch-Dest", ""), status: 200}, {path: root + "style.css", head: old, status: 200}, {path: root + "logo.png", head: old, status: 200}}, 1, 0},
		{"page URL without the slash", site, []visitRequest{{path: "/" + site, status: 308}, {path: root, status: 200}}, 1, 0},
		{"directory without the slash", site, []visitRequest{{path: root + "docs", status: 308}, {path: root + "docs/", status: 200}}, 1, 0},
		{"index.html", site, []visitRequest{{path: root + "index.html", status: 200}}, 1, 0},
		{"nested page", site, []visitRequest{{path: root + "docs/page.html", status: 200}}, 1, 0},
		{"file with a slash", site, []visitRequest{{path: root + "docs/page.html/", status: 308}}, 0, 0},
		{"percent-encoded name", site, []visitRequest{{path: root + "caf%C3%A9%20page.html", status: 200}}, 1, 0},
		{"encoded slash", site, []visitRequest{{path: root + "docs%2Fpage.html", status: 200}}, 1, 0},
		{"query", site, []visitRequest{{path: root + "?utm=1", status: 200}}, 1, 0},
		{"missing page", site, []visitRequest{{path: root + "nope.html", status: 404}, {path: root + "nope", status: 404}}, 0, 0},
		{"directory without index", site, []visitRequest{{path: root + "plain/", status: 404}}, 0, 0},
		{"SPA root and route", spa, []visitRequest{{path: app + "settings/profile", status: 200}}, 1, 0},
		{"SPA route with a slash", spa, []visitRequest{{path: app + "settings/", status: 200}}, 1, 0},
		{"SPA route below a file", spa, []visitRequest{{path: app + "app/", status: 200}}, 1, 0},
		{"SPA missing asset", spa, []visitRequest{{path: app + "missing.js", status: 404}, {path: app + "v1.2/route", status: 404}}, 0, 0},
		{"SPA directory without index", spa, []visitRequest{{path: app + "assets/", status: 404}}, 0, 0},
		{"HEAD", site, []visitRequest{{method: "HEAD", path: root, status: 200}}, 0, 0},
		{"caller claims GET on a HEAD", site, []visitRequest{{method: "HEAD", path: root, head: h("X-Forwarded-Method", "GET"), status: 200}}, 0, 0},
		{"caller claims HEAD on a GET", site, []visitRequest{{path: root, head: h("X-Forwarded-Method", "HEAD"), status: 200}}, 1, 0},
		{"caller claims the page for an asset", site, []visitRequest{{path: root + "style.css", head: h("X-Forwarded-Uri", root, "Sec-Fetch-Dest", "style"), status: 200}}, 0, 0},
		{"caller claims an asset for the page", site, []visitRequest{{path: root, head: h("X-Forwarded-Uri", root+"style.css", "Sec-Fetch-Dest", "", "Accept", "*/*"), status: 200}}, 1, 0},
		{"caller claims a public link for a protected one", private, []visitRequest{{path: "/" + private + "/", head: h("X-Forwarded-Uri", root, "X-Forwarded-Method", "GET"), status: 401}}, 0, 0},
		{"revalidation", site, []visitRequest{{path: root, head: h("If-None-Match", etag), status: 304}}, 1, 0},
		{"range from the start", site, []visitRequest{{path: root, head: h("Range", "bytes=0-3"), status: 206}}, 1, 0},
		{"later ranges", site, []visitRequest{{path: root, head: h("Range", "bytes=4-7"), status: 206}, {path: root, head: h("Range", "bytes=-4"), status: 206}}, 0, 0},
		{"prefetch", site, []visitRequest{{path: root, head: h("Sec-Purpose", "prefetch;prerender"), status: 200}}, 0, 0},
		{"frame", site, []visitRequest{{path: root, head: h("Sec-Fetch-Dest", "iframe"), status: 200}}, 0, 0},
		{"bot", site, []visitRequest{{path: root, head: h("User-Agent", "Slackbot-LinkExpanding 1.0"), status: 200}}, 0, 1},
		{"no user agent", site, []visitRequest{{path: root, head: h("User-Agent", ""), status: 200}}, 0, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := listVisits(t, f, c.token).Total
			for _, q := range c.requests {
				send(t, q)
			}
			after := listVisits(t, f, c.token).Total
			if got := (visitCounts{after.Visits - before.Visits, after.Bots - before.Bots}); got != (visitCounts{c.visits, c.bots}) {
				t.Fatalf("counted %+v, want %d visits and %d bots", got, c.visits, c.bots)
			}
		})
	}

	// What Cloudflare and the browser send reaches the service unchanged.
	newest := func(head map[string][]string) visitListed {
		t.Helper()
		send(t, visitRequest{path: root, head: head, status: 200})
		return listVisits(t, f, site).Visits[0]
	}
	got := newest(h("CF-IPCountry", "FI", "Referer", "https://www.news.example.com/a?b=c"))
	if got.Country == nil || *got.Country != "FI" || got.Referrer == nil || *got.Referrer != "news.example.com" || got.Browser != "Firefox" || got.OS != "Linux" {
		t.Fatalf("headers: %+v", got)
	}
	for _, values := range [][]string{{"SE", "NO"}, {"SE", "SE"}} {
		if got = newest(map[string][]string{"CF-IPCountry": values}); got.Country != nil {
			t.Fatalf("duplicate country %v: %s", values, *got.Country)
		}
	}
}
