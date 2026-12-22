package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

// listed is the list_releases response as a client reads it.
type listed struct {
	raw        string
	Releases   []map[string]any `json:"releases"`
	Count      int              `json:"count"`
	Total      int64            `json:"total_bytes"`
	Truncated  bool             `json:"truncated"`
	Expiring   int              `json:"expiring_within_7_days"`
	Incomplete bool             `json:"incomplete"`
}

func listReleases(t *testing.T, f apiFixture) listed {
	t.Helper()
	raw := mcpTool(t, f, "list_releases", map[string]any{}, false)
	l := listed{raw: string(raw)}
	if err := json.Unmarshal(raw, &l); err != nil {
		t.Fatal(err)
	}
	return l
}

func (l listed) tokens() []string {
	var out []string
	for _, r := range l.Releases {
		out = append(out, r["token"].(string))
	}
	sort.Strings(out)
	return out
}

func sorted(v ...string) []string { sort.Strings(v); return v }

func secondAccount(t *testing.T, f apiFixture) apiFixture {
	t.Helper()
	_, key, err := f.tokens.Create("second agent", "teammate", 0)
	if err != nil {
		t.Fatal(err)
	}
	return apiFixture{f.a, key, f.tokens}
}

func replaceFile(t *testing.T, path string, make func() error) {
	t.Helper()
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := make(); err != nil {
		t.Fatal(err)
	}
}

func TestListReleasesBesideADamagedManifest(t *testing.T) {
	write := func(data string) func(string) error {
		return func(p string) error { return os.WriteFile(p, []byte(data), 0600) }
	}
	for _, tc := range []struct {
		name   string
		damage func(path string) error
	}{
		{"truncated", write(`{"token":"`)},
		{"invalid JSON", write("private text")},
		{"wrong token", write(`{"token":"AAAAAAAAAAAAAAAAAAAAAA","bytes":1000}`)},
		{"wrong field type", write(`{"files":"many"}`)},
		{"directory", func(p string) error { return os.Mkdir(p, 0700) }},
		{"symlink", func(p string) error {
			// The target is a valid manifest: only the link is refused.
			return os.Symlink(p+".elsewhere", p)
		}},
		// os.Root alone would follow this one: it stays in the directory.
		{"relative symlink", func(p string) error { return os.Symlink(filepath.Base(p)+".elsewhere", p) }},
		{"missing", func(string) error { return nil }},
		// Opening a FIFO must not block every listing.
		{"FIFO", func(p string) error { return syscall.Mkfifo(p, 0600) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := testAPI(t)
			other := secondAccount(t, f)
			publish := func(f apiFixture, content string, days int) releaseView {
				return publishAPI(t, f, `{"label":"private label","expires_in_days":`+string(rune('0'+days))+`}`, tarFixture{"index.html", 0, content, nil})
			}
			healthy := publish(f, "12345", 3)
			broken := publish(f, "1234567", 3)
			theirs := publish(other, "123", 0)
			if l := listReleases(t, f); l.Incomplete || strings.Contains(l.raw, "incomplete") || l.Count != 2 {
				t.Fatalf("healthy listing: %s", l.raw)
			}
			path := filepath.Join(f.a.s.manifests, broken.Token+".json")
			valid, err := os.ReadFile(path)
			if err != nil || os.WriteFile(path+".elsewhere", valid, 0600) != nil {
				t.Fatal(err)
			}
			replaceFile(t, path, func() error { return tc.damage(path) })

			l := listReleases(t, f)
			if !l.Incomplete || !slices.Equal(l.tokens(), []string{healthy.Token}) || l.Count != 1 || l.Total != 5 || l.Expiring != 1 || l.Truncated {
				t.Fatalf("listing beside the damaged release: %s", l.raw)
			}
			o := listReleases(t, other)
			if !o.Incomplete || !slices.Equal(o.tokens(), []string{theirs.Token}) || o.Count != 1 || o.Total != 3 || o.Expiring != 0 {
				t.Fatalf("other account: %s", o.raw)
			}
			// The marker is all anyone learns about the damaged record.
			for _, raw := range []string{l.raw, o.raw} {
				for _, secret := range []string{broken.Token, f.a.s.root, "manifest", "private text", "teammate"} {
					if strings.Contains(raw, secret) {
						t.Fatalf("listing reveals %q: %s", secret, raw)
					}
				}
			}
			if strings.Contains(o.raw, healthy.Token) || strings.Contains(l.raw, theirs.Token) {
				t.Fatal("another account's release listed")
			}
		})
	}
}

