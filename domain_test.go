package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash/crc32"
	"image"
	"image/png"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

const domainRootURL = "https://example.test/"

func adminFixture(t *testing.T) apiFixture {
	t.Helper()
	f := testAPI(t)
	_, key, err := f.tokens.CreateLevel("admin agent", defaultAccount, 0, levelAdmin)
	if err != nil {
		t.Fatal(err)
	}
	f.key = key
	return f
}

// domainAsk calls a setter as a client that can confirm and requires a question.
func domainAsk(t *testing.T, f apiFixture, tool string, args map[string]any) confirmReply {
	t.Helper()
	r := confirmCall(t, f, tool, args, true, nil, "")
	if r.Code != 200 || r.ResultType != "input_required" || r.IsError || r.RequestState == "" ||
		!strings.Contains(string(r.InputRequests[confirmInputID]), `"mode":"form"`) {
		t.Fatalf("%s: not a confirmation request: %s", tool, r.Raw)
	}
	return r
}

func domainAccept(t *testing.T, f apiFixture, tool string, args map[string]any, state string) confirmReply {
	t.Helper()
	return confirmCall(t, f, tool, args, true, accepted(true), state)
}

func domainSet(t *testing.T, f apiFixture, tool string, args map[string]any) domainResult {
	t.Helper()
	r := domainAccept(t, f, tool, args, domainAsk(t, f, tool, args).RequestState)
	var out domainResult
	if r.IsError || r.ResultType != "complete" || json.Unmarshal([]byte(r.Text), &out) != nil {
		t.Fatalf("%s: %s", tool, r.Raw)
	}
	return out
}

func promptOf(t *testing.T, r confirmReply) string {
	t.Helper()
	var req struct {
		Params struct {
			Message string `json:"message"`
		} `json:"params"`
	}
	if err := json.Unmarshal(r.InputRequests[confirmInputID], &req); err != nil || req.Params.Message == "" {
		t.Fatalf("no prompt: %s (%v)", r.Raw, err)
	}
	return req.Params.Message
}

// refused requires a stable error with its hint and no question.
func refused(t *testing.T, r confirmReply, message string) {
	t.Helper()
	var body apiErrorBody
	if !r.IsError || r.InputRequests != nil || json.Unmarshal([]byte(r.Text), &body) != nil ||
		body.Error != message || body.Hint == "" || body.Hint != errorHints[message] {
		t.Fatalf("want refusal %q: %s", message, r.Raw)
	}
}

func domainVisit(f apiFixture, method, target string, header ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, nil)
	for i := 0; i+1 < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	f.a.ServeHTTP(w, r)
	return w
}

func wantNotFound(t *testing.T, f apiFixture, target string) {
	t.Helper()
	w := domainVisit(f, "GET", target)
	if w.Code != 404 || w.Body.String() != "Not Found" || w.Header().Get("Content-Type") != "text/plain; charset=utf-8" ||
		w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Location") != "" || w.Header().Get("ETag") != "" {
		t.Fatalf("%s: %d %q %v", target, w.Code, w.Body, w.Header())
	}
}

func wantRedirect(t *testing.T, f apiFixture, location string) {
	t.Helper()
	for _, method := range []string{"GET", "HEAD"} {
		for _, target := range []string{"/_internal/front-page", "/_internal/front-page?", "/_internal/front-page?a=1&next=https://evil.example/"} {
			w := domainVisit(f, method, target, "X-Fserver-Content-Root", "x", "X-Forwarded-Uri", "/x")
			if w.Code != 302 || w.Header().Get("Location") != location || w.Body.Len() != 0 || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("%s %s: %d %q %v", method, target, w.Code, w.Body, w.Header())
			}
		}
	}
}

func serverDomain(t *testing.T, f apiFixture) (level string, domain domainReport) {
	t.Helper()
	var info struct {
		Level  string       `json:"level"`
		Domain domainReport `json:"domain"`
	}
	if err := json.Unmarshal(mcpTool(t, f, "server_info", map[string]any{}, false), &info); err != nil {
		t.Fatal(err)
	}
	return info.Level, info.Domain
}

func noSettingsFile(t *testing.T, f apiFixture) {
	t.Helper()
	if _, err := os.Lstat(f.a.s.domainPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("settings were written: %v", err)
	}
}

func pngBytes(t *testing.T, width, height int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, width, height))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func iconArgs(data []byte) map[string]any {
	return map[string]any{"content_base64": base64.StdEncoding.EncodeToString(data)}
}

// directPut calls the release core in-process, as only the MCP adapter can.
func directPut(f apiFixture, path, body string, approval *domainApproval) *httptest.ResponseRecorder {
	r := internal(httptest.NewRequest("PUT", "/_api/v1/domain/"+path, strings.NewReader(body)))
	if approval != nil {
		r = r.WithContext(context.WithValue(r.Context(), domainApprovalKey{}, approval))
	}
	r.Header.Set("Authorization", "Bearer "+f.key)
	w := httptest.NewRecorder()
	f.a.ServeHTTP(w, r)
	return w
}

func approvalFor(t *testing.T, f apiFixture, token string) *domainApproval {
	t.Helper()
	v, err := f.a.domainTarget(token)
	if err != nil {
		t.Fatal(err)
	}
	return &domainApproval{settings: v.digest, release: v.snapshot}
}

func wantCore(t *testing.T, w *httptest.ResponseRecorder, status int, message string) {
	t.Helper()
	assertAPIStatus(t, w, status)
	if body := decodeErrorBody(t, w.Body.Bytes()); body.Error != message {
		t.Fatalf("want %q: %s", message, w.Body)
	}
}

