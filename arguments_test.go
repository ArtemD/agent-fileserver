package main

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

const (
	emptyPassword = "password is empty; omit it instead"
	emptyToken    = "token is empty; omit it instead"
	emptyFilename = "filename is empty; omit it instead"
)

// publishToolArgs returns valid arguments for each tool that takes publish options.
func publishToolArgs(t *testing.T) map[string]map[string]any {
	t.Helper()
	archive := fixtureTar(t, tarFixture{"index.html", 0, "new", nil})
	return map[string]map[string]any{
		"publish_files":        fileArgs("index.html", "new", nil),
		"publish_archive":      {"idempotency_key": requestID(), "archive_base64": base64.StdEncoding.EncodeToString(archive)},
		"begin_upload":         beginArgs(archive, nil),
		"upload_from_computer": {},
	}
}

func with(args map[string]any, name string, value any) map[string]any {
	out := map[string]any{}
	for k, v := range args {
		out[k] = v
	}
	out[name] = value
	return out
}

func releaseState(t *testing.T, f apiFixture) string {
	t.Helper()
	f.a.mu.Lock()
	defer f.a.mu.Unlock()
	raw := mcpTool(t, f, "list_releases", map[string]any{}, false)
	if len(f.a.tickets) != 0 {
		t.Fatalf("%d upload tickets were minted", len(f.a.tickets))
	}
	return string(raw)
}

// An empty string is not the same as an omitted argument: it is refused, so an
// unset variable cannot publish publicly or create a second release (issue #92).
func TestEmptyArgumentsAreRefused(t *testing.T) {
	f := testAPI(t)
	existing := mcpPublishFile(t, f, fileArgs("index.html", "old", nil))
	before := string(mcpTool(t, f, "list_releases", map[string]any{}, false))
	for tool, valid := range publishToolArgs(t) {
		cases := map[string]map[string]any{
			emptyPassword: with(valid, "password", ""),
			emptyToken:    with(valid, "token", ""),
		}
		if tool == "begin_upload" {
			cases[emptyFilename] = with(valid, "filename", "")
		}
		for want, args := range cases {
			for _, a := range []map[string]any{args, with(args, "token", existing.Token)} {
				if want == emptyToken && a["token"] != "" {
					continue
				}
				got := mcpRefused(t, f, tool, a)
				if got.Error != want || got.Hint == "" || got.Hint != errorHints[want] {
					t.Errorf("%s: got %q (hint %q), want %q", tool, got.Error, got.Hint, want)
				}
			}
		}
		// Explicit null stays refused.
		for _, name := range []string{"password", "token", "label"} {
			mcpRefused(t, f, tool, with(valid, name, nil))
		}
	}
	mcpRefused(t, f, "begin_upload", with(publishToolArgs(t)["begin_upload"], "filename", nil))
	if after := releaseState(t, f); after != before {
		t.Fatalf("a refused call changed releases:\n%s\n%s", before, after)
	}
}

func TestOmittedArgumentsAndEmptyLabelKeepTheirMeaning(t *testing.T) {
	f := testAPI(t)
	for tool, args := range publishToolArgs(t) {
		args = with(args, "label", "")
		if tool == "begin_upload" || tool == "upload_from_computer" {
			mcpTool(t, f, tool, args, false)
			continue
		}
		v, _ := mcpView(t, f, tool, args)
		if v.Protected || v.Label != "" {
			t.Fatalf("%s: %+v", tool, v)
		}
	}
	first := mcpPublishFile(t, f, fileArgs("index.html", "a", map[string]any{"label": "kept", "password": "password-1234"}))
	updated := mcpPublishFile(t, f, fileArgs("index.html", "b", map[string]any{"label": "", "token": first.Token}))
	if updated.Token != first.Token || updated.Label != "kept" || !updated.Protected {
		t.Fatalf("update changed more than the content: %+v", updated)
	}
}

