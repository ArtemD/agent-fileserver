package main

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// waitFor polls; failures never print logs, which may hold a key.
func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out waiting for " + what)
}

// startCaddy runs the repository's Caddyfile for mode, with only addresses and
// paths replaced, in front of upstream. It trusts 127.0.0.1 as the frontend in
// proxy mode, and returns the listen address, the access log path and stderr.
func startCaddy(t *testing.T, binary, mode, upstream string) (addr, access string, stderr *lockedBuffer) {
	t.Helper()
	dir := t.TempDir()
	addr = freeAddr(t)
	access = filepath.Join(dir, "access.json")
	replace := strings.NewReplacer(
		"unix//run/agent-fileserver-api/http.sock", strings.TrimPrefix(upstream, "http://"),
		"/var/log/agent-fileserver/access.json", access,
		"/data/caddy", filepath.Join(dir, "state"),
		"/srv/public", dir,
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
	stderr = &lockedBuffer{}
	cmd := exec.Command(binary, "run", "--config", filepath.Join(dir, "Caddyfile."+mode), "--adapter", "caddyfile")
	// An http:// domain keeps direct mode off ACME and ports 80/443.
	cmd.Env = append(os.Environ(), "FSERVER_DOMAIN=http://"+addr, "FSERVER_TRUSTED_PROXIES=127.0.0.1/32",
		"HOME="+dir, "XDG_DATA_HOME="+dir, "XDG_CONFIG_HOME="+dir)
	cmd.Stdout, cmd.Stderr = stderr, stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	waitFor(t, "Caddy to start", func() bool {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			_ = conn.Close()
		}
		return err == nil
	})
	return addr, access, stderr
}

// Caddy reports a cut proxied response in its runtime log, with the request
// headers. Neither that log nor the access log may keep the X-Auth-Token key.
// The global log options are the deployed ones.
func TestCaddyLogsRedactKeyOnCutResponse(t *testing.T) {
	binary := os.Getenv("FSERVER_TEST_CADDY_BIN")
	if binary == "" {
		t.Skip("set FSERVER_TEST_CADDY_BIN to the pinned Caddy binary")
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Cut") == "upstream" {
			// Promise more bytes than are sent, then drop the connection.
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 1000\r\n\r\npartial")
			_ = rw.Flush()
			return
		}
		// Stream until the caller goes away.
		chunk := bytes.Repeat([]byte("x"), 32<<10)
		for r.Context().Err() == nil {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			time.Sleep(5 * time.Millisecond)
		}
	}))
	t.Cleanup(upstream.Close)

	for _, mode := range []string{"proxy", "direct"} {
		for _, cut := range []string{"upstream", "client"} {
			t.Run(mode+"/"+cut, func(t *testing.T) {
				addr, access, stderr := startCaddy(t, binary, mode, upstream.URL)
				client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
				key := "SYNTHETIC_KEY_" + mode + "_" + cut + "_" + filepath.Base(filepath.Dir(filepath.Dir(access)))
				req, err := http.NewRequest("POST", "http://"+addr+"/mcp", strings.NewReader("{}"))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("X-Auth-Token", key)
				req.Header.Set("X-Test-Cut", cut)
				res, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				if res.StatusCode != 200 {
					t.Fatalf("status %d", res.StatusCode)
				}
				if cut == "upstream" {
					if _, err = io.ReadAll(res.Body); err == nil {
						t.Fatal("response was not cut")
					}
				} else if _, err = io.ReadFull(res.Body, make([]byte, 1024)); err != nil {
					t.Fatal(err)
				}
				_ = res.Body.Close() // for "client", this drops the connection mid-response

				var accessLog []byte
				waitFor(t, "the incomplete response diagnostic", func() bool {
					return strings.Contains(stderr.String(), "aborting with incomplete response")
				})
				waitFor(t, "the access log entry", func() bool {
					accessLog, _ = os.ReadFile(access)
					return bytes.Contains(accessLog, []byte(`"/mcp"`))
				})
				if strings.Contains(stderr.String(), key) {
					t.Error("the runtime log (stderr) holds the X-Auth-Token key")
				}
				if bytes.Contains(accessLog, []byte(key)) {
					t.Error("the access log holds the X-Auth-Token key")
				}
			})
		}
	}
}