func TestListReleasesShowsUnknownAccess(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(path string) error
	}{
		{"missing", func(string) error { return nil }},
		{"malformed", func(p string) error { return os.WriteFile(p, []byte(`{"protected":false`), 0600) }},
		{"unreadable", func(p string) error {
			return os.WriteFile(p, []byte(`{"protected":false,"updated_at":"2026-01-01T00:00:00Z"}`), 0)
		}},
		{"symlink", func(p string) error { return os.Symlink("/nonexistent", p) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "unreadable" && os.Geteuid() == 0 {
				t.Skip("root reads any file")
			}
			f := testAPI(t)
			public := publishAPI(t, f, `{}`, tarFixture{"index.html", 0, "one", nil})
			protected := publishAPI(t, f, `{"password":"visitor-password"}`, tarFixture{"index.html", 0, "three", nil})
			damaged := publishAPI(t, f, `{"password":"visitor-password"}`, tarFixture{"index.html", 0, "seven77", nil})
			path := filepath.Join(f.a.s.policies, damaged.Token+".json")
			replaceFile(t, path, func() error { return tc.damage(path) })

			l := listReleases(t, f)
			if l.Incomplete || l.Count != 3 || l.Total != 3+5+7 || len(l.Releases) != 3 {
				t.Fatalf("listing: %s", l.raw)
			}
			for _, r := range l.Releases {
				_, hasProtected := r["protected"]
				switch r["token"] {
				case damaged.Token:
					if r["access"] != "unknown" || hasProtected || r["username"] != nil {
						t.Fatalf("unknown access shown as %v", r)
					}
				default:
					if r["access"] != nil || r["protected"] != (r["token"] == protected.Token) {
						t.Fatalf("healthy release %v (public %s)", r, public.Token)
					}
				}
			}
			// release_info refuses the same release and does not call it public.
			var refused apiErrorBody
			if err := json.Unmarshal(mcpTool(t, f, "release_info", map[string]any{"token": damaged.Token}, true), &refused); err != nil ||
				refused.Error != "could not read release policy" || !strings.Contains(refused.Hint, "access") {
				t.Fatalf("release_info: %+v %v", refused, err)
			}
			r := internal(httptest.NewRequest("GET", "/_internal/authorize", nil))
			r.Header.Set("X-Forwarded-Uri", "/"+damaged.Token+"/")
			w := httptest.NewRecorder()
			f.a.ServeHTTP(w, r)
			if w.Code != http.StatusNotFound {
				t.Fatalf("visitor got %d", w.Code)
			}
			// A new password writes a new policy, but never through a link.
			mcpTool(t, f, "set_password", map[string]any{"token": damaged.Token, "password": "new-visitor-password"}, tc.name == "symlink")
			if l = listReleases(t, f); strings.Contains(l.raw, "unknown") != (tc.name == "symlink") {
				t.Fatalf("after set_password: %s", l.raw)
			}
			replaceFile(t, path, func() error { return tc.damage(path) })
			// The one action the dashboard offers works.
			mcpTool(t, f, "delete_release", map[string]any{"token": damaged.Token}, false)
			if l = listReleases(t, f); l.Count != 2 || strings.Contains(l.raw, "unknown") {
				t.Fatalf("after delete: %s", l.raw)
			}
		})
	}
}

func TestListReleasesReportsDamageOnce(t *testing.T) {
	f := testAPI(t)
	broken := publishAPI(t, f, `{}`, tarFixture{"index.html", 0, "a", nil})
	noPolicy := publishAPI(t, f, `{}`, tarFixture{"index.html", 0, "b", nil})
	if err := os.WriteFile(filepath.Join(f.a.s.manifests, broken.Token+".json"), []byte("private text"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.a.s.policies, noPolicy.Token+".json")); err != nil {
		t.Fatal(err)
	}
	damage := func() map[string]string {
		out := map[string]string{}
		for _, line := range auditLines(t, func() { listReleases(t, f) }) {
			if problem, ok := line["error"].(string); ok {
				if line["operation"] != "list" || line["status"] != float64(500) || line["agent"] != "" || out[line["release"].(string)] != "" {
					t.Fatalf("line %v", line)
				}
				out[line["release"].(string)] = problem
			}
		}
		return out
	}
	got := damage()
	if len(got) != 2 || got[broken.Token] != "unreadable manifest" || got[noPolicy.Token] != "unreadable access policy" {
		t.Fatalf("first listing logged %v", got)
	}
	if got = damage(); len(got) != 0 {
		t.Fatalf("second listing logged again: %v", got)
	}
}