func TestDomainToolAnnotationsAndSchemas(t *testing.T) {
	f := testAPI(t)
	var list struct {
		Result struct {
			Tools []struct {
				Name        string
				InputSchema struct {
					Properties           map[string]any
					Required             []string
					AdditionalProperties *bool
				}
				Annotations struct {
					ReadOnly    bool  `json:"readOnlyHint"`
					Destructive *bool `json:"destructiveHint"`
					Idempotent  bool  `json:"idempotentHint"`
					OpenWorld   *bool `json:"openWorldHint"`
				}
				Meta map[string]any `json:"_meta"`
			}
		}
	}
	w := mcpPost(t, f, "tools/list", map[string]any{})
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"set_front_page": "off token url", "set_favicon": "content_base64 off"}
	found := 0
	for _, tool := range list.Result.Tools {
		properties, ok := want[tool.Name]
		if !ok {
			continue
		}
		found++
		a, s := tool.Annotations, tool.InputSchema
		var names []string
		for _, name := range []string{"content_base64", "off", "token", "url"} {
			if s.Properties[name] != nil {
				names = append(names, name)
			}
		}
		if a.ReadOnly || a.Destructive == nil || !*a.Destructive || !a.Idempotent || a.OpenWorld == nil || !*a.OpenWorld ||
			s.AdditionalProperties == nil || *s.AdditionalProperties || len(s.Required) != 0 || tool.Meta != nil ||
			strings.Join(names, " ") != properties || len(s.Properties) != len(names) {
			t.Fatalf("%s: %+v", tool.Name, tool)
		}
	}
	if found != 2 {
		t.Fatalf("found %d domain tools", found)
	}
}

func TestDomainNeedsAdminKey(t *testing.T) {
	admin := adminFixture(t)
	user := accountKey(t, admin, "user agent", defaultAccount)
	other := accountKey(t, admin, "other agent", "maria")
	theirs := mcpPublishFile(t, other, pageArgs("theirs", nil))
	for _, f := range []apiFixture{user, other} {
		for _, c := range []struct {
			tool string
			args map[string]any
		}{
			{"set_front_page", map[string]any{"url": "https://elsewhere.example/"}},
			{"set_front_page", map[string]any{"url": "not a url"}},
			{"set_front_page", map[string]any{"token": theirs.Token}},
			{"set_front_page", map[string]any{"token": "AAAAAAAAAAAAAAAAAAAAAA"}},
			{"set_front_page", map[string]any{"off": true}},
			{"set_favicon", map[string]any{"off": true}},
			{"set_favicon", map[string]any{"content_base64": "!"}},
		} {
			refused(t, confirmCall(t, f, c.tool, c.args, true, nil, ""), "admin key required")
			refused(t, confirmCall(t, f, c.tool, c.args, false, nil, ""), "admin key required")
		}
		// The core checks the level itself, approval or not.
		wantCore(t, directPut(f, "front-page", `{"off":true}`, approvalFor(t, f, "")), 403, "admin key required")
		wantCore(t, directPut(f, "favicon", `{"off":true}`, approvalFor(t, f, "")), 403, "admin key required")
	}
	// The routes are not public, even with an admin key.
	for _, path := range []string{"front-page", "favicon"} {
		r := httptest.NewRequest("PUT", "/_api/v1/domain/"+path, strings.NewReader(`{"off":true}`))
		r.Header.Set("Authorization", "Bearer "+admin.key)
		w := httptest.NewRecorder()
		admin.a.ServeHTTP(w, r)
		wantCore(t, w, 404, "not found")
	}
	// Admin adds nothing about other accounts' releases.
	refused(t, confirmCall(t, admin, "set_front_page", map[string]any{"token": theirs.Token}, true, nil, ""), "release not found")
	wantCore(t, directPut(admin, "front-page", `{"token":"`+theirs.Token+`"}`, &domainApproval{settings: approvalFor(t, admin, "").settings, release: &releaseConfirmation{}}), 404, "release not found")
	if raw := mcpTool(t, admin, "release_info", map[string]any{"token": theirs.Token}, true); toolError(t, raw) != "release not found" {
		t.Fatalf("admin sees another account: %s", raw)
	}
	noSettingsFile(t, admin)
	for f, want := range map[*apiFixture]string{&admin: levelAdmin, &user: levelUser, &other: levelUser} {
		if level, _ := serverDomain(t, *f); level != want {
			t.Fatalf("level %q, want %q", level, want)
		}
	}
}

func TestDomainArguments(t *testing.T) {
	f := adminFixture(t)
	token := "AAAAAAAAAAAAAAAAAAAAAA"
	for _, args := range []map[string]any{
		{}, {"off": false}, {"off": nil}, {"off": "true"}, {"url": nil}, {"token": nil}, {"url": 1}, {"url": []string{"https://a.example"}},
		{"url": "https://a.example/", "off": true}, {"url": "https://a.example/", "token": token}, {"token": token, "off": false},
		{"token": "short"}, {"token": ""}, {"off": true, "extra": 1}, {"URL": "https://a.example/"}, {"content_base64": "AA=="},
	} {
		refused(t, confirmCall(t, f, "set_front_page", args, true, nil, ""), "invalid set_front_page arguments")
	}
	for _, args := range []map[string]any{
		{}, {"off": false}, {"off": nil}, {"content_base64": nil}, {"content_base64": 1}, {"content_base64": "AA==", "off": true},
		{"off": true, "url": "https://a.example/"}, {"content": "AA=="},
	} {
		refused(t, confirmCall(t, f, "set_favicon", args, true, nil, ""), "invalid set_favicon arguments")
	}
	for tool, message := range map[string]string{"set_front_page": "invalid set_front_page arguments", "set_favicon": "invalid set_favicon arguments"} {
		duplicate := func(r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			b = bytes.Replace(b, []byte(`"off":true`), []byte(`"off":true,"off":true`), 1)
			r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(b)), int64(len(b))
		}
		refused(t, confirmCall(t, f, tool, map[string]any{"off": true}, true, nil, "", duplicate), message)
	}
	wantCore(t, directPut(f, "front-page", `{"off":true,"extra":1}`, approvalFor(t, f, "")), 400, "invalid tool arguments")
	noSettingsFile(t, f)
}

