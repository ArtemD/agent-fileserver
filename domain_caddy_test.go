package main

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type domainSeen struct {
	method, target string
	header         http.Header
}

// Caddy sends exactly "/" and "/favicon.ico", with or without a query, to one
// fixed internal path each, without the caller's credentials or identity
// headers. Every other spelling stays with Caddy, as do writes.
func TestCaddyDomainRoutes(t *testing.T) {
	binary := os.Getenv("FSERVER_TEST_CADDY_BIN")
	if binary == "" {
		t.Skip("set FSERVER_TEST_CADDY_BIN to the pinned Caddy binary")
	}
	for mode, clientIP := range map[string]string{"proxy": "198.51.100.7", "direct": "127.0.0.1"} {
		t.Run(mode, func(t *testing.T) { checkCaddyDomainRoutes(t, binary, mode, clientIP) })
	}
}

func checkCaddyDomainRoutes(t *testing.T, binary, mode, clientIP string) {
	// Not t.TempDir: a Unix socket path must stay short.
	dir, err := os.MkdirTemp("", "fs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "api.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	seen := make(chan domainSeen, 16)
	stub := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- domainSeen{r.Method, r.RequestURI, r.Header.Clone()}
		switch {
		case r.URL.RawQuery == "bare":
			w.WriteHeader(404) // no Cache-Control: Caddy's default applies
		case r.URL.Path == "/_internal/front-page":
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Location", "https://example.com/landing")
			w.WriteHeader(302)
		default:
			w.Header().Set("Cache-Control", "public, no-cache")
			w.Header().Set("Content-Type", "image/png")
			_, _ = io.WriteString(w, "icon")
		}
	})}
	go func() { _ = stub.Serve(ln) }()
	t.Cleanup(func() { _ = stub.Close() })
	addr, _, _ := startCaddy(t, binary, mode, "unix/"+socket)

	// send writes the request target as given, which net/http would normalise.
	send := func(t *testing.T, method, target string, header ...string) *http.Response {
		t.Helper()
		conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
		lines := append([]string{method + " " + target + " HTTP/1.1", "Host: " + addr, "Connection: close", "Content-Length: 0"}, header...)
		if _, err = io.WriteString(conn, strings.Join(lines, "\r\n")+"\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		res, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: method})
		if err != nil {
			t.Fatal(err)
		}
		if got := res.Header.Values("Cache-Control"); len(got) != 1 {
			t.Errorf("%s %s: Cache-Control %q, want exactly one", method, target, got)
		}
		return res
	}
	untouched := func(t *testing.T, what string) {
		t.Helper()
		select {
		case got := <-seen:
			t.Errorf("%s reached the service as %s %s", what, got.method, got.target)
		default:
		}
	}
	forged := []string{
		"Authorization: Bearer SYNTHETIC", "Cookie: a=SYNTHETIC", "X-Auth-Token: SYNTHETIC",
		"X-Fserver-Client-IP: 203.0.113.1", "x-fserver-client-ip: 203.0.113.2",
		"X-Fserver-Content-Root: .", "X-FSERVER-CACHE-CONTROL: public", "X-Fserver-Other: 1",
		"X-Forwarded-For: 198.51.100.7", "X-Forwarded-Uri: /_internal/authorize",
	}

	t.Run("routed", func(t *testing.T) {
		for _, c := range []struct {
			target, internal, cache string
			status                  int
		}{
			{"/", "/_internal/front-page", "no-store", 302},
			{"/?", "/_internal/front-page", "no-store", 302},
			{"/?utm=1&next=%2F_internal%2Fauthorize", "/_internal/front-page?utm=1&next=%2F_internal%2Fauthorize", "no-store", 302},
			{"/?bare", "/_internal/front-page?bare", "no-store", 404},
			{"/favicon.ico", "/_internal/favicon", "public, no-cache", 200},
			{"/favicon.ico?", "/_internal/favicon", "public, no-cache", 200},
			{"/favicon.ico?v=2", "/_internal/favicon?v=2", "public, no-cache", 200},
			{"/favicon.ico?bare", "/_internal/favicon?bare", "no-store", 404},
		} {
			for _, method := range []string{"GET", "HEAD"} {
				res := send(t, method, c.target, forged...)
				if res.StatusCode != c.status || res.Header.Get("Cache-Control") != c.cache {
					t.Errorf("%s %s: status %d, Cache-Control %q", method, c.target, res.StatusCode, res.Header.Get("Cache-Control"))
				}
				select {
				case got := <-seen:
					// A bare "?" may or may not survive the rewrite.
					if got.method != method || strings.TrimSuffix(got.target, "?") != c.internal {
						t.Errorf("%s %s reached the service as %s %s", method, c.target, got.method, got.target)
					}
					for name, values := range got.header {
						switch {
						case name == "X-Fserver-Client-Ip":
						case strings.HasPrefix(name, "X-Fserver-"), name == "Authorization", name == "Cookie", name == "X-Auth-Token":
							t.Errorf("%s %s forwarded %s: %q", method, c.target, name, values)
						}
					}
					if ip := got.header.Values("X-Fserver-Client-Ip"); !slices.Equal(ip, []string{clientIP}) {
						t.Errorf("%s %s: client IP %q, want %s", method, c.target, ip, clientIP)
					}
				default:
					t.Errorf("%s %s did not reach the service", method, c.target)
				}
			}
		}
	})

	t.Run("writes", func(t *testing.T) {
		for _, target := range []string{"/", "/?a=1", "/favicon.ico", "/favicon.ico?a=1"} {
			for _, method := range []string{"POST", "PUT", "OPTIONS", "DELETE"} {
				res := send(t, method, target, forged...)
				if res.StatusCode != 405 || res.Header.Get("Allow") != "GET, HEAD" {
					t.Errorf("%s %s: status %d, Allow %q", method, target, res.StatusCode, res.Header.Get("Allow"))
				}
				untouched(t, method+" "+target)
			}
		}
	})

	t.Run("not routed", func(t *testing.T) {
		for _, target := range []string{
			// Aliases of the two paths.
			"//", "//?a=1", "/.", "/./", "/x/..", "/%2e", "/%2f", "/%3F", "http://" + addr + "/",
			"/FAVICON.ICO", "/Favicon.ico", "//favicon.ico", "/favicon%2eico", "/favicon%2Eico", "/%66avicon.ico",
			"/./favicon.ico", "/x/../favicon.ico", "/favicon.ico/", "/favicon.ico%3F", "/favicon.icon",
			// Internal and API paths.
			"/_internal", "/_internal/front-page", "/_internal/favicon", "/_internal/authorize",
			"/_INTERNAL/front-page", "/%5Finternal/favicon", "//_internal/front-page", "/x/../_internal/favicon",
			"/_internal/front-page?/", "/_api", "/_api/front-page",
		} {
			for _, method := range []string{"GET", "HEAD"} {
				if res := send(t, method, target, forged...); res.StatusCode != 404 {
					t.Errorf("%s %s: status %d, want 404", method, target, res.StatusCode)
				}
				untouched(t, method+" "+target)
			}
		}
		for _, target := range []string{"/#", "/?a#b", "/favicon.ico#"} {
			if res := send(t, "GET", target); res.StatusCode != 400 {
				t.Errorf("GET %s: status %d, want 400", target, res.StatusCode)
			}
			untouched(t, target)
		}
	})

	// Last: the service goes away, and its socket with it.
	t.Run("service down", func(t *testing.T) {
		_ = stub.Close()
		if _, err := os.Stat(socket); !os.IsNotExist(err) {
			t.Fatalf("socket is still there: %v", err)
		}
		for _, target := range []string{"/", "/?a=1", "/favicon.ico"} {
			for _, method := range []string{"GET", "HEAD"} {
				res := send(t, method, target)
				if res.StatusCode != 503 || res.Header.Get("Cache-Control") != "no-store" {
					t.Errorf("%s %s: status %d, Cache-Control %q", method, target, res.StatusCode, res.Header.Get("Cache-Control"))
				}
			}
		}
	})
}
