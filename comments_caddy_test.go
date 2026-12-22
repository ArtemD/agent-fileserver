package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The comment routes through the repository's Caddy configuration, in front of
// the real service: browser-shaped requests reach it without forged or other
// credentials, bodies are capped, and no spelling of the paths serves a file.
func TestCaddyCommentRoutes(t *testing.T) {
	binary := os.Getenv("FSERVER_TEST_CADDY_BIN")
	if binary == "" {
		t.Skip("set FSERVER_TEST_CADDY_BIN to the pinned Caddy binary")
	}
	for mode, clientIP := range map[string]string{"proxy": "198.51.100.7", "direct": "127.0.0.1"} {
		t.Run(mode, func(t *testing.T) { checkCaddyComments(t, binary, mode, clientIP) })
	}
}

func checkCaddyComments(t *testing.T, binary, mode, clientIP string) {
	f := testComments(t)
	seen := make(chan http.Header, 64) // what reached the service, on the comment paths
	drained := make(chan int64, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Drain") != "" {
			n, _ := io.Copy(io.Discard, r.Body)
			drained <- n
			w.WriteHeader(204)
			return
		}
		if commentsPath(r.URL.Path) {
			select {
			case seen <- r.Header.Clone():
			default:
			}
		}
		f.a.ServeHTTP(w, r)
	}))
	t.Cleanup(upstream.Close)
	addr, access, stderr := startCaddy(t, binary, mode, upstream.URL)
	client := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{DisableCompression: true, DisableKeepAlives: true}}
	do := func(method, path string, body io.Reader, header ...string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, "http://"+addr+path, body)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth("viewer", commentPassword)
		req.Header.Set("X-Forwarded-For", "198.51.100.7")
		if method == "POST" {
			req.Header.Set("X-Fserver-Comment", "1")
			req.Header.Set("Origin", commentOrigin)
			req.Header.Set("Sec-Fetch-Site", "same-origin")
		}
		for i := 0; i+1 < len(header); i += 2 {
			// The map directly: the name goes out in the case written here.
			req.Header[header[i]] = []string{header[i+1]}
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		if got := res.Header.Values("Cache-Control"); len(got) != 1 {
			t.Errorf("%s %s: Cache-Control %q, want exactly one", method, path, got)
		}
		for name := range res.Header {
			if strings.HasPrefix(name, "Access-Control-") {
				t.Errorf("%s %s: CORS header %s", method, path, name)
			}
		}
		return res, data
	}
	want := func(res *http.Response, body []byte, status int, cache string) {
		t.Helper()
		if res.StatusCode != status || cache != "" && res.Header.Get("Cache-Control") != cache {
			t.Fatalf("%s %s: status %d, Cache-Control %q: %.200s", res.Request.Method, res.Request.URL.Path,
				res.StatusCode, res.Header.Get("Cache-Control"), body)
		}
	}

	res, body := do("GET", "/_fserver-comments.js", nil, "Authorization", "")
	want(res, body, 200, "public, no-cache")
	if !bytes.Equal(body, commentScript) || res.Header.Get("Content-Type") != "text/javascript; charset=utf-8" {
		t.Fatal("not the script")
	}
	res, body = do("GET", "/_fserver-comments.js?x=1", nil, "If-None-Match", res.Header.Get("ETag"))
	want(res, body, 304, "public, no-cache")
	for len(seen) > 0 {
		<-seen
	}

	// Forged helper headers and other credentials stop at Caddy; the header
	// that proves a write comes from the script passes.
	res, body = do("POST", f.base+"/screenshots", bytes.NewReader(testPNG(t, 2, 2)), "Content-Type", "image/png",
		"X-Fserver-Client-IP", "203.0.113.1", "x-fserver-client-ip", "203.0.113.2", "X-Fserver-Content-Root", ".",
		"X-FSERVER-CACHE-CONTROL", "public", "Cookie", "a=SYNTHETIC", "X-Auth-Token", "SYNTHETIC")
	want(res, body, 201, "no-store")
	got := <-seen
	if ip := got.Values("X-Fserver-Client-Ip"); !slices.Equal(ip, []string{clientIP}) {
		t.Errorf("client IP %q, want %s", ip, clientIP)
	}
	for name, values := range got {
		switch {
		case name == "X-Fserver-Client-Ip" || name == "X-Fserver-Comment":
		case strings.HasPrefix(name, "X-Fserver-"), name == "Cookie", name == "X-Auth-Token":
			t.Errorf("forwarded %s: %q", name, values)
		}
	}
	if !slices.Equal(got.Values("X-Fserver-Comment"), []string{"1"}) || got.Get("Authorization") == "" || got.Get("Origin") != commentOrigin {
		t.Errorf("headers the service needs: %v", got)
	}
	var shot struct{ ID string }
	if err := json.Unmarshal(body, &shot); err != nil {
		t.Fatal(err)
	}

	post := commentPost(visitorID(1), `"screenshot":"`+shot.ID+`"`, `"text2":""`)
	res, body = do("POST", f.base, bytes.NewReader(post), "Content-Type", "application/json")
	want(res, body, 400, "no-store") // an unknown field
	post = []byte(`{"id":"` + visitorID(1) + `","name":"SECRET_NAME","text":"SECRET_TEXT","page":"","screenshot":"` + shot.ID + `"}`)
	res, body = do("POST", f.base, bytes.NewReader(post), "Content-Type", "application/json")
	want(res, body, 201, "no-store")
	res, body = do("POST", f.base, bytes.NewReader(post), "Content-Type", "application/json")
	want(res, body, 200, "no-store")
	res, body = do("GET", f.base, nil)
	want(res, body, 200, "private, no-cache")
	if !bytes.Contains(body, []byte("SECRET_TEXT")) || res.Header.Get("ETag") == "" {
		t.Fatalf("list %s", body)
	}
	res, body = do("GET", f.base, nil, "If-None-Match", res.Header.Get("ETag"))
	want(res, body, 304, "private, no-cache")
	res, body = do("GET", f.base+"/screenshots/"+shot.ID, nil)
	want(res, body, 200, "private, no-cache")
	if !bytes.HasPrefix(body, pngMagic) || res.Header.Get("Content-Security-Policy") != "default-src 'none'; sandbox" ||
		res.Header.Get("Cross-Origin-Resource-Policy") != "same-origin" || res.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("image headers %v", res.Header)
	}
	res, body = do("GET", f.base, nil, "Authorization", "")
	want(res, body, 401, "no-store")
	if res.Header.Get("WWW-Authenticate") != "" {
		t.Error("a password challenge reached the browser")
	}
	res, body = do("OPTIONS", f.base, nil, "Origin", "https://other.test", "Access-Control-Request-Method", "POST")
	want(res, body, 405, "no-store")

	// Past the image limit the service answers. One byte past, chunked, so that
	// it reads everything and only that can tell the size.
	res, body = do("POST", f.base+"/screenshots", io.MultiReader(bytes.NewReader(make([]byte, commentImageInput+1))), "Content-Type", "image/png")
	want(res, body, 413, "no-store")
	if !bytes.Contains(body, []byte("image is too large")) {
		t.Errorf("service limit: %s", body)
	}
	// Caddy's own cap: a service that reads everything never gets more. The
	// sender may see the connection cut while it is still writing.
	req, err := http.NewRequest("POST", "http://"+addr+f.base+"/screenshots", io.MultiReader(bytes.NewReader(make([]byte, 3<<20))))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Test-Drain", "1")
	if res, err := client.Do(req); err == nil {
		_ = res.Body.Close()
	}
	select {
	case n := <-drained:
		if n > 2100<<10 {
			t.Errorf("%d bytes reached the service", n)
		}
	case <-time.After(10 * time.Second):
		t.Error("the large body never reached the service")
	}

	// send writes the request target as given, which net/http would normalise.
	send := func(method, target string) int {
		t.Helper()
		conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
		request := method + " " + target + " HTTP/1.1\r\nHost: " + addr + "\r\nConnection: close\r\nContent-Length: 0\r\n" +
			"Authorization: Basic " + basicViewer(commentPassword) + "\r\nX-Fserver-Comment: 1\r\n\r\n"
		if _, err = io.WriteString(conn, request); err != nil {
			t.Fatal(err)
		}
		res, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: method})
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	token := f.token
	for _, target := range []string{
		"//_fserver-comments.js", "/x/../_fserver-comments.js", "/_fserver-comments%2Ejs", "/%5Ffserver-comments.js",
		"/_FSERVER-COMMENTS.JS", "/_fserver-comments.js/", "/_fserver-comments", "/_fserver", "/_fserver-comments.json",
		"/x/_fserver-comments.js",
		"//" + token + "/_fserver-comments", "/" + token + "//_fserver-comments", "/" + token + "/x/../_fserver-comments",
		"/" + token + "/%5Ffserver-comments", "/" + token + "%2F_fserver-comments", "/" + token + "/_fserver-comments/",
		"/" + token + "/_FSERVER-comments", "/" + token + "/_fserver-comments/.env", "/" + token + "/_fserver-comments%2Fscreenshots",
		"/" + token + "/sub/_fserver-comments", "/" + token + "/_fserver", "/" + token + "/_fserver-comments/screenshots/%2e%2e",
	} {
		for _, method := range []string{"GET", "HEAD"} {
			if status := send(method, target); status != 404 {
				t.Errorf("%s %s: status %d, want 404", method, target, status)
			}
		}
		if status := send("POST", target); status != 404 && status != 405 {
			t.Errorf("POST %s: status %d", target, status)
		}
	}

	// The logs hold the request lines, never the password or what was written.
	var accessLog []byte
	waitFor(t, "the access log", func() bool {
		accessLog, _ = os.ReadFile(access)
		return bytes.Count(accessLog, []byte("_fserver-comments")) >= 8
	})
	for _, secret := range []string{commentPassword, basicViewer(commentPassword), "SECRET_NAME", "SECRET_TEXT", "SYNTHETIC"} {
		// Caddy hides Authorization and Cookie itself, X-Auth-Token by filter.
		if bytes.Contains(accessLog, []byte(secret)) || strings.Contains(stderr.String(), secret) {
			t.Errorf("a log holds %s", strconv.Quote(secret))
		}
	}
}