func TestDomainFrontURLGrammar(t *testing.T) {
	f := testAPI(t)
	for _, good := range []string{
		"https://a.example", "https://a.example/", "https://Sub.A-b.example:8443/p%20q?x=%2F&y=1#frag", "https://xn--bcher-kva.example/",
		"https://shop.example.xn--p1ai/", "https://a.example./", "https://a.example:65535/", "https://example.test.evil.example/",
		"https://a.example/" + strings.Repeat("x", frontURLMax-len("https://a.example/")),
	} {
		url := good
		if _, _, msg := f.a.checkFrontPage(frontPageArgs{URL: &url}); msg != "" {
			t.Errorf("refused %q: %s", good, msg)
		}
	}
	for _, bad := range []string{
		"", "a.example", "//a.example/", "http://a.example/", "HTTPS://a.example/", "ftp://a.example/", "https:a.example", "https://", "https:///p",
		"https://localhost/", "https://user@a.example/", "https://user:pw@a.example/", "https://@a.example/",
		"https://192.0.2.1/", "https://2130706433/", "https://1.2.3/", "https://0x7f.0.0.0x1/", "https://[::1]/", "https://[2001:db8::1]:443/",
		"https://bücher.example/", "https://a%2eexample.com/", "https://%C3%BC.example/", "https://a_b.example/", "https://-a.example/",
		"https://a-.example/", "https://a..example/", "https://a.example../", "https://." + "example/",
		"https://a.example:/", "https://a.example:0/", "https://a.example:65536/", "https://a.example:x/", "https://a.example:1:2/",
		" https://a.example/", "https://a.example/ ", "https://a.example/a b", "https://a.example/\n", "https://a.example/\x7f", "https://a.example\\@evil.example/",
		"https://a.example/%", "https://a.example/%zz", "https://a.example/?q=%", "https://a.example/#%z",
		"https://" + strings.Repeat("a", 64) + ".example/", "https://" + strings.Repeat("a.", 127) + "example/",
		"https://a.example/" + strings.Repeat("x", frontURLMax),
	} {
		url := bad
		if _, _, msg := f.a.checkFrontPage(frontPageArgs{URL: &url}); msg != "invalid front page url" {
			t.Errorf("accepted %q: %q", bad, msg)
		}
	}
	admin := adminFixture(t)
	for _, own := range []string{"https://example.test/", "https://EXAMPLE.Test/x", "https://example.test./", "https://example.test:8443/", "https://example.test:443"} {
		refused(t, confirmCall(t, admin, "set_front_page", map[string]any{"url": own}, true, nil, ""), "front page url must not be this server")
		wantCore(t, directPut(admin, "front-page", `{"url":"`+own+`"}`, approvalFor(t, admin, "")), 400, "front page url must not be this server")
	}
	noSettingsFile(t, admin)
}

func TestDomainFrontPageURL(t *testing.T) {
	f := adminFixture(t)
	wantNotFound(t, f, "/_internal/front-page")
	wantNotFound(t, f, "/_internal/front-page?x=1")
	const target = "https://Elsewhere.example:8443/a%20b?x=%2F&utm=1#top"
	args := map[string]any{"url": target}
	ask := domainAsk(t, f, "set_front_page", args)
	if prompt := promptOf(t, ask); !strings.Contains(prompt, target) || !strings.Contains(prompt, domainRootURL) || !strings.Contains(prompt, "answers Not Found") {
		t.Fatalf("prompt %q", prompt)
	}
	noSettingsFile(t, f)
	log := auditLines(t, func() {
		if out := domainSet(t, f, "set_front_page", args); out.Domain.FrontPage != (frontPageReport{Kind: "url", URL: target, Status: "active"}) || out.Notice != "" {
			t.Fatalf("result %+v", out)
		}
		wantRedirect(t, f, target)
	})
	if b := mustJSON(t, log); bytes.Contains(b, []byte("lsewhere")) {
		t.Fatalf("the log names the redirect target: %s", b)
	}
	for _, method := range []string{"POST", "PUT", "DELETE", "OPTIONS"} {
		if w := domainVisit(f, method, "/_internal/front-page"); w.Code != 405 || w.Header().Get("Location") != "" {
			t.Fatalf("%s: %d", method, w.Code)
		}
	}
	// Other accounts see the public address; it is not a secret.
	other := accountKey(t, f, "maria agent", "maria")
	if _, domain := serverDomain(t, other); domain.FrontPage.URL != target {
		t.Fatalf("report %+v", domain)
	}
	if prompt := promptOf(t, domainAsk(t, f, "set_front_page", map[string]any{"off": true})); !strings.Contains(prompt, "redirects to "+target) {
		t.Fatalf("prompt %q", prompt)
	}
	// A base URL that moved onto the stored address stops the loop.
	f.a.ownHost = "elsewhere.example"
	wantNotFound(t, f, "/_internal/front-page")
	if _, domain := serverDomain(t, f); domain.FrontPage.Status != "unavailable" || domain.FrontPage.URL != target {
		t.Fatalf("report %+v", domain)
	}
	f.a.ownHost = "example.test"
	domainSet(t, f, "set_front_page", map[string]any{"off": true})
	wantNotFound(t, f, "/_internal/front-page")
	if _, domain := serverDomain(t, f); domain.FrontPage != (frontPageReport{Kind: "off", Status: "off"}) || domain.Favicon != (faviconReport{}) {
		t.Fatalf("report %+v", domain)
	}
}

