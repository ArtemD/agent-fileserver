package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	commentPassword = "privatePassword"
	commentOrigin   = "https://example.test" // of the fixture's base URL
	commentIP       = "192.0.2.50"
)

type commentSite struct {
	apiFixture
	token, base string
}

func commentRelease(t *testing.T, f apiFixture) commentSite {
	t.Helper()
	v := publishAPI(t, f, `{"password":"`+commentPassword+`"}`, tarFixture{"index.html", 0, "<p>hi</p>", nil})
	if _, err := f.a.s.setComments(context.Background(), v.Token, defaultAccount, true); err != nil {
		t.Fatal(err)
	}
	return commentSite{f, v.Token, "/" + v.Token + "/_fserver-comments"}
}

func testComments(t *testing.T) commentSite {
	t.Helper()
	return commentRelease(t, testAPI(t))
}

// visit is a request as the script in a browser makes it, through Caddy.
func (f commentSite) visit(method, target string, body []byte, change ...func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, bytes.NewReader(body))
	r.Header.Set("X-Fserver-Client-IP", commentIP)
	r.SetBasicAuth("viewer", commentPassword)
	if method == "POST" {
		r.Header.Set("X-Fserver-Comment", "1")
		r.Header.Set("Origin", commentOrigin)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		if strings.HasSuffix(target, "/screenshots") {
			r.Header.Set("Content-Type", "image/png")
		} else {
			r.Header.Set("Content-Type", "application/json")
		}
	}
	for _, c := range change {
		c(r)
	}
	w := httptest.NewRecorder()
	f.a.ServeHTTP(w, r)
	return w
}

func withHeader(name string, values ...string) func(*http.Request) {
	return func(r *http.Request) { r.Header[http.CanonicalHeaderKey(name)] = values }
}

func fromIP(ip string) func(*http.Request) { return withHeader("X-Fserver-Client-IP", ip) }

func visitorID(n int) string {
	s := strconv.Itoa(n)
	return "c" + strings.Repeat("0", 21-len(s)) + s
}

func commentPost(id string, extra ...string) []byte {
	body := `{"id":"` + id + `","name":"Ada","text":"Looks good","page":""`
	for _, e := range extra {
		body += "," + e
	}
	return []byte(body + "}")
}

// commentRefused checks one refusal: status, stable error with its hint, never stored
// by a cache, no password challenge and no CORS.
func commentRefused(t *testing.T, w *httptest.ResponseRecorder, status int, problem string) {
	t.Helper()
	assertAPIStatus(t, w, status)
	if got := decodeErrorBody(t, w.Body.Bytes()); got.Error != problem || got.RequestID == "" {
		t.Fatalf("error %q, want %q", got.Error, problem)
	}
	noCrossOrigin(t, w)
	if w.Header().Get("WWW-Authenticate") != "" {
		t.Fatal("a refusal opens a password prompt")
	}
	if status == 429 && w.Header().Get("Retry-After") == "" {
		t.Fatal("429 without Retry-After")
	}
}

func noCrossOrigin(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	for name := range w.Header() {
		if strings.HasPrefix(name, "Access-Control-") {
			t.Fatalf("CORS header %s", name)
		}
	}
}

type visitorComments struct {
	Version  time.Time `json:"version"`
	Comments []comment `json:"comments"`
}

func (f commentSite) list(t *testing.T) (visitorComments, string) {
	t.Helper()
	w := f.visit("GET", f.base, nil)
	if w.Code != 200 {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	var keys map[string]json.RawMessage
	var l visitorComments
	if err := errors.Join(json.Unmarshal(w.Body.Bytes(), &keys), json.Unmarshal(w.Body.Bytes(), &l)); err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(keys)); !slices.Equal(got, []string{"comments", "version"}) || string(keys["comments"]) == "null" {
		t.Fatalf("list body %s", w.Body)
	}
	h := w.Header()
	if h.Get("Cache-Control") != "private, no-cache" || h.Get("Content-Type") != "application/json" || h.Get("ETag") == "" {
		t.Fatalf("list headers %v", h)
	}
	noCrossOrigin(t, w)
	return l, h.Get("ETag")
}

