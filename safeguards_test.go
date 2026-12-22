package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestUploadRefusedWithoutDiskSpace(t *testing.T) {
	f := testAPI(t)
	data := siteZIP(t)
	enough := f.a.cfg.MinFreeBytes

	f.a.cfg.MinFreeBytes = ^uint64(0)
	if body := beginFails(t, f, beginArgs(data, nil)); !strings.Contains(body, "insufficient free disk space") {
		t.Fatal(body)
	}
	if len(f.a.tickets) != 0 {
		t.Fatal("ticket minted without disk space")
	}

	// The disk fills between the ticket and the PUT, which is refused unread.
	f.a.cfg.MinFreeBytes = enough
	v := beginUpload(t, f, beginArgs(data, nil))
	f.a.cfg.MinFreeBytes = ^uint64(0)
	body := bytes.NewReader(data)
	w := f.put(body, putOpts{auth: []string{v.Headers["Authorization"]}, length: int64(len(data))})
	assertAPIStatus(t, w, 507)
	if !strings.Contains(w.Body.String(), "insufficient free disk space") || body.Len() != len(data) {
		t.Fatalf("%d of %d bytes unread: %s", body.Len(), len(data), w.Body)
	}
	requireEmpty(t, f.a.incoming)
	requireEmpty(t, f.a.s.public)
}

// The publisher checks again once the upload is staged and extracted. A request
// reads its limits once, so the test hands the publisher ones that no longer fit.
func TestStagedPublishRefusedWithoutDiskSpace(t *testing.T) {
	f := testAPI(t)
	spool, err := os.CreateTemp(f.a.incoming, "api-upload-")
	if err != nil {
		t.Fatal(err)
	}
	defer spool.Close()
	if _, err = spool.Write(fixtureTar(t, tarFixture{"index.html", 0, "hi", nil})); err != nil {
		t.Fatal(err)
	}
	if _, err = spool.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	policy, err := makeAccessPolicy("")
	if err != nil {
		t.Fatal(err)
	}
	limits := f.a.cfg
	limits.MinFreeBytes = ^uint64(0)
	w := httptest.NewRecorder()
	identity, err := f.tokens.Authenticate(f.key, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	f.a.publishSpool(context.Background(), w, requestID(), identity, requestID(),
		uploadMetadata{}, policy, spool, "digest", limits, nil, false)
	if w.Code != 507 {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	// The caller removes the spool; the publisher leaves nothing else behind.
	if left := entries(t, f.a.incoming); len(left) != 1 {
		t.Fatalf("staged files left: %v", left)
	}
	requireEmpty(t, f.a.s.public)
	requireEmpty(t, f.a.state)
}

// At most four viewer passwords are checked at once. A further new login is
// refused at once, not queued; a cached one needs no slot.
func TestViewerPasswordCheckLimit(t *testing.T) {
	f := testAPI(t)
	v := publishAPI(t, f, `{"password":"correct-password"}`, tarFixture{"index.html", 0, "hi", nil})
	login := func(password string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/_internal/authorize", nil)
		r.Header.Set("X-Fserver-Client-IP", "192.0.2.1")
		r.Header.Set("X-Forwarded-Uri", "/"+v.Token+"/")
		r.SetBasicAuth("viewer", password)
		w := httptest.NewRecorder()
		f.a.ServeHTTP(w, r)
		return w
	}
	busy := func(w *httptest.ResponseRecorder) {
		t.Helper()
		assertAPIStatus(t, w, 429)
		if !strings.Contains(w.Body.String(), "checking many passwords at once") {
			t.Fatal(w.Body)
		}
	}
	// Three checks in progress leave one slot, which every check gives back.
	for range 3 {
		f.a.bcryptJobs <- struct{}{}
	}
	assertAPIStatus(t, login("correct-password"), 204)
	assertAPIStatus(t, login("wrong-password-1"), 401)
	assertAPIStatus(t, login("wrong-password-2"), 401)
	if len(f.a.bcryptJobs) != 3 {
		t.Fatalf("%d slots held after the checks, want 3", len(f.a.bcryptJobs))
	}
	// With four in progress, a fifth is refused without taking or freeing one.
	select {
	case f.a.bcryptJobs <- struct{}{}:
	default:
		t.Fatal("fewer than four slots")
	}
	busy(login("wrong-password-3"))
	assertAPIStatus(t, login("correct-password"), 204)
	if len(f.a.bcryptJobs) != 4 {
		t.Fatalf("%d slots held after the refusal, want 4", len(f.a.bcryptJobs))
	}
}

// serveScaled serves h on a loopback connection with the management server's
// own settings, after shorten has scaled some of them down. A timeout that the
// product no longer sets stays zero, so the test that needs it fails.
func serveScaled(t *testing.T, h http.Handler, shorten func(*http.Server)) net.Conn {
	t.Helper()
	server := httptest.NewUnstartedServer(h)
	server.Config = managementHTTPServer(h)
	shorten(server.Config)
	server.Start()
	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = conn.Close() // first: Close waits for handlers still blocked on it
		server.Close()
	})
	if err = conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return conn
}