func siteArgs(extra map[string]any, paths ...string) map[string]any {
	var files []map[string]any
	for _, p := range paths {
		files = append(files, map[string]any{"path": p, "text": "<!doctype html><title>" + p + "</title>"})
	}
	args := map[string]any{"idempotency_key": requestID(), "files": files}
	for k, v := range extra {
		args[k] = v
	}
	return args
}

func TestDomainFrontPageRelease(t *testing.T) {
	admin := adminFixture(t)
	user := accountKey(t, admin, "user agent", defaultAccount)
	other := accountKey(t, admin, "maria agent", "maria")
	rootless := mcpPublishFile(t, user, siteArgs(nil, "a.html", "b.html"))
	refused(t, confirmCall(t, admin, "set_front_page", map[string]any{"token": rootless.Token}, true, nil, ""), "release has no page at its root")
	refused(t, confirmCall(t, admin, "set_front_page", map[string]any{"token": "AAAAAAAAAAAAAAAAAAAAAA"}, true, nil, ""), "release not found")

	v := mcpPublishFile(t, user, siteArgs(map[string]any{"label": "Home‮ page"}, "index.html", "about.html"))
	args := map[string]any{"token": v.Token}
	prompt := promptOf(t, domainAsk(t, admin, "set_front_page", args))
	for _, want := range []string{`the release "Home page"`, v.URL, "learns this release link", "Other keys of account owner can still change"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt lacks %q: %s", want, prompt)
		}
	}
	if strings.Contains(prompt, "password") || strings.Contains(prompt, "deleted automatically") || strings.Contains(prompt, "expires at") {
		t.Fatalf("prompt %q", prompt)
	}
	out := domainSet(t, admin, "set_front_page", args)
	if out.Domain.FrontPage != (frontPageReport{Kind: "release", URL: v.URL, Token: v.Token, Status: "active"}) || out.Notice != "" {
		t.Fatalf("result %+v", out)
	}
	wantRedirect(t, admin, v.URL)
	if _, domain := serverDomain(t, user); domain.FrontPage.Token != v.Token || domain.FrontPage.URL != v.URL {
		t.Fatalf("owner report %+v", domain)
	}
	if _, domain := serverDomain(t, other); domain.FrontPage != (frontPageReport{Kind: "release", Status: "active"}) {
		t.Fatalf("other account report %+v", domain)
	}

	// Any key of account owner still controls the release itself.
	mcpPublishFile(t, user, siteArgs(map[string]any{"token": v.Token}, "a.html", "b.html"))
	wantNotFound(t, admin, "/_internal/front-page")
	if _, domain := serverDomain(t, admin); domain.FrontPage.Status != "unavailable" || domain.FrontPage.Token != v.Token {
		t.Fatalf("report %+v", domain)
	}
	if p := promptOf(t, domainAsk(t, admin, "set_front_page", map[string]any{"off": true})); !strings.Contains(p, "unavailable") {
		t.Fatalf("prompt %q", p)
	}
	mcpPublishFile(t, user, siteArgs(map[string]any{"token": v.Token}, "index.html", "b.html"))
	wantRedirect(t, admin, v.URL)

	// A single file, and its link after a rename.
	single := mcpPublishFile(t, user, siteArgs(map[string]any{"token": v.Token}, "one report.html"))
	wantRedirect(t, admin, single.URL)
	renamed := mcpPublishFile(t, user, siteArgs(map[string]any{"token": v.Token}, "two.html"))
	if renamed.URL == single.URL {
		t.Fatal("rename kept the link")
	}
	wantRedirect(t, admin, renamed.URL)

	mcpTool(t, user, "set_password", map[string]any{"token": v.Token, "password": "correct horse battery"}, false)
	wantRedirect(t, admin, renamed.URL)
	mcpTool(t, user, "set_expiry", map[string]any{"token": v.Token, "expires_in_days": 2}, false)
	ask := promptOf(t, domainAsk(t, admin, "set_front_page", args))
	if !strings.Contains(ask, "visitor password") || !strings.Contains(ask, "expires at ") || strings.Contains(ask, "deleted") {
		t.Fatalf("prompt %q", ask)
	}
	if out = domainSet(t, admin, "set_front_page", args); !strings.Contains(out.Notice, "visitor password") || !strings.Contains(out.Notice, "until set_expiry makes it work again") {
		t.Fatalf("notice %q", out.Notice)
	}
	mcpTool(t, user, "set_expiry", map[string]any{"token": v.Token, "expires_in_days": 2, "after_expiry": "delete"}, false)
	if ask = promptOf(t, domainAsk(t, admin, "set_front_page", args)); !strings.Contains(ask, "deleted automatically at ") {
		t.Fatalf("prompt %q", ask)
	}
	mcpTool(t, user, "set_expiry", map[string]any{"token": v.Token, "expires_in_days": 2, "after_expiry": "keep"}, false)

	past := time.Now().Add(-time.Minute)
	if _, err := admin.a.s.setExpiry(v.Token, &past); err != nil {
		t.Fatal(err)
	}
	wantNotFound(t, admin, "/_internal/front-page")
	refused(t, confirmCall(t, admin, "set_front_page", args, true, nil, ""), "release not found")
	// The kept release survives the sweep and is the front page again after it.
	if n, err := admin.a.sweepExpired(time.Now()); n != 0 || err != nil {
		t.Fatal(n, err)
	}
	wantNotFound(t, admin, "/_internal/front-page")
	mcpTool(t, user, "set_expiry", map[string]any{"token": v.Token, "expires_in_days": 0}, false)
	wantRedirect(t, admin, renamed.URL)

	policy := admin.a.s.policies + "/" + v.Token + ".json"
	saved, err := os.ReadFile(policy)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(policy, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	wantNotFound(t, admin, "/_internal/front-page")
	refused(t, confirmCall(t, admin, "set_front_page", args, true, nil, ""), "could not read release policy")
	if err = os.WriteFile(policy, saved, 0600); err != nil {
		t.Fatal(err)
	}
	wantRedirect(t, admin, renamed.URL)

	mcpTool(t, user, "delete_release", map[string]any{"token": v.Token}, false)
	wantNotFound(t, admin, "/_internal/front-page")
	if _, domain := serverDomain(t, admin); domain.FrontPage != (frontPageReport{Kind: "release", Token: v.Token, Status: "unavailable"}) {
		t.Fatalf("report %+v", domain)
	}
}