func TestCommentScript(t *testing.T) {
	f := testComments(t)
	sum := sha256.Sum256(commentScript)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	// No password, and a query is ignored.
	anonymous := withHeader("Authorization")
	for _, method := range []string{"GET", "HEAD"} {
		w := f.visit(method, "/_fserver-comments.js?v=1", nil, anonymous)
		h := w.Header()
		if w.Code != 200 || h.Get("Content-Type") != "text/javascript; charset=utf-8" || h.Get("Cache-Control") != "public, no-cache" ||
			h.Get("ETag") != etag || h.Get("Content-Length") != strconv.Itoa(len(commentScript)) {
			t.Fatalf("%s: %d %v", method, w.Code, h)
		}
		noCrossOrigin(t, w)
		if want := len(commentScript); method == "GET" && w.Body.Len() != want || method == "HEAD" && w.Body.Len() != 0 {
			t.Fatalf("%s: %d bytes", method, w.Body.Len())
		}
	}
	if bytes.Contains(commentScript, []byte(f.token)) {
		t.Fatal("the script names a release")
	}
	for _, match := range []string{etag, "W/" + etag, `"other", ` + etag, "*"} {
		w := f.visit("GET", "/_fserver-comments.js", nil, anonymous, withHeader("If-None-Match", match))
		if w.Code != 304 || w.Body.Len() != 0 || w.Header().Get("Cache-Control") != "public, no-cache" || w.Header().Get("ETag") != etag {
			t.Fatalf("%s: %d %v", match, w.Code, w.Header())
		}
	}
	for _, method := range []string{"POST", "PUT", "DELETE", "OPTIONS"} {
		w := f.visit(method, "/_fserver-comments.js", nil)
		commentRefused(t, w, 405, "method not allowed")
		if w.Header().Get("Allow") != "GET, HEAD" {
			t.Fatal(w.Header())
		}
	}
}

func TestCommentRoutes(t *testing.T) {
	f := testComments(t)
	for _, target := range []string{
		f.base + "/", f.base + "/x", f.base + "/screenshots/", f.base + "/screenshots/short",
		f.base + "/screenshots/" + visitorID(1) + "/x", f.base + "?a=1", f.base + "?", f.base + "/screenshots?a=1",
		"/" + f.token + "/%5Ffserver-comments", "/_fserver-comments%2ejs",
	} {
		for _, method := range []string{"GET", "POST"} {
			commentRefused(t, f.visit(method, target, nil), 404, "comments are not available")
		}
	}
	for target, allow := range map[string]string{
		f.base:                                  "GET, HEAD, POST",
		f.base + "/screenshots":                 "POST",
		f.base + "/screenshots/" + visitorID(1): "GET, HEAD",
	} {
		methods := []string{"PUT", "DELETE", "PATCH", "OPTIONS"}
		for _, m := range []string{"GET", "HEAD", "POST"} {
			if !strings.Contains(allow, m) {
				methods = append(methods, m)
			}
		}
		for _, method := range methods {
			w := f.visit(method, target, nil, withHeader("Origin", "https://other.test"),
				withHeader("Access-Control-Request-Method", "POST"))
			if w.Code != 405 || w.Header().Get("Allow") != allow {
				t.Fatalf("%s %s: %d %v", method, target, w.Code, w.Header())
			}
			noCrossOrigin(t, w)
		}
	}
	// Not a comment path at all: the answer of any unknown path.
	for _, target := range []string{"/_fserver-comments", "/_fserver", "//" + f.token + "/_fserver-comments", "/" + f.token + "/x/../_fserver-comments",
		"/" + f.token + "/_fserver-commentsx"} {
		if commentsPath(target) {
			t.Fatalf("%s is taken as a comment path", target)
		}
		assertAPIStatus(t, f.visit("GET", target, nil), 404)
	}
	// The in-process release core never reaches the visitor routes.
	assertAPIStatus(t, f.do("GET", f.base, nil, "", ""), 404)
}

