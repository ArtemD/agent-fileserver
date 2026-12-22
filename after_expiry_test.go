package main

// Tests for after_expiry (issue #112): expiry ends the link, and files are
// deleted only when someone chose that.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// scheduleDelete sets an expiry with the choice to delete the files then.
func scheduleDelete(t *testing.T, f apiFixture, token string, at time.Time) {
	t.Helper()
	choice := afterExpiryDelete
	if _, err := f.a.s.setExpiryConfirmed(token, &at, &choice, nil); err != nil {
		t.Fatal(err)
	}
}

func manifestFile(f apiFixture, token string) string {
	return filepath.Join(f.a.s.manifests, token+".json")
}

func readText(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// storedChoice is the after_expiry text of the manifest, "" when absent.
func storedChoice(t *testing.T, f apiFixture, token string) string {
	t.Helper()
	var m struct {
		AfterExpiry string `json:"after_expiry"`
		Expired     *bool  `json:"expired"`
	}
	if err := json.Unmarshal([]byte(readText(t, manifestFile(f, token))), &m); err != nil {
		t.Fatal(err)
	}
	if m.Expired != nil {
		t.Fatal("expired was stored")
	}
	return m.AfterExpiry
}

// defaultAPI is a server with a 30 day expiry and the given after_expiry.
func defaultAPI(t *testing.T, after string) apiFixture {
	t.Helper()
	return lifecycleAPI(t, func(c *apiConfig) { c.DefaultExpiryDays, c.DefaultAfterExpiry = 30, after })
}

func publishText(t *testing.T, f apiFixture, extra map[string]any) releaseView {
	t.Helper()
	v, _ := mcpView(t, f, "publish_files", fileArgs("a.txt", "kept bytes", extra))
	return v
}

func TestAfterExpirySweepDeletesOnlyOnChoice(t *testing.T) {
	f := defaultAPI(t, "")
	past := time.Now().Add(-time.Minute)
	kept, deleted := publishText(t, f, nil), publishText(t, f, map[string]any{"after_expiry": "delete"})
	for _, token := range []string{kept.Token, deleted.Token} {
		if _, err := f.a.s.setExpiry(token, &past); err != nil {
			t.Fatal(err)
		}
	}
	// Anything but the exact value keeps, also a value that cannot be decoded.
	others := []string{kept.Token}
	for _, value := range []string{`"keep"`, `""`, `"Delete"`, `"DELETE"`, `"delete "`, `"purge"`, `null`, `true`, `{"after":"delete"}`} {
		v := publishText(t, f, nil)
		expire(t, f, v.Token)
		text := strings.Replace(readText(t, manifestFile(f, v.Token)), `{`, `{"after_expiry":`+value+`,`, 1)
		if err := os.WriteFile(manifestFile(f, v.Token), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		others = append(others, v.Token)
	}
	for i := 0; i < 2; i++ {
		n, err := f.a.sweepExpired(time.Now().Add(100 * 365 * 24 * time.Hour))
		if err != nil || n != 1-i {
			t.Fatalf("sweep %d deleted %d: %v", i, n, err)
		}
	}
	if releaseExists(t, f, deleted.Token) {
		t.Fatal("a release set to delete survived")
	}
	for _, token := range others {
		if _, err := os.Lstat(filepath.Join(f.a.s.public, token)); err != nil {
			t.Fatal("a kept release was deleted:", err)
		}
	}
	if visit(f, kept.Token) != 404 {
		t.Fatal("a kept expired release is still served")
	}
}

// The choice can change after the sweeper listed the release and before it
// deletes it: the check under the delete lock decides.
func TestAfterExpiryChoiceChangesBeforeDelete(t *testing.T) {
	f := defaultAPI(t, "delete")
	v := publishText(t, f, nil)
	past := time.Now().Add(-time.Minute)
	scheduleDelete(t, f, v.Token, past)
	now := time.Now()
	listed, _, err := f.a.s.expiredReleases(now)
	if err != nil || len(listed) != 1 || listed[0] != v.Token {
		t.Fatal(listed, err)
	}
	keep := afterExpiryKeep // the date stays past: only the choice changes
	if _, err = f.a.s.setExpiryConfirmed(v.Token, &past, &keep, nil); err != nil {
		t.Fatal(err)
	}
	if deleted, err := f.a.s.deleteExpired(v.Token, now); err != nil || deleted {
		t.Fatal("deleted a release that is now to be kept:", deleted, err)
	}
	if !releaseExists(t, f, v.Token) {
		t.Fatal("release is gone")
	}
}

func TestAfterExpiryDefaultAndChoices(t *testing.T) {
	f := defaultAPI(t, "")
	old := publishText(t, f, nil)
	if old.AfterExpiry != "keep" || storedChoice(t, f, old.Token) != "" {
		t.Fatalf("default: %+v", old)
	}
	// A changed server default affects new releases only.
	cfg := f.a.cfg
	cfg.DefaultAfterExpiry = "delete"
	a, err := newAPIServer(f.a.s, f.tokens, cfg)
	if err != nil {
		t.Fatal(err)
	}
	f.a = a
	info, _ := mcpView(t, f, "release_info", map[string]any{"token": old.Token})
	if info.AfterExpiry != "keep" {
		t.Fatal("an old release changed with the default")
	}
	for _, tool := range retryTools {
		for _, c := range []struct{ given, want string }{{"", "delete"}, {"keep", "keep"}, {"delete", "delete"}} {
			page := tool + c.given
			args := map[string]any{"idempotency_key": requestID()}
			switch tool {
			case "publish_files":
				args["files"] = []map[string]any{{"path": "index.html", "text": page}}
			case "publish_archive":
				args["archive_base64"] = base64.StdEncoding.EncodeToString(fixtureTar(t, tarFixture{"index.html", 0, page, nil}))
			case "begin_upload":
				args["filename"], args["size"], args["sha256"] = "index.html", len(page), sumHex([]byte(page))
			}
			if c.given != "" {
				args["after_expiry"] = c.given
			}
			var v releaseView
			if tool == "begin_upload" {
				w := putTicket(f, beginUpload(t, f, args), []byte(page))
				assertAPIStatus(t, w, 201)
				if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
					t.Fatal(err)
				}
			} else {
				v, _ = mcpView(t, f, tool, args)
			}
			if v.AfterExpiry != c.want || storedChoice(t, f, v.Token) != storedAfterExpiry(c.want) {
				t.Errorf("%s %q: %q stored %q", tool, c.given, v.AfterExpiry, storedChoice(t, f, v.Token))
			}
		}
	}
	// An update and set_expiry keep the release's own choice unless given one.
	for _, c := range []struct{ start, given, want string }{
		{"keep", "", "keep"}, {"delete", "", "delete"}, {"keep", "delete", "delete"}, {"delete", "keep", "keep"},
	} {
		for _, tool := range []string{"publish_files", "set_expiry"} {
			v := publishText(t, f, map[string]any{"after_expiry": c.start})
			args := map[string]any{"token": v.Token, "expires_in_days": 7}
			if tool == "publish_files" {
				args = fileArgs("a.txt", "new", map[string]any{"token": v.Token})
			}
			if c.given != "" {
				args["after_expiry"] = c.given
			}
			got, _ := mcpView(t, f, tool, args)
			if got.AfterExpiry != c.want || storedChoice(t, f, v.Token) != storedAfterExpiry(c.want) {
				t.Errorf("%s of %s with %q: %q", tool, c.start, c.given, got.AfterExpiry)
			}
		}
	}
}

// A kept release comes back with the same URL, content and password.
func TestAfterExpiryRestore(t *testing.T) {
	f := defaultAPI(t, "")
	v := publishText(t, f, map[string]any{"password": "visitor-password"})
	expire(t, f, v.Token)
	if n, err := f.a.sweepExpired(time.Now()); n != 0 || err != nil {
		t.Fatal(n, err)
	}
	if w := authorizeStatus(f, v.Token); w.Code != 404 {
		t.Fatal("expired link answers", w.Code)
	}
	info, raw := mcpView(t, f, "release_info", map[string]any{"token": v.Token})
	if !info.Expired || info.AfterExpiry != "keep" || !strings.Contains(raw, `"expired":true`) {
		t.Fatal(raw)
	}
	got, raw := mcpView(t, f, "set_expiry", map[string]any{"token": v.Token, "expires_in_days": 30, "after_expiry": "keep"})
	if got.Expired || strings.Contains(raw, `"expired"`) || got.URL != v.URL || !got.Protected {
		t.Fatal(raw)
	}
	if w := authorizeStatus(f, v.Token); w.Code != 401 {
		t.Fatal("restored link without password answers", w.Code)
	}
	r := httptest.NewRequest("GET", "/_internal/authorize", nil)
	r.Header.Set("X-Forwarded-Uri", "/"+v.Token+"/a.txt")
	r.Header.Set("X-Fserver-Client-IP", "192.0.2.77")
	r.SetBasicAuth("viewer", "visitor-password")
	w := httptest.NewRecorder()
	f.a.ServeHTTP(w, r)
	if w.Code != 204 {
		t.Fatal("restored link with password answers", w.Code)
	}
	if got := readText(t, filepath.Join(currentContentDir(t, f.a.s, v.Token), "a.txt")); got != "kept bytes" {
		t.Fatal(got)
	}
}

// Reviving an expired release needs a readable access policy, checked before
// the date changes.
func TestSetExpiryOfExpiredReleaseNeedsReadablePolicy(t *testing.T) {
	for name, damage := range map[string]func(string) error{
		"damaged": func(p string) error { return os.WriteFile(p, []byte("{"), 0600) },
		"missing": os.Remove,
	} {
		f := defaultAPI(t, "")
		v := publishText(t, f, nil)
		expire(t, f, v.Token)
		if err := damage(filepath.Join(f.a.s.policies, v.Token+".json")); err != nil {
			t.Fatal(err)
		}
		before := readText(t, manifestFile(f, v.Token))
		for _, days := range []int{0, 30} {
			e := mcpRefused(t, f, "set_expiry", map[string]any{"token": v.Token, "expires_in_days": days, "after_expiry": "keep"})
			if e.Error != "could not read release policy" || e.Hint == "" {
				t.Fatal(name, e)
			}
		}
		later := time.Now().Add(time.Hour)
		if _, err := f.a.s.setExpiry(v.Token, &later); !errors.Is(err, errPolicyUnreadable) {
			t.Fatal(name, err)
		}
		if after := readText(t, manifestFile(f, v.Token)); after != before {
			t.Fatalf("%s: manifest changed: %s", name, after)
		}
	}
}

func TestAfterExpiryViews(t *testing.T) {
	f := defaultAPI(t, "")
	args := fileArgs("a.txt", "a", map[string]any{"after_expiry": "delete"})
	v, raw := mcpView(t, f, "publish_files", args)
	check := func(what, raw, after string, expired bool) {
		t.Helper()
		raw = strings.ReplaceAll(raw, `\"`, `"`)
		if strings.Count(raw, `"after_expiry":"`+after+`"`) != 1 || strings.Contains(raw, `"expired":true`) != expired ||
			strings.Contains(raw, `"expired":false`) {
			t.Errorf("%s: %s", what, raw)
		}
	}
	check("publish", raw, "delete", false)
	_, replay := mcpView(t, f, "publish_files", args)
	check("retry", replay, "delete", false)
	for _, expired := range []bool{false, true} {
		if expired {
			expire(t, f, v.Token)
			_, replay = mcpView(t, f, "publish_files", args)
			check("retry after expiry", replay, "delete", true)
		}
		token := map[string]any{"token": v.Token}
		check("release_info", string(mcpTool(t, f, "release_info", token, false)), "delete", expired)
		check("list_releases", listReleases(t, f).raw, "delete", expired)
		check("set_password", string(mcpTool(t, f, "set_password", map[string]any{"token": v.Token, "password": "visitor-password"}, false)), "delete", expired)
		check("reset_password", string(mcpTool(t, f, "reset_password", token, false)), "delete", expired)
		check("remove_password", string(mcpTool(t, f, "remove_password", token, false)), "delete", expired)
	}
	// Unknown access is listed with the same fields.
	if err := os.WriteFile(filepath.Join(f.a.s.policies, v.Token+".json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	check("unknown access", listReleases(t, f).raw, "delete", true)
}

// The record types of v0.13, which refuses a record with a field it does not
// know.
type oldReplayRecord struct {
	Created      time.Time `json:"created"`
	PasswordHash string    `json:"original_password_hash,omitempty"`
	Digest       string    `json:"digest"`
	State        string    `json:"state"`
	Release      struct {
		Token            string     `json:"token"`
		URL              string     `json:"url"`
		Label            string     `json:"label"`
		CreatedAt        time.Time  `json:"created_at"`
		SourceBasename   string     `json:"source_basename"`
		Files            int64      `json:"files"`
		Bytes            int64      `json:"bytes"`
		SPA              bool       `json:"spa"`
		OriginalFilename string     `json:"original_filename,omitempty"`
		UpdatedAt        *time.Time `json:"updated_at,omitempty"`
		ExpiresAt        *time.Time `json:"expires_at"`
		Owner            string     `json:"owner,omitempty"`
		Revision         string     `json:"revision,omitempty"`
		Protected        bool       `json:"protected"`
		Username         string     `json:"username,omitempty"`
		Notice           string     `json:"notice,omitempty"`
	} `json:"release"`
}

func TestAfterExpiryReplayRecords(t *testing.T) {
	f := defaultAPI(t, "delete")
	for _, choice := range []string{"", "keep", "delete"} {
		key := requestID()
		extra := map[string]any{"idempotency_key": key}
		if choice != "" {
			extra["after_expiry"] = choice
		}
		args := fileArgs("a.txt", "a", extra)
		first, _ := mcpView(t, f, "publish_files", args)
		d := json.NewDecoder(strings.NewReader(readText(t, replayPath(t, f, key))))
		d.DisallowUnknownFields()
		var old oldReplayRecord
		if err := d.Decode(&old); err != nil || old.State != "complete" {
			t.Fatalf("%q: an older version cannot read the record: %v", choice, err)
		}
		again, _ := mcpView(t, f, "publish_files", args)
		if again.Token != first.Token || again.AfterExpiry != first.AfterExpiry {
			t.Fatalf("retry: %+v", again)
		}
		// Explicit keep, explicit delete and no choice are different requests.
		for _, other := range []string{"keep", "delete"} {
			if other != choice {
				e := mcpRefused(t, f, "publish_files", with(args, "after_expiry", other))
				if e.Error != "idempotency key was used with a different body" {
					t.Fatal(choice, other, e)
				}
			}
		}
	}
}

// The digest of a request without the field is what older versions recorded.
func TestAfterExpiryDigestUnchanged(t *testing.T) {
	got, err := json.Marshal(uploadMetadata{Label: "old"})
	if err != nil || string(got) != `{"label":"old","spa":false}` {
		t.Fatal(string(got), err)
	}
}

func TestAfterExpiryInvalidValues(t *testing.T) {
	f := defaultAPI(t, "")
	v := publishText(t, f, nil)
	before := readText(t, manifestFile(f, v.Token))
	const msg = "after_expiry must be keep or delete"
	for _, value := range []string{"", "Delete", "purge"} {
		for tool, args := range map[string]map[string]any{
			"publish_files":        fileArgs("a.txt", "a", nil),
			"publish_archive":      {"idempotency_key": requestID(), "archive_base64": "aGk="},
			"begin_upload":         {"idempotency_key": requestID(), "size": 1, "sha256": sumHex([]byte("a"))},
			"set_expiry":           {"token": v.Token, "expires_in_days": 1},
			"upload_from_computer": {},
		} {
			if e := mcpRefused(t, f, tool, with(args, "after_expiry", value)); e.Error != msg || e.Hint == "" {
				t.Errorf("%s %q: %+v", tool, value, e)
			}
		}
		if value != "" {
			wantAPIError(t, postRelease(t, f, string(mustJSON(t, map[string]any{"after_expiry": value})), tarFixture{"a.txt", 0, "a", nil}), 400, msg)
		}
	}
	for _, value := range []any{nil, 1, true} {
		args := map[string]any{"token": v.Token, "expires_in_days": 1, "after_expiry": value}
		if e := mcpRefused(t, f, "set_expiry", args); e.Error != "invalid set_expiry arguments" {
			t.Errorf("%v: %+v", value, e)
		}
	}
	if readText(t, manifestFile(f, v.Token)) != before || len(f.a.tickets) != 0 || len(listReleases(t, f).Releases) != 1 {
		t.Fatal("a refused call changed something")
	}
}

func TestAfterExpiryUploadPanel(t *testing.T) {
	for _, def := range []string{"keep", "delete"} {
		f := defaultAPI(t, def)
		check := func(args map[string]any, want string) {
			t.Helper()
			out := uiUploadFrom(t, f, args)
			if out["after_expiry"] != want || out["default_after_expiry"] != def {
				t.Errorf("default %s, %v: %v", def, args, out)
			}
		}
		check(map[string]any{}, def)
		check(map[string]any{"after_expiry": "keep"}, "keep")
		check(map[string]any{"after_expiry": "delete"}, "delete")
		// An update shows the choice the release already has.
		for _, current := range []string{"keep", "delete"} {
			v := publishText(t, f, map[string]any{"after_expiry": current})
			check(map[string]any{"token": v.Token}, current)
			check(map[string]any{"token": v.Token, "after_expiry": "keep"}, "keep")
		}
	}
}

func TestAfterExpiryListTotals(t *testing.T) {
	f := defaultAPI(t, "")
	soon := publishText(t, f, map[string]any{"expires_in_days": 3})
	gone := publishText(t, f, nil)
	expire(t, f, gone.Token)
	var l struct {
		Count    int   `json:"count"`
		Total    int64 `json:"total_bytes"`
		Expiring int   `json:"expiring_within_7_days"`
		Expired  int   `json:"expired_count"`
		Bytes    int64 `json:"expired_bytes"`
	}
	if err := json.Unmarshal(mcpTool(t, f, "list_releases", map[string]any{}, false), &l); err != nil {
		t.Fatal(err)
	}
	if l.Count != 2 || l.Total != soon.Bytes+gone.Bytes || l.Expiring != 1 || l.Expired != 1 || l.Bytes != gone.Bytes {
		t.Fatalf("%+v", l)
	}
}

func TestAfterExpiryNotices(t *testing.T) {
	now := time.Now()
	future, past := now.Add(48*time.Hour), now.Add(-time.Hour)
	for _, c := range []struct {
		m    manifest
		want string
	}{
		{manifest{}, "does not expire"},
		{manifest{AfterExpiry: "delete"}, "deleted on that date"},
		{manifest{ExpiresAt: &future}, "kept on the server, not deleted"},
		{manifest{ExpiresAt: &future, AfterExpiry: "delete"}, "will be deleted automatically"},
		{manifest{ExpiresAt: &past}, "stopped working"},
		{manifest{ExpiresAt: &past, AfterExpiry: "delete"}, "about to be deleted"},
	} {
		if got := expiryNotice(c.m, now); !strings.Contains(got, c.want) || !strings.Contains(got, "set_expiry") {
			t.Errorf("%+v: %s", c.m, got)
		}
	}
}

// Choosing deletion through set_expiry is confirmed like a deletion, whatever
// the current choice; keep and no choice are not.
func TestConfirmSetExpiryDelete(t *testing.T) {
	f := defaultAPI(t, "")
	v := publishText(t, f, nil)
	args := map[string]any{"token": v.Token, "expires_in_days": 5, "after_expiry": "delete"}
	unchangedSince := func(before string, r confirmReply) {
		t.Helper()
		if readText(t, manifestFile(f, v.Token)) != before {
			t.Fatalf("changed without consent: %s", r.Raw)
		}
	}
	before := readText(t, manifestFile(f, v.Token))
	first := confirmCall(t, f, "set_expiry", args, true, nil, "")
	asked(t, first, v, "5 days from now")
	unchangedSince(before, first)
	for _, answer := range []map[string]any{{"action": "decline"}, accepted(false)} {
		r := confirmCall(t, f, "set_expiry", args, true, answer, first.RequestState)
		if !r.IsError || !strings.Contains(r.Text, `"error":"cancelled: the user did not confirm"`) {
			t.Fatal(r.Raw)
		}
		unchangedSince(before, r)
	}
	// The answer is bound to the days.
	r := confirmCall(t, f, "set_expiry", with(args, "expires_in_days", 6), true, accepted(true), first.RequestState)
	asked(t, r, v, "6 days from now")
	unchangedSince(before, r)
	// And to the release as it was shown.
	mcpTool(t, f, "set_password", map[string]any{"token": v.Token, "password": "visitor-password"}, false)
	r = confirmCall(t, f, "set_expiry", args, true, accepted(true), first.RequestState)
	asked(t, r, v, "5 days from now")
	unchangedSince(before, r)
	done := confirmCall(t, f, "set_expiry", args, true, accepted(true), r.RequestState)
	if done.IsError || !strings.Contains(done.Text, `"after_expiry":"delete"`) || storedChoice(t, f, v.Token) != "delete" {
		t.Fatal(done.Raw)
	}
	// Asked again although the choice is delete already.
	asked(t, confirmCall(t, f, "set_expiry", args, true, nil, ""), v, "5 days from now")
	// No choice is not asked about, and keeps delete.
	plain := confirmCall(t, f, "set_expiry", map[string]any{"token": v.Token, "expires_in_days": 9}, true, nil, "")
	if plain.ResultType != "complete" || plain.IsError || storedChoice(t, f, v.Token) != "delete" {
		t.Fatal(plain.Raw)
	}
	// Restore in the panels sends keep: never asked, and it clears delete.
	for _, at := range []time.Duration{time.Hour, -time.Minute} {
		scheduleDelete(t, f, v.Token, time.Now().Add(at))
		keep := confirmCall(t, f, "set_expiry", map[string]any{"token": v.Token, "expires_in_days": 30, "after_expiry": "keep"}, true, nil, "")
		if keep.ResultType != "complete" || keep.IsError || len(keep.InputRequests) != 0 || storedChoice(t, f, v.Token) != "" {
			t.Fatal(keep.Raw)
		}
	}
	// Never expiring, and an expired release that would work again.
	asked(t, confirmCall(t, f, "set_expiry", with(args, "expires_in_days", 0), true, nil, ""), v, "if an expiry date is set later")
	expire(t, f, v.Token)
	asked(t, confirmCall(t, f, "set_expiry", args, true, nil, ""), v, "works again until then")
	forever := confirmCall(t, f, "set_expiry", with(args, "expires_in_days", 0), true, nil, "")
	asked(t, forever, v, "works again, with no end date")
	// Refusals come without a question.
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{with(args, "expires_in_days", 3651), "expires_in_days must be an integer from 0 to 3650"},
		{with(args, "token", strings.Repeat("a", 22)), "release not found"},
	} {
		r := confirmCall(t, f, "set_expiry", c.args, true, nil, "")
		if !r.IsError || len(r.InputRequests) != 0 || !strings.Contains(r.Text, c.want) {
			t.Fatal(r.Raw)
		}
	}
	// A client that cannot ask keeps the earlier behaviour.
	silent := confirmCall(t, f, "set_expiry", args, false, nil, "")
	if silent.IsError || storedChoice(t, f, v.Token) != "delete" {
		t.Fatal(silent.Raw)
	}
}

// A restore is only reported once the new manifest name is durable.
func TestSetExpirySyncsManifestDirectory(t *testing.T) {
	f := defaultAPI(t, "delete")
	v := publishText(t, f, nil)
	past := time.Now().Add(-time.Minute)
	scheduleDelete(t, f, v.Token, past)
	synced, fail := 0, true
	f.a.s.syncDir = func(p string) error {
		if p != f.a.s.manifests {
			return syncDir(p)
		}
		synced++
		// The rename has happened by now.
		if storedChoice(t, f, v.Token) != "" {
			t.Error("synced before the new manifest was in place")
		}
		if fail {
			return errors.New("disk failure")
		}
		return syncDir(p)
	}
	args := map[string]any{"token": v.Token, "expires_in_days": 30, "after_expiry": "keep"}
	if e := mcpRefused(t, f, "set_expiry", args); e.Error != "could not update release expiry" ||
		!strings.Contains(e.Hint, "may already apply") || !strings.Contains(e.Hint, "release_info") || !strings.Contains(e.Hint, "expires_at and after_expiry") {
		t.Fatal(e)
	}
	fail = false
	mcpTool(t, f, "set_expiry", args, false)
	if synced != 2 {
		t.Fatal("manifest directory synced", synced)
	}
}

// An update that takes a release off its deletion date is not reported as done
// while a power loss could bring that date back. Its old and new bytes stay.
func TestUpdateRescueNeedsDurableManifest(t *testing.T) {
	f := defaultAPI(t, "delete")
	v := publishText(t, f, nil)
	scheduleDelete(t, f, v.Token, time.Now().Add(-time.Minute))
	live := publishText(t, f, nil)
	scheduleDelete(t, f, live.Token, time.Now().Add(48*time.Hour))
	broken := true
	f.a.s.syncDir = func(p string) error {
		if broken && p == f.a.s.manifests {
			return errors.New("disk failure")
		}
		return syncDir(p)
	}
	// Naming the same choice again changes no schedule.
	mcpView(t, f, "publish_files", fileArgs("a.txt", "same", map[string]any{"token": live.Token, "after_expiry": "delete"}))
	rescue := map[string]any{"token": v.Token, "expires_in_days": 30, "after_expiry": "keep"}
	if e := mcpRefused(t, f, "publish_files", fileArgs("a.txt", "new", rescue)); !strings.HasPrefix(e.Error, "publish failed; list your uploads") {
		t.Fatal(e)
	}
	m, err := f.a.s.info(v.Token)
	if err != nil || m.expired(time.Now()) || m.afterExpiry() != "keep" {
		t.Fatal(m, err)
	}
	if n := len(entries(t, filepath.Join(f.a.s.public, v.Token, ".revisions"))); n != 1 {
		t.Fatal("revisions", n)
	}
	// The rescue is still not durable, so a plain update may not report success
	// either, until the disk works again.
	plain := map[string]any{"token": v.Token}
	if e := mcpRefused(t, f, "publish_files", fileArgs("a.txt", "newer", plain)); !strings.HasPrefix(e.Error, "publish failed; list your uploads") {
		t.Fatal(e)
	}
	broken = false
	mcpView(t, f, "publish_files", fileArgs("a.txt", "newest", plain))
	broken = true
	mcpView(t, f, "publish_files", fileArgs("a.txt", "ordinary", plain))
}

// The same holds for an update that reopens a kept link: a power loss could
// close it again. Its content is not at risk.
func TestUpdateRevivalNeedsDurableManifest(t *testing.T) {
	f := defaultAPI(t, "")
	v := publishText(t, f, nil)
	expire(t, f, v.Token)
	broken := true
	f.a.s.syncDir = func(p string) error {
		if broken && p == f.a.s.manifests {
			return errors.New("disk failure")
		}
		return syncDir(p)
	}
	args := map[string]any{"token": v.Token, "expires_in_days": 30}
	if e := mcpRefused(t, f, "publish_files", fileArgs("a.txt", "new", args)); !strings.HasPrefix(e.Error, "publish failed; list your uploads") {
		t.Fatal(e)
	}
	broken = false
	if got, raw := mcpView(t, f, "publish_files", fileArgs("a.txt", "newer", args)); got.Expired || got.Token != v.Token {
		t.Fatal(raw)
	}
}

// An update may not reopen a link whose access is unknown, and says so before
// it records an attempt. A new password makes the access known again.
func TestUpdateOfExpiredReleaseNeedsReadablePolicy(t *testing.T) {
	for name, damage := range map[string]func(string) error{
		"damaged": func(p string) error { return os.WriteFile(p, []byte("{"), 0600) },
		"missing": os.Remove,
	} {
		f := defaultAPI(t, "")
		v := publishText(t, f, nil)
		expire(t, f, v.Token)
		if err := damage(filepath.Join(f.a.s.policies, v.Token+".json")); err != nil {
			t.Fatal(err)
		}
		before := readText(t, manifestFile(f, v.Token))
		args := fileArgs("a.txt", "new", map[string]any{"token": v.Token, "expires_in_days": 30, "idempotency_key": "revive-" + name + "-0001"})
		// Twice: the key stays usable because nothing was recorded.
		for range 2 {
			if e := mcpRefused(t, f, "publish_files", args); e.Error != "could not read release policy" || e.Hint == "" {
				t.Fatal(name, e)
			}
		}
		if after := readText(t, manifestFile(f, v.Token)); after != before {
			t.Fatalf("%s: manifest changed: %s", name, after)
		}
		args["password"] = "visitor-password"
		if got, raw := mcpView(t, f, "publish_files", args); got.Expired || !got.Protected {
			t.Fatal(name, raw)
		}
	}
}

// Changes of different releases share the durability flag; run with -race.
func TestSetExpiryConcurrently(t *testing.T) {
	f := defaultAPI(t, "")
	at := time.Now().Add(time.Hour)
	var wg sync.WaitGroup
	for range 4 {
		v := publishText(t, f, nil)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 5 {
				if _, err := f.a.s.setExpiry(v.Token, &at); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
}

// An approval given for a live link does not reopen it once it has expired.
func TestConfirmationEndsWhenTheReleaseExpires(t *testing.T) {
	f := defaultAPI(t, "")
	v := publishText(t, f, nil)
	// A slow machine may not see the release before it expired: try again with
	// a longer window.
	for window := 300 * time.Millisecond; ; window *= 2 {
		soon := time.Now().Add(window)
		if _, err := f.a.s.setExpiry(v.Token, &soon); err != nil {
			t.Fatal(err)
		}
		m, snapshot, failure := f.a.s.confirmationTarget(v.Token, defaultAccount)
		if failure != "" {
			t.Fatal(failure)
		}
		if m.expired(time.Now()) || !time.Now().Before(soon) {
			if window >= 2*time.Second {
				t.Fatal("never saw the release before it expired")
			}
			continue
		}
		time.Sleep(time.Until(soon) + 10*time.Millisecond)
		later := time.Now().Add(time.Hour)
		if _, err := f.a.s.setExpiryConfirmed(v.Token, &later, nil, &snapshot); !errors.Is(err, errConfirmationChanged) {
			t.Fatal(err)
		}
		return
	}
}

// The approved release state is checked again under the store lock.
func TestSetExpiryRefusesChangedRelease(t *testing.T) {
	f := defaultAPI(t, "")
	v := publishText(t, f, nil)
	_, snapshot, failure := f.a.s.confirmationTarget(v.Token, defaultAccount)
	if failure != "" {
		t.Fatal(failure)
	}
	mcpTool(t, f, "set_password", map[string]any{"token": v.Token, "password": "visitor-password"}, false)
	before := readText(t, manifestFile(f, v.Token))
	r := httptest.NewRequest("PUT", "/_api/v1/releases/"+v.Token+"/expiry", strings.NewReader(`{"expires_in_days":1,"after_expiry":"delete"}`))
	ctx := context.WithValue(r.Context(), internalCallKey{}, true)
	r = r.WithContext(context.WithValue(ctx, releaseConfirmationKey{}, &snapshot))
	r.Header.Set("Authorization", "Bearer "+f.key)
	w := httptest.NewRecorder()
	f.a.ServeHTTP(w, r)
	wantAPIError(t, w, 409, "release changed since confirmation")
	if readText(t, manifestFile(f, v.Token)) != before {
		t.Fatal("a stale approval changed the release")
	}
}

func TestEnvAfterExpiry(t *testing.T) {
	const name = "FSERVER_AFTER_EXPIRY"
	for value, want := range map[string]string{"": "keep", "keep": "keep", "delete": "delete", "Delete": "", "no": "", " keep": ""} {
		t.Setenv(name, value)
		got, err := envAfterExpiry(name)
		if want == "" && (err == nil || !strings.Contains(err.Error(), name)) || want != "" && (err != nil || got != want) {
			t.Errorf("%q: %q %v", value, got, err)
		}
	}
	// The service refuses to start rather than guess.
	t.Setenv(name, "purge")
	t.Setenv("FSERVER_ROOT", t.TempDir())
	t.Setenv("FSERVER_BASE_URL", "https://files.example.com")
	err := runManagement([]string{"serve", "--socket", filepath.Join(t.TempDir(), "s"), "--token-file", filepath.Join(t.TempDir(), "tokens.json")}, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), name) {
		t.Fatal(err)
	}
	f := testAPI(t)
	cfg := f.a.cfg
	cfg.DefaultAfterExpiry = "purge"
	if _, err = newAPIServer(f.a.s, f.tokens, cfg); err == nil {
		t.Fatal("accepted an invalid default")
	}
}

// Real Caddy: a kept release survives a restart's sweep, answers 404 and comes
// back with the same content and password; one set to delete is gone.
func TestCaddyKeptExpiredRelease(t *testing.T) {
	binary := os.Getenv("FSERVER_TEST_CADDY_BIN")
	if binary == "" {
		t.Skip("set FSERVER_TEST_CADDY_BIN to the pinned Caddy binary")
	}
	f := defaultAPI(t, "")
	kept := publishText(t, f, map[string]any{"password": "visitor-password"})
	deleted := publishText(t, f, map[string]any{"after_expiry": "delete"})
	past := time.Now().Add(-time.Minute)
	for _, token := range []string{kept.Token, deleted.Token} {
		if _, err := f.a.s.setExpiry(token, &past); err != nil {
			t.Fatal(err)
		}
	}
	a, err := newAPIServer(f.a.s, f.tokens, f.a.cfg) // a restart
	if err != nil {
		t.Fatal(err)
	}
	f.a = a
	if n, err := a.sweepExpired(time.Now()); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	base := startVisitCaddy(t, binary, "proxy", a)
	client := &http.Client{Timeout: 10 * time.Second}
	get := func(token, password string) (int, string) {
		t.Helper()
		r, err := http.NewRequest("GET", base+"/"+token+"/a.txt", nil)
		if err != nil {
			t.Fatal(err)
		}
		if password != "" {
			r.SetBasicAuth("viewer", password)
		}
		res, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var b bytes.Buffer
		if _, err = b.ReadFrom(res.Body); err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, b.String()
	}
	for _, token := range []string{kept.Token, deleted.Token} {
		if status, _ := get(token, "visitor-password"); status != 404 {
			t.Fatal("expired link answers", status)
		}
	}
	if l := listReleases(t, f); len(l.Releases) != 1 || l.Releases[0]["token"] != kept.Token || l.Releases[0]["expired"] != true {
		t.Fatal(l.raw)
	}
	mcpTool(t, f, "set_expiry", map[string]any{"token": kept.Token, "expires_in_days": 30, "after_expiry": "keep"}, false)
	if status, _ := get(kept.Token, ""); status != 401 {
		t.Fatal("restored link lost its password:", status)
	}
	if status, body := get(kept.Token, "visitor-password"); status != 200 || body != "kept bytes" {
		t.Fatal(status, body)
	}
}