func TestDomainReleaseChangesDuringConfirmation(t *testing.T) {
	f := adminFixture(t)
	v := mcpPublishFile(t, f, pageArgs("home", nil))
	args := map[string]any{"token": v.Token}
	past := time.Now().Add(-time.Minute)

	state := domainAsk(t, f, "set_front_page", args).RequestState
	stale := approvalFor(t, f, v.Token)
	mcpPublishFile(t, f, pageArgs("changed", map[string]any{"token": v.Token}))
	if r := domainAccept(t, f, "set_front_page", args, state); r.ResultType != "input_required" {
		t.Fatalf("approval of the old content: %s", r.Raw)
	}
	body := `{"token":"` + v.Token + `"}`
	wantCore(t, directPut(f, "front-page", body, stale), 409, "release changed since confirmation")
	wantCore(t, directPut(f, "front-page", body, &domainApproval{settings: approvalFor(t, f, "").settings}), 403, "confirmation required")

	state = domainAsk(t, f, "set_front_page", args).RequestState
	stale = approvalFor(t, f, v.Token)
	if _, err := f.a.s.setExpiry(v.Token, &past); err != nil {
		t.Fatal(err)
	}
	refused(t, domainAccept(t, f, "set_front_page", args, state), "release not found")
	wantCore(t, directPut(f, "front-page", body, stale), 404, "release not found")

	mcpTool(t, f, "set_expiry", map[string]any{"token": v.Token, "expires_in_days": 0}, false)
	state = domainAsk(t, f, "set_front_page", args).RequestState
	mcpTool(t, f, "delete_release", map[string]any{"token": v.Token}, false)
	refused(t, domainAccept(t, f, "set_front_page", args, state), "release not found")
	noSettingsFile(t, f)
}

func TestDomainConfirmationIsMandatory(t *testing.T) {
	f := adminFixture(t)
	v := mcpPublishFile(t, f, pageArgs("home", nil))
	calls := []struct {
		tool string
		args map[string]any
		path string
	}{
		{"set_front_page", map[string]any{"url": "https://a.example/"}, "front-page"},
		{"set_front_page", map[string]any{"token": v.Token}, "front-page"},
		{"set_front_page", map[string]any{"off": true}, "front-page"},
		{"set_favicon", iconArgs(pngBytes(t, 16, 16)), "favicon"},
		{"set_favicon", map[string]any{"off": true}, "favicon"},
	}
	urlOnly := func(r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		b = bytes.Replace(b, []byte(`"form":{}`), []byte(`"url":{}`), 1)
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(b)), int64(len(b))
	}
	for _, c := range calls {
		refused(t, confirmCall(t, f, c.tool, c.args, false, nil, ""), "confirmation required")
		refused(t, confirmCall(t, f, c.tool, c.args, false, accepted(true), "made-up"), "confirmation required")
		refused(t, confirmCall(t, f, c.tool, c.args, true, nil, "", urlOnly), "confirmation required")
		// A 2025-06-18 client.
		if raw := mcpTool(t, f, c.tool, c.args, true); toolError(t, raw) != "confirmation required" {
			t.Fatalf("%s: %s", c.tool, raw)
		}
		wantCore(t, directPut(f, c.path, string(mustJSON(t, c.args)), nil), 403, "confirmation required")

		first := domainAsk(t, f, c.tool, c.args)
		for _, answer := range []map[string]any{{"action": "decline"}, {"action": "cancel"}, accepted(false), accepted("true"), {"action": "accept"}} {
			refused(t, confirmCall(t, f, c.tool, c.args, true, answer, first.RequestState), "cancelled: the user did not confirm")
		}
		tampered := []byte(first.RequestState)
		tampered[len(tampered)/2] ^= 1
		for _, state := range []string{"", "not-base64!", string(tampered)} {
			if r := domainAccept(t, f, c.tool, c.args, state); r.ResultType != "input_required" {
				t.Fatalf("%s with state %q: %s", c.tool, state, r.Raw)
			}
		}
	}
	// A state answers only its own key, tool and arguments.
	_, secondKey, err := f.tokens.CreateLevel("second admin", defaultAccount, 0, levelAdmin)
	if err != nil {
		t.Fatal(err)
	}
	second := f
	second.key = secondKey
	off := map[string]any{"off": true}
	front := domainAsk(t, f, "set_front_page", off).RequestState
	icon := domainAsk(t, f, "set_favicon", off).RequestState
	other := domainAsk(t, f, "set_front_page", calls[0].args).RequestState
	remove := confirmCall(t, f, "delete_release", map[string]any{"token": v.Token}, true, nil, "").RequestState
	for _, r := range []confirmReply{
		domainAccept(t, second, "set_front_page", off, front),
		domainAccept(t, f, "set_front_page", off, icon),
		domainAccept(t, f, "set_favicon", off, front),
		domainAccept(t, f, "set_front_page", off, other),
		domainAccept(t, f, "set_front_page", off, remove),
		domainAccept(t, f, "set_front_page", map[string]any{"token": v.Token}, front),
	} {
		if r.ResultType != "input_required" {
			t.Fatalf("state reused: %s", r.Raw)
		}
	}
	if r := domainAccept(t, f, "delete_release", map[string]any{"token": v.Token}, front); r.ResultType != "input_required" || !releaseExists(t, f, v.Token) {
		t.Fatalf("domain state deleted a release: %s", r.Raw)
	}
	noSettingsFile(t, f)

	// An expired state, built as the server builds it, asks again.
	identity, err := f.tokens.Authenticate(f.key, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	digest := approvalFor(t, f, "").settings
	yes := true
	target := confirmTarget{Tool: "set_front_page", Arguments: argumentsDigest(&frontPageArgs{Off: &yes}), Release: sha256.Sum256(digest[:])}
	expired := f.a.confirmState(identity, target, time.Now().Add(-confirmLifetime-2*time.Second))
	if r := domainAccept(t, f, "set_front_page", off, expired); r.ResultType != "input_required" {
		t.Fatalf("expired state: %s", r.Raw)
	}
	noSettingsFile(t, f)
	if r := domainAccept(t, f, "set_front_page", off, f.a.confirmState(identity, target, time.Now())); r.ResultType != "complete" || r.IsError {
		t.Fatalf("the same state while fresh: %s", r.Raw)
	}
}