func TestCommentRoundTrip(t *testing.T) {
	f := testComments(t)
	empty, etag := f.list(t)
	m, err := f.a.s.info(f.token)
	if err != nil || len(empty.Comments) != 0 || !empty.Version.Equal(m.CreatedAt) {
		t.Fatalf("empty list %+v %v", empty, err)
	}

	// A screenshot, then the comment that claims it.
	shot := f.visit("POST", f.base+"/screenshots", testPNG(t, 3, 2))
	assertAPIStatus(t, shot, 201)
	var made map[string]string
	if err := json.Unmarshal(shot.Body.Bytes(), &made); err != nil || len(made) != 1 || !validToken(made["id"]) {
		t.Fatalf("screenshot answer %s", shot.Body)
	}
	top := commentPost(visitorID(1), `"screenshot":"`+made["id"]+`"`,
		`"anchor":{"selector":"p","quote":"hi","x":0.5,"y":1}`, `"viewport":{"w":375,"h":812}`)
	first := f.visit("POST", f.base, top, withHeader("Content-Type", "application/json; charset=utf-8"))
	assertAPIStatus(t, first, 201)
	var stored comment
	if err := json.Unmarshal(first.Body.Bytes(), &stored); err != nil || stored.ID != visitorID(1) || stored.Author != "visitor" ||
		stored.Screenshot != made["id"] || !stored.Version.Equal(m.CreatedAt) || stored.CreatedAt.IsZero() || stored.Resolved {
		t.Fatalf("comment %s", first.Body)
	}
	// The answer was lost: the same post again stores nothing new.
	again := f.visit("POST", f.base, top)
	assertAPIStatus(t, again, 200)
	if again.Body.String() != first.Body.String() {
		t.Fatalf("retry answered %s, first %s", again.Body, first.Body)
	}
	commentRefused(t, f.visit("POST", f.base, commentPost(visitorID(1))), 409, "comment id is already in use")
	assertAPIStatus(t, f.visit("POST", f.base, commentPost(visitorID(2), `"parent":"`+visitorID(1)+`"`)), 201)

	listed, etag2 := f.list(t)
	if len(listed.Comments) != 2 || listed.Comments[0].ID != visitorID(1) || listed.Comments[1].Parent != visitorID(1) || etag2 == etag {
		t.Fatalf("list %+v", listed)
	}
	for _, match := range []string{etag2, "W/" + etag2, etag + ", " + etag2, "*"} {
		w := f.visit("GET", f.base, nil, withHeader("If-None-Match", match))
		if w.Code != 304 || w.Body.Len() != 0 || w.Header().Get("ETag") != etag2 || w.Header().Get("Cache-Control") != "private, no-cache" {
			t.Fatalf("%s: %d %v", match, w.Code, w.Header())
		}
	}
	if w := f.visit("GET", f.base, nil, withHeader("If-None-Match", etag)); w.Code != 200 {
		t.Fatalf("an old etag: %d", w.Code)
	}
	if w := f.visit("HEAD", f.base, nil); w.Code != 200 || w.Header().Get("ETag") != etag2 || w.Body.Len() != 0 {
		t.Fatalf("HEAD: %d %v", w.Code, w.Header())
	}

	target := f.base + "/screenshots/" + made["id"]
	image := f.visit("GET", target, nil)
	h := image.Header()
	if image.Code != 200 || h.Get("Content-Type") != "image/png" || h.Get("X-Content-Type-Options") != "nosniff" ||
		h.Get("Content-Security-Policy") != "default-src 'none'; sandbox" || h.Get("Cross-Origin-Resource-Policy") != "same-origin" ||
		h.Get("Content-Disposition") != "inline" || h.Get("Cache-Control") != "private, no-cache" || h.Get("ETag") == "" ||
		!bytes.HasPrefix(image.Body.Bytes(), pngMagic) || h.Get("Content-Length") != strconv.Itoa(image.Body.Len()) {
		t.Fatalf("image: %d %v", image.Code, h)
	}
	noCrossOrigin(t, image)
	if w := f.visit("GET", target, nil, withHeader("If-None-Match", h.Get("ETag"))); w.Code != 304 || w.Body.Len() != 0 ||
		w.Header().Get("Cache-Control") != "private, no-cache" {
		t.Fatalf("image 304: %d %v", w.Code, w.Header())
	}
	if w := f.visit("HEAD", target, nil); w.Code != 200 || w.Body.Len() != 0 {
		t.Fatalf("image HEAD: %d", w.Code)
	}
	commentRefused(t, f.visit("GET", f.base+"/screenshots/"+visitorID(9), nil), 404, "comments are not available")

	// An update keeps the comments, moves the version and is never a 304.
	b, ct := uploadBody(t, []byte(`{"token":"`+f.token+`"}`), fixtureTar(t, tarFixture{"index.html", 0, "<p>new</p>", nil}))
	assertAPIStatus(t, f.do("POST", "/_api/v1/releases", b, ct, requestID()), 201)
	updated, etag3 := f.list(t)
	m, err = f.a.s.info(f.token)
	if err != nil || m.UpdatedAt == nil || !updated.Version.Equal(*m.UpdatedAt) || len(updated.Comments) != 2 || etag3 == etag2 {
		t.Fatalf("after update %+v %v", updated, err)
	}
	if w := f.visit("GET", f.base, nil, withHeader("If-None-Match", etag2)); w.Code != 200 {
		t.Fatalf("update answered %d", w.Code)
	}
	w := f.visit("POST", f.base, commentPost(visitorID(3)))
	assertAPIStatus(t, w, 201)
	if err := json.Unmarshal(w.Body.Bytes(), &stored); err != nil || !stored.Version.Equal(*m.UpdatedAt) {
		t.Fatalf("version of a new comment %s", w.Body)
	}

	// Another release sees neither the screenshot nor the parent.
	other := commentRelease(t, f.apiFixture)
	commentRefused(t, other.visit("GET", other.base+"/screenshots/"+made["id"], nil), 404, "comments are not available")
	commentRefused(t, other.visit("POST", other.base, commentPost(visitorID(4), `"parent":"`+visitorID(1)+`"`)), 400, "invalid comment")
	commentRefused(t, other.visit("POST", other.base, commentPost(visitorID(4), `"screenshot":"`+made["id"]+`"`)), 400, "invalid comment")
	if l, _ := other.list(t); len(l.Comments) != 0 {
		t.Fatalf("other release holds %+v", l)
	}

	// A new process reads the same data.
	restarted, err := newAPIServer(f.a.s, f.tokens, f.a.cfg)
	if err != nil {
		t.Fatal(err)
	}
	f.a = restarted
	if l, again := f.list(t); len(l.Comments) != 3 || again == etag2 {
		t.Fatalf("after restart %+v", l)
	}
	if w := f.visit("GET", target, nil); w.Code != 200 {
		t.Fatalf("image after restart: %d", w.Code)
	}
}