// An invalid call is refused before the user is asked to confirm an update.
func TestInvalidUpdateNeverAsks(t *testing.T) {
	f := testAPI(t)
	token := mcpPublishFile(t, f, fileArgs("index.html", "old", nil)).Token
	valid := publishToolArgs(t)
	b64 := base64.StdEncoding.EncodeToString
	file := func(m map[string]any) []map[string]any { return []map[string]any{m} }
	type change = map[string]any
	common := []struct {
		name  string
		value any
	}{{"password", ""}, {"password", "short"}, {"password", "with\ncontrol"}, {"password", strings.Repeat("p", 73)},
		{"expires_in_days", -1}, {"expires_in_days", 3651}, {"label", "a\nb"}, {"idempotency_key", "short"}}
	specific := map[string][]change{
		"publish_files": {
			{"files": []map[string]any{}},
			{"files": file(change{"path": "index.html"})},
			{"files": file(change{"path": "index.html", "text": "x", "content_base64": "eA=="})},
			{"files": file(change{"path": "../x", "text": "x"})},
			{"files": []change{{"path": "a", "text": "x"}, {"path": "a", "text": "y"}}},
			{"files": file(change{"path": "a", "content_base64": "eA"})},
			{"files": file(change{"path": "a", "content_base64": "e!=="})},
			{"files": file(change{"path": "a", "content_base64": "eA==eA=="})},
			{"files": file(change{"path": "a", "text": strings.Repeat("x", 1<<20+1)})},
			{"archive_base64": "eA=="},
		},
		"publish_archive": {
			{"archive_base64": ""},
			{"archive_base64": "not base64!"},
			{"archive_base64": "eA"},
			{"archive_base64": b64(make([]byte, 2<<20+1))},
			{"archive_base64": b64(make([]byte, 3<<20))},
			{"files": file(change{"path": "a", "text": "x"})},
		},
		"begin_upload": {
			{"filename": ""},
			{"filename": "a/b"},
			{"filename": "a.txt", "spa": true},
			{"sha256": "abc"},
			{"size": 0},
			{"size": 2<<20 + 1},
		},
	}
	for tool, cases := range specific {
		args := with(valid[tool], "token", token)
		for _, c := range common {
			cases = append(cases, change{c.name: c.value})
		}
		for _, c := range cases {
			call := args
			for k, v := range c {
				call = with(call, k, v)
			}
			r := confirmCall(t, f, tool, call, true, nil, "")
			var body apiErrorBody
			_ = json.Unmarshal([]byte(r.Text), &body)
			if len(r.InputRequests) != 0 || !r.IsError || body.Hint == "" {
				t.Errorf("%s %.200v: prompted or accepted: %.300s", tool, c, r.Raw)
			}
		}
		// The same call without the fault is asked about.
		if r := confirmCall(t, f, tool, args, true, nil, ""); len(r.InputRequests) != 1 {
			t.Fatalf("%s: valid update was not confirmed: %s", tool, r.Raw)
		}
	}
	releaseState(t, f)
}

// The server must hash a password only once a release is really published.
func TestViewerPasswordRuleMatchesPolicy(t *testing.T) {
	f := testAPI(t)
	for _, p := range []string{"1234567", "12345678", strings.Repeat("a", 72), strings.Repeat("a", 73), "abcdefg\t", "abcdefg\u0085", "ääää", "äää"} {
		_, err := makeAccessPolicy(p)
		_, msg := f.a.checkPublishOptions(publishOptions{Password: &p})
		if refused := msg != ""; refused != (err != nil) {
			t.Errorf("%q: validator refused=%v, policy error=%v", p, refused, err)
		}
	}
}

// Idempotency records written by v0.10.2 still replay: the digests below are
// literals produced by that version for exactly these arguments.
func TestReplayRecordsFrom0102(t *testing.T) {
	f := testAPI(t)
	earlier := mcpPublishFile(t, f, fileArgs("index.html", "earlier", nil))
	release, err := json.Marshal(earlier)
	if err != nil {
		t.Fatal(err)
	}
	record := func(key, digest, password string) {
		hash := ""
		if password != "" {
			p, err := makeAccessPolicy(password)
			if err != nil {
				t.Fatal(err)
			}
			hash = `"original_password_hash":"` + p.PasswordHash + `",`
		}
		data := `{"created":"` + time.Now().UTC().Format(time.RFC3339Nano) + `",` + hash + `"digest":"` + digest + `","state":"complete","release":` + string(release) + "}\n"
		if err := os.WriteFile(replayPath(t, f, key), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	record("old-record-files-key", "93cbaa33a7a3078d4cfcaaa3e29dde372f9446d36f9a916adfa43a37c348dfb4", "old-password-1")
	got := mcpPublishFile(t, f, map[string]any{"idempotency_key": "old-record-files-key", "label": "old", "password": "old-password-1",
		"expires_in_days": 5, "spa": true, "files": []map[string]any{{"path": "index.html", "text": "<h1>old</h1>"}, {"path": "a.css", "text": "b{}"}}})
	if got.Token != earlier.Token {
		t.Fatal("publish_files published again", got.Token)
	}
	record("old-record-ticket-key", "bd27c1f95f6a25f162a73f7880b24ae84bf6ae37c803f3495819b6bb5243ff27", "")
	data := []byte("old single file")
	ticket := beginUpload(t, f, map[string]any{"size": len(data), "sha256": sumHex(data), "idempotency_key": "old-record-ticket-key", "filename": "a.txt", "label": "old"})
	w := putTicket(f, ticket, data)
	assertAPIStatus(t, w, 201)
	if !strings.Contains(w.Body.String(), earlier.Token) {
		t.Fatal("ticket upload published again", w.Body)
	}
}