func TestDomainConcurrentChanges(t *testing.T) {
	f := adminFixture(t)
	front := map[string]any{"url": "https://a.example/"}
	icon := iconArgs(pngBytes(t, 16, 16))
	frontState := domainAsk(t, f, "set_front_page", front).RequestState
	iconState := domainAsk(t, f, "set_favicon", icon).RequestState
	stale := approvalFor(t, f, "")
	if r := domainAccept(t, f, "set_favicon", icon, iconState); r.IsError || r.ResultType != "complete" {
		t.Fatalf("favicon: %s", r.Raw)
	}
	r := domainAccept(t, f, "set_front_page", front, frontState)
	if r.ResultType != "input_required" {
		t.Fatalf("approval of older settings: %s", r.Raw)
	}
	wantCore(t, directPut(f, "front-page", `{"url":"https://a.example/"}`, stale), 409, "domain settings changed since confirmation")
	if done := domainAccept(t, f, "set_front_page", front, r.RequestState); done.IsError || done.ResultType != "complete" {
		t.Fatalf("front page: %s", done.Raw)
	}
	if _, domain := serverDomain(t, f); !domain.Favicon.Set || domain.FrontPage.URL != "https://a.example/" {
		t.Fatalf("a change was lost: %+v", domain)
	}
	// An accepted answer is spent, also when the settings return to what they were.
	off := map[string]any{"off": true}
	domainAccept(t, f, "set_front_page", off, domainAsk(t, f, "set_front_page", off).RequestState)
	before, err := os.ReadFile(f.a.s.domainPath())
	if err != nil {
		t.Fatal(err)
	}
	state := domainAsk(t, f, "set_front_page", front).RequestState
	spent := approvalFor(t, f, "")
	if done := domainAccept(t, f, "set_front_page", front, state); done.IsError || done.ResultType != "complete" {
		t.Fatalf("front page: %s", done.Raw)
	}
	domainAccept(t, f, "set_front_page", off, domainAsk(t, f, "set_front_page", off).RequestState)
	if after, err := os.ReadFile(f.a.s.domainPath()); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("the settings did not return to the same content: %v", err)
	}
	if again := domainAccept(t, f, "set_front_page", front, state); again.ResultType != "input_required" {
		t.Fatalf("a spent answer was accepted: %s", again.Raw)
	}
	wantCore(t, directPut(f, "front-page", `{"url":"https://a.example/"}`, spent), 409, "domain settings changed since confirmation")
	wantNotFound(t, f, "/_internal/front-page")
	// Writes approved against the same settings: exactly one is saved.
	approval := approvalFor(t, f, "")
	codes := make([]int, 8)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := `{"url":"https://b` + string(rune('0'+i)) + `.example/"}`
			path := "front-page"
			if i%2 == 1 {
				body, path = `{"off":true}`, "favicon"
			}
			codes[i] = directPut(f, path, body, approval).Code
		}()
	}
	wg.Wait()
	saved := 0
	for _, code := range codes {
		if code == 200 {
			saved++
		} else if code != 409 {
			t.Fatalf("codes %v", codes)
		}
	}
	if saved != 1 {
		t.Fatalf("codes %v", codes)
	}
}