// stall sends a request head promising length bytes, then only part of them,
// and returns the response the server gives up with.
func stall(t *testing.T, conn net.Conn, target, headers string, length int, part []byte) (int, string) {
	t.Helper()
	req := target + " HTTP/1.1\r\nHost: localhost\r\nX-Fserver-Client-IP: 192.0.2.1\r\n" + headers + "Content-Length: "
	if _, err := io.WriteString(conn, req+strconv.Itoa(length)+"\r\n\r\n"+string(part)); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal("the stalled request was not cut off: ", err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, string(body)
}

func TestStalledRequestBodyIsCutOff(t *testing.T) {
	f := testAPI(t)
	conn := serveScaled(t, f.a, func(s *http.Server) { s.ReadTimeout /= 600 })
	status, body := stall(t, conn, "POST /mcp", "Authorization: Bearer "+f.key+"\r\nContent-Type: application/json\r\nAccept: application/json, text/event-stream\r\n", 1000, []byte("{"))
	// Reading the response proves the handler's read ended.
	if status != 400 {
		t.Fatalf("status %d: %s", status, body)
	}
	for i := 0; len(f.a.mcpSmallAdmission) != 0; i++ {
		if i == 500 {
			t.Fatal("admission slot kept")
		}
		time.Sleep(time.Millisecond)
	}
}

// shortRead records the deadlines a handler asks for and applies the read one
// 12000 times sooner: the upload receive window is a constant.
type shortRead struct {
	http.ResponseWriter
	asked chan time.Duration
}

func (w shortRead) SetReadDeadline(at time.Time) error {
	w.asked <- time.Until(at)
	return http.NewResponseController(w.ResponseWriter).SetReadDeadline(time.Now().Add(time.Until(at) / 12000))
}

func (w shortRead) SetWriteDeadline(at time.Time) error {
	w.asked <- time.Until(at)
	return http.NewResponseController(w.ResponseWriter).SetWriteDeadline(at)
}

func TestStalledUploadIsCutOff(t *testing.T) {
	f := testAPI(t)
	data := siteZIP(t)
	v := beginUpload(t, f, beginArgs(data, nil))
	asked := make(chan time.Duration, 2)
	conn := serveScaled(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.a.ServeHTTP(shortRead{w, asked}, r)
	}), func(*http.Server) {})
	status, body := stall(t, conn, "PUT /_upload", "Authorization: "+v.Headers["Authorization"]+"\r\n", len(data), data[:10])
	if status != 408 || !strings.Contains(body, "upload took too long") {
		t.Fatalf("status %d: %s", status, body)
	}
	for _, want := range []time.Duration{uploadReceiveWindow, uploadReceiveWindow + uploadPublishWindow + time.Minute} {
		if len(asked) == 0 {
			t.Fatal("upload set no deadline of its own")
		}
		if got := <-asked; got > want || got < want-time.Minute {
			t.Fatalf("deadline %v, want %v", got, want)
		}
	}
	noSpool(t, f)
	requireEmpty(t, f.a.s.public)
}

func TestUnreadResponseIsCutOff(t *testing.T) {
	failed := make(chan error, 1)
	conn := serveScaled(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		chunk := make([]byte, 64<<10)
		for {
			if _, err := w.Write(chunk); err != nil {
				failed <- err
				return
			}
		}
	}), func(s *http.Server) { s.WriteTimeout /= 600 })
	if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: files.example.com\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	// The client reads nothing, so the writes block until the deadline.
	select {
	case err := <-failed:
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the unread response was not cut off")
	}
}

// An automatic deletion has no request: its audit line names the release and
// nothing else about it, and no agent. A failed one says 500.
func TestSweepAuditLines(t *testing.T) {
	f := testAPI(t)
	v := publishAPI(t, f, `{"label":"SECRET_LABEL"}`, tarFixture{"secret-name.html", 0, "SECRET_CONTENT", nil})
	past := time.Now().Add(-time.Minute)
	if _, err := f.a.s.setExpiry(v.Token, &past); err != nil {
		t.Fatal(err)
	}
	sweep := func(status float64) error {
		t.Helper()
		var err error
		lines := auditLines(t, func() { _, err = f.a.sweepExpired(time.Now()) })
		if len(lines) != 1 {
			t.Fatalf("audit %v", lines)
		}
		l := lines[0]
		keys := make([]string, 0, len(l))
		for k := range l {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		if !slices.Equal(keys, []string{"agent", "ambiguous", "duration_ms", "operation", "release", "request_id", "status"}) ||
			l["operation"] != "expire" || l["status"] != status || l["release"] != v.Token || l["agent"] != "" {
			t.Fatalf("audit %v", l)
		}
		return err
	}
	// A deletion that cannot stage fails and keeps the release.
	if err := os.Remove(f.a.s.staging); err != nil {
		t.Fatal(err)
	}
	if sweep(500) == nil {
		t.Fatal("failed deletion reported no error")
	}
	if _, err := os.Lstat(filepath.Join(f.a.s.public, v.Token)); err != nil {
		t.Fatal("release lost by a failed deletion", err)
	}
	if err := os.Mkdir(f.a.s.staging, 0700); err != nil {
		t.Fatal(err)
	}
	if err := sweep(200); err != nil {
		t.Fatal(err)
	}
	requireEmpty(t, f.a.s.public)
}