// routes are the four requests that need the password.
func (f commentSite) routes(t *testing.T) []struct {
	method, target string
	body           []byte
} {
	return []struct {
		method, target string
		body           []byte
	}{
		{"GET", f.base, nil},
		{"POST", f.base, commentPost(visitorID(1))},
		{"POST", f.base + "/screenshots", testPNG(t, 1, 1)},
		{"GET", f.base + "/screenshots/" + visitorID(2), nil},
	}
}

func (f commentSite) stored(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(f.a.s.root, "comments"))
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func TestCommentPassword(t *testing.T) {
	f := testComments(t)
	for name, change := range map[string]func(*http.Request){
		"none":       withHeader("Authorization"),
		"wrong":      func(r *http.Request) { r.SetBasicAuth("viewer", "wrong-password") },
		"other user": func(r *http.Request) { r.SetBasicAuth("admin", commentPassword) },
		"bearer key": withHeader("Authorization", "Bearer "+f.key),
	} {
		for i, c := range f.routes(t) {
			t.Run(name+strconv.Itoa(i), func(t *testing.T) {
				commentRefused(t, f.visit(c.method, c.target, c.body, change, fromIP("198.51.100."+strconv.Itoa(len(name)*10+i))),
					401, "viewer authentication required")
			})
		}
	}
	if n := f.stored(t); n != 0 {
		t.Fatalf("%d entries stored without the password", n)
	}
	// Guesses are limited together with those for the pages.
	wrong := func(r *http.Request) { r.SetBasicAuth("viewer", "wrong-password") }
	for range 10 {
		f.a.rate("viewer-guess:"+commentIP+":"+f.token, 10, time.Minute, true)
	}
	commentRefused(t, f.visit("GET", f.base, nil, wrong), 429, "new viewer login attempts temporarily limited")
}

func TestCommentCrossSiteWritesAreRefused(t *testing.T) {
	f := testComments(t)
	for name, change := range map[string]func(*http.Request){
		"no header":        withHeader("X-Fserver-Comment"),
		"wrong header":     withHeader("X-Fserver-Comment", "true"),
		"header twice":     withHeader("X-Fserver-Comment", "1", "1"),
		"cross site":       withHeader("Sec-Fetch-Site", "cross-site"),
		"same site":        withHeader("Sec-Fetch-Site", "same-site"),
		"typed address":    withHeader("Sec-Fetch-Site", "none"),
		"other origin":     withHeader("Origin", "https://other.test"),
		"null origin":      withHeader("Origin", "null"),
		"plain http":       withHeader("Origin", "http://example.test"),
		"two origins":      withHeader("Origin", commentOrigin, commentOrigin),
		"origin with path": withHeader("Origin", commentOrigin+"/base"),
	} {
		for _, c := range f.routes(t)[1:3] {
			t.Run(name, func(t *testing.T) {
				commentRefused(t, f.visit(c.method, c.target, c.body, change), 403, "comment request refused")
			})
		}
	}
	if n := f.stored(t); n != 0 {
		t.Fatalf("%d entries stored", n)
	}
	// Neither header of the browser is required; reads need none at all.
	assertAPIStatus(t, f.visit("POST", f.base, commentPost(visitorID(1)), withHeader("Origin"), withHeader("Sec-Fetch-Site")), 201)
	if w := f.visit("GET", f.base, nil, withHeader("Sec-Fetch-Site", "cross-site")); w.Code != 200 {
		t.Fatal(w.Code)
	}
}