func TestDomainFavicon(t *testing.T) {
	f := adminFixture(t)
	wantNotFound(t, f, "/_internal/favicon")
	icon := pngBytes(t, 32, 16)
	sum := sha256.Sum256(icon)
	hexSum := hex.EncodeToString(sum[:])
	etag := `"` + hexSum + `"`
	prompt := promptOf(t, domainAsk(t, f, "set_favicon", iconArgs(icon)))
	for _, want := range []string{"32 by 16 pixels", domainRootURL + "favicon.ico", "every release on the domain that names no icon"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt lacks %q: %s", want, prompt)
		}
	}
	out := domainSet(t, f, "set_favicon", iconArgs(icon))
	if want := (faviconReport{Set: true, Bytes: len(icon), SHA256: hexSum}); out.Domain.Favicon != want {
		t.Fatalf("result %+v", out)
	}
	for _, target := range []string{"/_internal/favicon", "/_internal/favicon?", "/_internal/favicon?v=2"} {
		w := domainVisit(f, "GET", target)
		h := w.Header()
		if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), icon) || h.Get("Content-Type") != "image/png" ||
			h.Get("Cache-Control") != "public, no-cache" || len(h.Values("Cache-Control")) != 1 || h.Get("ETag") != etag {
			t.Fatalf("%s: %d %v", target, w.Code, h)
		}
	}
	if w := domainVisit(f, "HEAD", "/_internal/favicon"); w.Code != 200 || w.Header().Get("ETag") != etag || w.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("HEAD: %d %v", w.Code, w.Header())
	}
	for _, match := range []string{etag, "W/" + etag, `"other", ` + etag, "*"} {
		w := domainVisit(f, "GET", "/_internal/favicon", "If-None-Match", match)
		if w.Code != 304 || w.Body.Len() != 0 || w.Header().Get("Cache-Control") != "public, no-cache" || w.Header().Get("ETag") != etag {
			t.Fatalf("If-None-Match %s: %d %v", match, w.Code, w.Header())
		}
	}
	if w := domainVisit(f, "GET", "/_internal/favicon", "If-None-Match", `"other"`); w.Code != 200 {
		t.Fatalf("other tag: %d", w.Code)
	}
	if w := domainVisit(f, "POST", "/_internal/favicon"); w.Code != 405 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("POST: %d", w.Code)
	}
	largest := pngBytes(t, faviconMaxSide, faviconMaxSide)
	if p := promptOf(t, domainAsk(t, f, "set_favicon", iconArgs(largest))); !strings.Contains(p, "Now an icon of ") {
		t.Fatalf("prompt %q", p)
	}
	domainSet(t, f, "set_favicon", iconArgs(largest))
	if w := domainVisit(f, "GET", "/_internal/favicon", "If-None-Match", etag); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), largest) {
		t.Fatalf("replaced icon: %d", w.Code)
	}
	domainSet(t, f, "set_favicon", map[string]any{"off": true})
	wantNotFound(t, f, "/_internal/favicon")
	if _, domain := serverDomain(t, f); domain.Favicon != (faviconReport{}) {
		t.Fatalf("report %+v", domain)
	}
}

func TestDomainFaviconRefusals(t *testing.T) {
	f := adminFixture(t)
	valid := pngBytes(t, 16, 16)
	corrupt := bytes.Clone(valid)
	corrupt[bytes.Index(corrupt, []byte("IDAT"))+6] ^= 0xff
	// A header claiming huge dimensions, with a matching checksum.
	huge := bytes.Clone(valid)
	binary.BigEndian.PutUint32(huge[16:], 100000)
	binary.BigEndian.PutUint32(huge[20:], 100000)
	binary.BigEndian.PutUint32(huge[29:], crc32.ChecksumIEEE(huge[12:29]))
	oversized := append(bytes.Clone(valid), make([]byte, faviconMaxBytes+1-len(valid))...)
	encode := base64.StdEncoding.EncodeToString
	// The PNG size differs between Go versions; this length always needs padding.
	padded := encode(append(bytes.Clone(valid), make([]byte, 3-(len(valid)+2)%3)...))
	if !strings.HasSuffix(padded, "=") {
		t.Fatal("the unpadded case needs padding to remove")
	}
	for name, content := range map[string]string{
		"empty": "", "not base64": "!!!", "unpadded": strings.TrimRight(padded, "="), "not a PNG": encode([]byte("<svg/>")),
		"ICO": encode([]byte{0, 0, 1, 0, 1, 0, 16, 16}), "truncated": encode(valid[:len(valid)-20]), "header only": encode(valid[:33]),
		"corrupt": encode(corrupt), "huge dimensions": encode(huge), "too wide": encode(pngBytes(t, faviconMaxSide+1, 1)),
		"too tall": encode(pngBytes(t, 1, faviconMaxSide+1)), "too large": encode(oversized), "much too large": strings.Repeat("A", 200000),
	} {
		t.Run(name, func(t *testing.T) {
			refused(t, confirmCall(t, f, "set_favicon", map[string]any{"content_base64": content}, true, nil, ""), "invalid favicon image")
		})
	}
	wantCore(t, directPut(f, "favicon", `{"content_base64":"`+encode(corrupt)+`"}`, approvalFor(t, f, "")), 400, "invalid favicon image")
	noSettingsFile(t, f)
}