func TestListReleasesStillFailsWithoutThePublicDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root lists any directory")
	}
	f := testAPI(t)
	if err := os.Chmod(f.a.s.public, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(f.a.s.public, 0755)
	w := f.do("GET", "/_api/v1/releases", nil, "", "")
	assertAPIStatus(t, w, 500)
	if !strings.Contains(w.Body.String(), "could not list releases") {
		t.Fatal(w.Body)
	}
}

// The listing has its own response type: neither the marker nor the access
// state can reach an idempotency record, its format or its digest.
func TestListingFieldsStayOutOfIdempotencyRecords(t *testing.T) {
	f := testAPI(t)
	damaged := publishAPI(t, f, `{}`, tarFixture{"index.html", 0, "a", nil})
	body, content := uploadBody(t, []byte(`{}`), fixtureTar(t, tarFixture{"index.html", 0, "b", nil}))
	const key = "listing-replay-key-0001"
	first := f.do("POST", "/_api/v1/releases", body, content, key)
	assertAPIStatus(t, first, 201)
	records := func() map[string]string {
		out := map[string]string{}
		paths, _ := filepath.Glob(filepath.Join(f.a.state, "*"))
		for _, p := range paths {
			data, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			out[p] = string(data)
		}
		return out
	}
	before := records()
	var fresh releaseView
	if err := json.Unmarshal(first.Body.Bytes(), &fresh); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{damaged.Token, fresh.Token} {
		if err := os.Remove(filepath.Join(f.a.s.policies, token+".json")); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(filepath.Join(f.a.s.manifests, damaged.Token+".json")); err != nil {
		t.Fatal(err)
	}
	if l := listReleases(t, f); !l.Incomplete || !strings.Contains(l.raw, `"access":"unknown"`) {
		t.Fatalf("listing: %s", l.raw)
	}
	after := records()
	if len(before) == 0 || len(after) != len(before) {
		t.Fatalf("records: %d then %d", len(before), len(after))
	}
	for p, data := range before {
		if after[p] != data || strings.Contains(data, `"incomplete"`) || strings.Contains(data, `"access"`) {
			t.Fatalf("record changed or holds listing fields: %s", after[p])
		}
	}
	// What a record can hold has no such field either.
	full, err := json.Marshal(apiReplay{Created: time.Now(), Release: releaseView{manifest: manifest{Owner: "x"}}})
	if err != nil || bytes.Contains(full, []byte(`"incomplete"`)) || bytes.Contains(full, []byte(`"access"`)) || !bytes.Contains(full, []byte(`"protected":false`)) {
		t.Fatalf("record format: %s %v", full, err)
	}
}

func TestTextsExplainAnIncompleteList(t *testing.T) {
	for _, msg := range []string{
		"release not found", "request cancelled or timed out", "original release is no longer active",
		"the earlier result of this publish is not available; this retry changed nothing",
		"the agent key was revoked or expired before publishing; this call published nothing",
		"previous publish outcome is ambiguous; list your uploads before retrying",
		"previous publish outcome is ambiguous; list your uploads",
		"publish failed; list your uploads before retrying with a new key",
		"publish outcome is ambiguous; list your uploads before retrying",
	} {
		if !strings.Contains(errorHints[msg], `"incomplete": true`) {
			t.Errorf("hint of %q: %s", msg, errorHints[msg])
		}
	}
	f := testAPI(t)
	var tools struct {
		Result struct {
			Tools []struct{ Name, Description string } `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(mcpPost(t, f, "tools/list", map[string]any{}).Body.Bytes(), &tools); err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Result.Tools {
		if tool.Name == "list_releases" && (!strings.Contains(tool.Description, `"incomplete": true`) || !strings.Contains(tool.Description, `"access": "unknown"`)) {
			t.Error("list_releases description:", tool.Description)
		}
	}
	init := mcpPost(t, f, "initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "t", "version": "1"}})
	var server struct {
		Result struct{ Instructions string } `json:"result"`
	}
	if err := json.Unmarshal(init.Body.Bytes(), &server); err != nil || !strings.Contains(server.Result.Instructions, "incomplete list") {
		t.Error("instructions:", server.Result.Instructions, err)
	}
	// Claude Code cuts server instructions at 2 KB.
	if len(server.Result.Instructions) > 2048 {
		t.Error("instructions are", len(server.Result.Instructions), "bytes")
	}
	for _, path := range []string{"skills/publish-release/SKILL.md", "ui/upload.html"} {
		if data, err := os.ReadFile(path); err != nil || !strings.Contains(string(data), "incomplete") {
			t.Error(path, "does not mention an incomplete list", err)
		}
	}
}
