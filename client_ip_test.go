package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// The service trusts X-Fserver-Client-IP for rate limits, so Caddy must replace
// whatever a caller sends, on every route that forwards to the service.
func TestCaddyReplacesClientIPHeader(t *testing.T) {
	binary := os.Getenv("FSERVER_TEST_CADDY_BIN")
	if binary == "" {
		t.Skip("set FSERVER_TEST_CADDY_BIN to the pinned Caddy binary")
	}
	seen := make(chan []string, 1) // the service's view: path, then header values
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		seen <- append([]string{r.URL.Path}, r.Header.Values("X-Fserver-Client-IP")...)
		w.WriteHeader(204) // without a content root, a release request ends in 404
	}))
	t.Cleanup(upstream.Close)

	// Proxy mode takes the address from the trusted frontend's X-Forwarded-For;
	// direct mode trusts no forwarded header.
	for mode, want := range map[string]string{"proxy": "198.51.100.7", "direct": "127.0.0.1"} {
		t.Run(mode, func(t *testing.T) {
			addr, _, _ := startCaddy(t, binary, mode, upstream.URL)
			client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
			for _, route := range []struct{ method, path, forwarded string }{
				{"POST", "/mcp", "/mcp"},
				{"PUT", "/_upload", "/_upload"},
				{"GET", "/" + strings.Repeat("a", 22) + "/", "/_internal/authorize"},
			} {
				req, err := http.NewRequest(route.method, "http://"+addr+route.path, strings.NewReader("{}"))
				if err != nil {
					t.Fatal(err)
				}
				// Set the map directly: the names go out in the case written here.
				req.Header["X-Fserver-Client-IP"] = []string{"203.0.113.1", "203.0.113.2"}
				req.Header["x-fserver-client-ip"] = []string{"203.0.113.3"}
				req.Header["X-FSERVER-CLIENT-IP"] = []string{"203.0.113.4"}
				req.Header.Set("X-Forwarded-For", "198.51.100.7")
				res, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				_ = res.Body.Close()
				select {
				case got := <-seen:
					if !slices.Equal(got, []string{route.forwarded, want}) {
						t.Errorf("%s reached the service as %q, want client IP %s", route.path, got, want)
					}
				default:
					t.Errorf("%s did not reach the service (status %d)", route.path, res.StatusCode)
				}
			}
		})
	}
}