// Every way a release stops taking comments, made between the password check
// and the commit.
func commentChanges(t *testing.T, f commentSite) map[string]struct {
	change  func()
	status  int
	problem string
} {
	s := f.a.s
	must := func(err error) {
		if err != nil {
			t.Error(err)
		}
	}
	type outcome = struct {
		change  func()
		status  int
		problem string
	}
	return map[string]outcome{
		"password changed": {func() {
			p, err := makeAccessPolicy("another-password")
			must(err)
			must(s.setPolicy(f.token, p))
		}, 401, "viewer authentication required"},
		"turned off": {func() {
			_, err := s.setComments(context.Background(), f.token, defaultAccount, false)
			must(err)
		}, 404, "comments are not available"},
		"expired": {func() {
			past := time.Now().Add(-time.Second)
			_, err := s.setExpiry(f.token, &past)
			must(err)
		}, 404, "comments are not available"},
		"deleted": {func() {
			_, err := s.deleteReleaseConfirmed(f.token, nil)
			must(err)
			f.a.forget(f.token)
		}, 404, "comments are not available"},
	}
}

// hookedBody runs a change when the handler starts reading the body.
type hookedBody struct {
	io.Reader
	hook func()
	once sync.Once
}

func (b *hookedBody) Read(p []byte) (int, error) {
	b.once.Do(b.hook)
	return b.Reader.Read(p)
}

func TestCommentStateIsCheckedAgainBeforeCommit(t *testing.T) {
	for name := range commentChanges(t, commentSite{apiFixture: testAPI(t)}) {
		for kind, route := range map[string]int{"comment": 1, "screenshot": 2} {
			t.Run(name+" "+kind, func(t *testing.T) {
				t.Parallel() // bcrypt is slow under the race detector
				f := testComments(t)
				c := commentChanges(t, f)[name]
				req := f.routes(t)[route]
				read := false
				w := f.visit("POST", req.target, nil, func(r *http.Request) {
					r.Body = io.NopCloser(&hookedBody{Reader: bytes.NewReader(req.body), hook: func() { read = true; c.change() }})
					r.ContentLength = -1
				})
				if !read {
					t.Fatal("the body was not read")
				}
				commentRefused(t, w, c.status, c.problem)
				if n := f.stored(t); n != 0 {
					t.Fatalf("%d entries stored", n)
				}
			})
		}
		// Reads go through the same check.
		t.Run(name+" read", func(t *testing.T) {
			t.Parallel()
			f := testComments(t)
			p, err := f.a.s.policy(f.token)
			if err != nil {
				t.Fatal(err)
			}
			c := commentChanges(t, f)[name]
			c.change()
			w := httptest.NewRecorder()
			out := &apiResponse{ResponseWriter: w}
			out.Header().Set("Cache-Control", "no-store")
			out.Header().Set("X-Request-ID", "id")
			if _, unlock, ok := f.a.commentRecheck(out, httptest.NewRequest("GET", f.base, nil), "id", f.token, p.PasswordHash); ok {
				unlock()
				t.Fatal("still allowed")
			}
			commentRefused(t, w, c.status, c.problem)
		})
	}
}

func TestCommentsUnavailable(t *testing.T) {
	f := testComments(t)
	open := publishAPI(t, f.apiFixture, `{}`, tarFixture{"index.html", 0, "x", nil})
	off := publishAPI(t, f.apiFixture, `{"password":"`+commentPassword+`"}`, tarFixture{"index.html", 0, "x", nil})
	past := time.Now().Add(-time.Second)
	if _, err := f.a.s.setExpiry(f.token, &past); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{strings.Repeat("A", 22), open.Token, off.Token, f.token} {
		g := commentSite{f.apiFixture, token, "/" + token + "/_fserver-comments"}
		for _, c := range g.routes(t) {
			// Answered alike, with and without a password.
			commentRefused(t, g.visit(c.method, c.target, c.body), 404, "comments are not available")
			commentRefused(t, g.visit(c.method, c.target, c.body, withHeader("Authorization")), 404, "comments are not available")
		}
	}
}