func TestDomainSettingsSurviveRestartAndDamage(t *testing.T) {
	f := adminFixture(t)
	icon := pngBytes(t, 8, 8)
	domainSet(t, f, "set_front_page", map[string]any{"url": "https://a.example/"})
	domainSet(t, f, "set_favicon", iconArgs(icon))
	path := f.a.s.domainPath()
	for p, mode := range map[string]fs.FileMode{path: 0600, f.a.s.domainDir(): 0700} {
		if st, err := os.Lstat(p); err != nil || st.Mode().Perm() != mode {
			t.Fatalf("mode of %s: %v %v", p, st, err)
		}
	}
	restarted, err := newAPIServer(f.a.s, f.tokens, f.a.cfg)
	if err != nil {
		t.Fatal(err)
	}
	f.a = restarted
	wantRedirect(t, f, "https://a.example/")
	if w := domainVisit(f, "GET", "/_internal/favicon"); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), icon) {
		t.Fatalf("after restart: %d", w.Code)
	}
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		content string
		mode    fs.FileMode
	}{
		{"{", 0600}, {"", 0600}, {"null", 0600}, {`{"version":2}`, 0600}, {`{"version":1,"extra":1}`, 0600}, {`{"version":1,"version":1}`, 0600},
		{`{"version":1,"front_page_url":"http://a.example/"}`, 0600}, {`{"version":1,"front_page_token":"short"}`, 0600},
		{`{"version":1,"front_page_url":"https://a.example/","front_page_token":"AAAAAAAAAAAAAAAAAAAAAA"}`, 0600},
		{`{"version":1,"favicon":"c3Zn"}`, 0600}, {`{"version":1,"favicon":""}`, 0600}, {`{"version":1,"favicon":null}`, 0600},
		{string(good), 0644}, {strings.Repeat(" ", domainMaxBytes) + string(good), 0600},
	} {
		if err = os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, []byte(c.content), c.mode); err != nil {
			t.Fatal(err)
		}
		if err = os.Chmod(path, c.mode); err != nil {
			t.Fatal(err)
		}
		wantNotFound(t, f, "/_internal/front-page")
		wantNotFound(t, f, "/_internal/favicon")
		if _, domain := serverDomain(t, f); domain.FrontPage != (frontPageReport{Kind: "off", Status: "damaged"}) || domain.Favicon != (faviconReport{}) {
			t.Fatalf("%.80q: %+v", c.content, domain)
		}
		refused(t, confirmCall(t, f, "set_front_page", map[string]any{"off": true}, true, nil, ""), "domain settings are damaged")
		wantCore(t, directPut(f, "favicon", `{"off":true}`, &domainApproval{}), 500, "domain settings are damaged")
		if after, err := os.ReadFile(path); err != nil || string(after) != c.content {
			t.Fatalf("a damaged file was rewritten: %.80q %v", after, err)
		}
	}
	// Logged once until the file reads again.
	damaged := func() int {
		lines := auditLines(t, func() {
			domainVisit(f, "GET", "/_internal/front-page")
			domainVisit(f, "GET", "/_internal/favicon")
			domainVisit(f, "GET", "/_internal/front-page")
		})
		n := 0
		for _, line := range lines {
			if line["error"] == "unreadable domain settings" {
				n++
			}
		}
		return n
	}
	f.a.reported.Delete("domain settings")
	if first, again := damaged(), damaged(); first != 1 || again != 0 {
		t.Fatalf("logged %d then %d times", first, again)
	}
	// Moving the file aside recovers.
	if err = os.Rename(path, path+".damaged"); err != nil {
		t.Fatal(err)
	}
	wantNotFound(t, f, "/_internal/front-page")
	domainSet(t, f, "set_front_page", map[string]any{"url": "https://a.example/"})
	wantRedirect(t, f, "https://a.example/")
}

func TestDomainWriteFailures(t *testing.T) {
	f := adminFixture(t)
	fail := func(dir string) {
		f.a.s.syncDir = func(p string) error {
			if p == dir {
				return errors.New("injected")
			}
			return syncDir(p)
		}
	}
	set := func(target string) confirmReply {
		args := map[string]any{"url": target}
		return domainAccept(t, f, "set_front_page", args, domainAsk(t, f, "set_front_page", args).RequestState)
	}
	fail(f.a.s.root)
	refused(t, set("https://a.example/"), "could not save domain settings")
	noSettingsFile(t, f)
	fail(f.a.s.domainDir())
	log := auditLines(t, func() { refused(t, set("https://b.example/"), "domain change outcome is unknown") })
	ambiguous := false
	for _, line := range log {
		if line["operation"] == "set_front_page" {
			ambiguous = line["ambiguous"] == true
		}
	}
	if !ambiguous {
		t.Fatalf("not logged as ambiguous: %v", log)
	}
	if _, domain := serverDomain(t, f); domain.FrontPage.URL != "https://b.example/" {
		t.Fatalf("report %+v", domain)
	}
	// The file cannot be written: the old settings stay.
	if os.Getuid() != 0 {
		f.a.s.syncDir = func(p string) error { // runs just before the write
			if p == f.a.s.root {
				return os.Chmod(f.a.s.domainDir(), 0500)
			}
			return syncDir(p)
		}
		refused(t, set("https://c.example/"), "could not save domain settings")
		if _, domain := serverDomain(t, f); domain.FrontPage.URL != "https://b.example/" {
			t.Fatalf("report %+v", domain)
		}
		if err := os.Chmod(f.a.s.domainDir(), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// A directory in the way of the file: damaged, so changes are refused.
	f.a.s.syncDir = syncDir
	if err := os.Remove(f.a.s.domainPath()); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(f.a.s.domainPath(), 0700); err != nil {
		t.Fatal(err)
	}
	refused(t, confirmCall(t, f, "set_front_page", map[string]any{"off": true}, true, nil, ""), "domain settings are damaged")
}

func TestDomainErrorsHaveHints(t *testing.T) {
	for _, err := range []error{errDomainDamaged, errDomainChanged, errConfirmationChanged, errDomainAmbiguous, errDomainApproval,
		errFrontGone, errFrontPolicy, errFrontRootless, errDomainUnsaved} {
		if status, msg := domainProblem(err); status < 400 || errorHints[msg] == "" {
			t.Errorf("%v: %d %q has no hint", err, status, msg)
		}
	}
}