func TestCommentBodiesAreRefused(t *testing.T) {
	f := testComments(t)
	shots := f.base + "/screenshots"
	long := commentPost(visitorID(1), `"pad":"`+strings.Repeat("a", commentBodyLimit)+`"`)
	big := append(slices.Clone(pngMagic), make([]byte, commentImageInput)...)
	chunked := func(r *http.Request) { r.ContentLength = -1 }
	for name, c := range map[string]struct {
		target  string
		body    []byte
		change  func(*http.Request)
		status  int
		problem string
	}{
		"text type":        {f.base, commentPost(visitorID(1)), withHeader("Content-Type", "text/plain"), 415, "unsupported comment type"},
		"no type":          {f.base, commentPost(visitorID(1)), withHeader("Content-Type"), 415, "unsupported comment type"},
		"form":             {f.base, nil, withHeader("Content-Type", "multipart/form-data; boundary=x"), 415, "unsupported comment type"},
		"not JSON":         {f.base, []byte("{"), nil, 400, "invalid comment"},
		"unknown field":    {f.base, commentPost(visitorID(1), `"author":"agent"`), nil, 400, "invalid comment"},
		"no name":          {f.base, []byte(`{"id":"` + visitorID(1) + `","text":"x","page":""}`), nil, 400, "invalid comment"},
		"long":             {f.base, long, nil, 413, "comment is too large"},
		"long, chunked":    {f.base, long, chunked, 413, "comment is too large"},
		"gif":              {shots, []byte("GIF89a"), withHeader("Content-Type", "image/gif"), 415, "unsupported comment type"},
		"svg":              {shots, []byte("<svg/>"), withHeader("Content-Type", "image/svg+xml"), 415, "unsupported comment type"},
		"large image":      {shots, big, nil, 413, "image is too large"},
		"large, chunked":   {shots, big, chunked, 413, "image is too large"},
		"disguised":        {shots, []byte("<script>alert(1)</script>"), nil, 422, "not a usable image"},
		"other type":       {shots, testPNG(t, 1, 1), withHeader("Content-Type", "image/jpeg"), 422, "not a usable image"},
		"broken":           {shots, append(slices.Clone(pngMagic), 1, 2, 3), nil, 422, "not a usable image"},
		"too many pixels":  {shots, testPNG(t, commentImageSide+1, 1), nil, 422, "not a usable image"},
		"lying about size": {shots, testPNG(t, 1, 1), func(r *http.Request) { r.ContentLength = commentImageInput + 1 }, 413, "image is too large"},
	} {
		t.Run(name, func(t *testing.T) {
			change := []func(*http.Request){}
			if c.change != nil {
				change = append(change, c.change)
			}
			commentRefused(t, f.visit("POST", c.target, c.body, change...), c.status, c.problem)
		})
	}
	if n := f.stored(t); n != 0 {
		t.Fatalf("%d entries stored", n)
	}
}

func TestCommentStoreFailures(t *testing.T) {
	f := testComments(t)
	shots := f.base + "/screenshots"

	// One image at a time, and a bounded number of bodies held.
	f.a.comments.imaging.Lock()
	commentRefused(t, f.visit("POST", shots, testPNG(t, 1, 1)), 429, "another image is being processed")
	f.a.comments.imaging.Unlock()
	for range cap(commentUploads) {
		commentUploads <- struct{}{}
	}
	commentRefused(t, f.visit("POST", shots, testPNG(t, 1, 1)), 429, "another image is being processed")
	for range cap(commentUploads) {
		<-commentUploads
	}

	// A write that fails.
	write := f.a.comments.writeJSON
	f.a.comments.writeJSON = func(string, any) error { return errors.New("disk fault at /private/path") }
	commentRefused(t, f.visit("POST", f.base, commentPost(visitorID(1))), 500, "could not save comment")
	f.a.comments.writeJSON = write

	// A full page.
	dir := f.a.comments.images(f.token)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for i := range commentMaxScreenshots {
		if err := os.WriteFile(filepath.Join(dir, visitorID(i)+".png"), pngMagic, 0600); err != nil {
			t.Fatal(err)
		}
	}
	commentRefused(t, f.visit("POST", shots, testPNG(t, 1, 1)), 507, "comment limit reached")

	// A damaged file.
	if err := os.WriteFile(f.a.comments.path(f.token), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.routes(t) {
		commentRefused(t, f.visit(c.method, c.target, c.body), 500, "could not read comments")
	}

	for err, want := range map[error]int{
		errCommentInvalid: 400, errCommentNotFound: 404, errCommentConflict: 409, errCommentImage: 422,
		errCommentBusy: 429, errCommentLimit: 507, errCommentsUnreadable: 500, errors.New("other"): 500,
	} {
		status, problem := commentFailure(err, "could not save comment")
		if status != want || errorHints[problem] == "" {
			t.Errorf("%v: %d %q", err, status, problem)
		}
	}
}

func TestCommentsNeedFreeSpaceToWrite(t *testing.T) {
	f := testComments(t)
	assertAPIStatus(t, f.visit("POST", f.base, commentPost(visitorID(1))), 201)
	f.a.cfg.MinFreeBytes = 1 << 62
	commentRefused(t, f.visit("POST", f.base, commentPost(visitorID(2))), 507, "no space for comments")
	commentRefused(t, f.visit("POST", f.base+"/screenshots", testPNG(t, 1, 1)), 507, "no space for comments")
	if l, _ := f.list(t); len(l.Comments) != 1 {
		t.Fatal(l)
	}
}

func TestCommentRateLimits(t *testing.T) {
	f := testComments(t)
	// A retry that finds its comment counts too.
	for i := range commentPostLimit {
		status := 200
		if i == 0 {
			status = 201
		}
		assertAPIStatus(t, f.visit("POST", f.base, commentPost(visitorID(1))), status)
	}
	commentRefused(t, f.visit("POST", f.base, commentPost(visitorID(1))), 429, "too many comments")
	// Screenshots, other clients and other releases have their own budget.
	png := testPNG(t, 1, 1)
	for range commentShotLimit {
		assertAPIStatus(t, f.visit("POST", f.base+"/screenshots", png), 201)
	}
	commentRefused(t, f.visit("POST", f.base+"/screenshots", png), 429, "too many comments")
	assertAPIStatus(t, f.visit("POST", f.base, commentPost(visitorID(2)), fromIP("192.0.2.51")), 201)
	other := commentRelease(t, f.apiFixture)
	assertAPIStatus(t, other.visit("POST", other.base, commentPost(visitorID(1))), 201)

	// One IPv6 network is one client.
	read := func(ip string) int { return f.visit("GET", f.base, nil, fromIP(ip)).Code }
	for i := range commentReadLimit {
		if got := read("2001:db8::" + strconv.FormatInt(int64(i+1), 16)); got != 200 {
			t.Fatalf("read %d: %d", i, got)
		}
	}
	commentRefused(t, f.visit("GET", f.base, nil, fromIP("2001:db8::ffff")), 429, "too many comments")
	if got := read("2001:db8:1::1"); got != 200 {
		t.Fatal(got)
	}
}

func TestCommentCountersLeaveOtherCounters(t *testing.T) {
	a := testAPI(t).a
	if !a.rate("auth:192.0.2.1", 10, time.Minute, true) {
		t.Fatal("auth")
	}
	for i := range 3 * commentRateEntries {
		if !a.commentRate(commentRatePrefix+"read:"+strconv.Itoa(i), 2, time.Minute) {
			t.Fatal("refused", i)
		}
	}
	if len(a.rates) != commentRateEntries+1 || a.rates["auth:192.0.2.1"].count != 1 {
		t.Fatalf("%d counters", len(a.rates))
	}
	// A table full of other counters is left alone.
	clear(a.rates)
	for i := range 4096 {
		a.rate("auth:"+strconv.Itoa(i), 10, time.Minute, true)
	}
	if a.commentRate(commentRatePrefix+"read:x", 2, time.Minute) || len(a.rates) != 4096 {
		t.Fatal("a comment counter pushed out another kind")
	}
}

func TestConcurrentCommentsAreAllKept(t *testing.T) {
	f := testComments(t)
	const clients, each = 6, 4
	// The first sign-in is remembered: many new ones at once are asked to retry.
	f.list(t)
	var wg sync.WaitGroup
	for c := range clients {
		wg.Go(func() {
			for i := range each {
				w := f.visit("POST", f.base, commentPost(visitorID(c*each+i)), fromIP("192.0.2."+strconv.Itoa(c+1)))
				if w.Code != 201 {
					t.Errorf("post: %d %s", w.Code, w.Body)
				}
			}
		})
	}
	wg.Wait()
	l, _ := f.list(t)
	seen := map[string]bool{}
	for _, c := range l.Comments {
		seen[c.ID] = true
	}
	if len(l.Comments) != clients*each || len(seen) != clients*each {
		t.Fatalf("%d comments, %d distinct", len(l.Comments), len(seen))
	}
}

// The audit line names the release once the password was right, and nothing a
// visitor sent.
func TestCommentAuditLines(t *testing.T) {
	f := testComments(t)
	body := []byte(`{"id":"` + visitorID(1) + `","name":"SECRET_NAME","text":"SECRET_TEXT","page":"SECRET_PAGE"}`)
	lines := auditLines(t, func() {
		f.visit("POST", f.base, body)
		f.visit("GET", f.base, nil, withHeader("Authorization"))
	})
	raw, err := json.Marshal(lines)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 2 || lines[0]["operation"] != "comments" || lines[0]["release"] != f.token || lines[0]["status"] != float64(201) ||
		lines[1]["release"] != "" || lines[1]["status"] != float64(401) ||
		bytes.Contains(raw, []byte("SECRET")) || bytes.Contains(raw, []byte(commentPassword)) {
		t.Fatalf("audit %s", raw)
	}
}

func TestStalledCommentBodyIsCutOff(t *testing.T) {
	f := testComments(t)
	for target, kind := range map[string]string{f.base: "application/json", f.base + "/screenshots": "image/png"} {
		asked := make(chan time.Duration, 2)
		conn := serveScaled(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f.a.ServeHTTP(shortRead{w, asked}, r)
		}), func(*http.Server) {})
		status, body := stall(t, conn, "POST "+target, "Authorization: Basic "+basicViewer(commentPassword)+
			"\r\nX-Fserver-Comment: 1\r\nContent-Type: "+kind+"\r\n", 100, []byte("{"))
		if status != 408 || !strings.Contains(body, "request cancelled or timed out") {
			t.Fatalf("status %d: %s", status, body)
		}
		if got := <-asked; got > commentReceiveWindow || got < commentReceiveWindow-10*time.Second {
			t.Fatalf("deadline %v", got)
		}
	}
	if n := f.stored(t); n != 0 {
		t.Fatalf("%d entries stored", n)
	}
}

func basicViewer(password string) string {
	r := httptest.NewRequest("GET", "/", nil)
	r.SetBasicAuth("viewer", password)
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Basic ")
}

// The disk can fill while a slow body arrives.
func TestCommentSpaceIsCheckedAgainBeforeCommit(t *testing.T) {
	for route, kind := range map[int]string{1: "comment", 2: "screenshot"} {
		t.Run(kind, func(t *testing.T) {
			f := testComments(t)
			req := f.routes(t)[route]
			w := f.visit("POST", req.target, nil, func(r *http.Request) {
				r.Body = io.NopCloser(&hookedBody{Reader: bytes.NewReader(req.body), hook: func() { f.a.cfg.MinFreeBytes = 1 << 62 }})
				r.ContentLength = -1
			})
			commentRefused(t, w, 507, "no space for comments")
			if n := f.stored(t); n != 0 {
				t.Fatalf("%d entries stored", n)
			}
		})
	}
}

// blockedIn waits until a goroutine is inside the named function, which the
// caller keeps there by holding a lock.
func blockedIn(t *testing.T, function string) {
	t.Helper()
	buf := make([]byte, 4<<20)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if strings.Contains(string(buf[:runtime.Stack(buf, true)]), function+"(") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no goroutine reached %s", function)
		}
	}
}

// A read that was let in with the old password must not show what is written
// after the password changed.
func TestCommentReadsCheckThePasswordAgain(t *testing.T) {
	f := testComments(t)
	other, _ := testPolicies(t)
	w := f.visit("POST", f.base+"/screenshots", testPNG(t, 3, 2))
	assertAPIStatus(t, w, 201)
	var stored struct{ ID string }
	if err := json.Unmarshal(w.Body.Bytes(), &stored); err != nil {
		t.Fatal(err)
	}
	shot := stored.ID
	assertAPIStatus(t, f.visit("POST", f.base, commentPost(visitorID(1), `"screenshot":"`+shot+`"`)), 201)
	for name, c := range map[string]struct{ path, function string }{
		"list":       {"", "(*commentStore).list"},
		"screenshot": {"/screenshots/" + shot, "(*commentStore).screenshot"},
	} {
		t.Run(name, func(t *testing.T) {
			old, err := f.a.s.policy(f.token)
			if err != nil {
				t.Fatal(err)
			}
			if w := f.visit("GET", f.base+c.path, nil); w.Code != 200 {
				t.Fatalf("before: %d", w.Code)
			}
			f.a.comments.mu.Lock()
			release := sync.OnceFunc(f.a.comments.mu.Unlock)
			defer release()
			done := make(chan *httptest.ResponseRecorder)
			go func() { done <- f.visit("GET", f.base+c.path, nil) }()
			blockedIn(t, c.function)
			if err := f.a.s.setPolicy(f.token, other); err != nil {
				t.Fatal(err)
			}
			release()
			commentRefused(t, <-done, 401, "viewer authentication required")
			if err := f.a.s.setPolicy(f.token, old); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A large comment file takes a while to read; visitors of other releases must
// not wait for it.
func TestCommentReadsDoNotHoldThePublisherLock(t *testing.T) {
	for name, c := range map[string]struct {
		path, function string
		status         int
	}{
		"list":       {"", "(*commentStore).list", 200},
		"screenshot": {"/screenshots/" + strings.Repeat("A", 22), "(*commentStore).screenshot", 404},
	} {
		t.Run(name, func(t *testing.T) {
			f := testComments(t)
			f.a.comments.mu.Lock()
			release := sync.OnceFunc(f.a.comments.mu.Unlock)
			defer release()
			done := make(chan int)
			go func() { done <- f.visit("GET", f.base+c.path, nil).Code }()
			blockedIn(t, c.function)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			unlock, err := f.a.s.lockContext(ctx)
			if err != nil {
				t.Fatalf("the publisher lock is held during the read: %v", err)
			}
			unlock()
			release()
			if code := <-done; code != c.status {
				t.Fatalf("status %d", code)
			}
		})
	}
}
