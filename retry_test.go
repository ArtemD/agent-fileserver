package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const retryUnavailable = "the earlier result of this publish is not available; this retry changed nothing"

var retryTools = []string{"publish_files", "publish_archive", "begin_upload"}

// retryUpdate is one update in place through one of the publishing tools.
type retryUpdate struct {
	f    apiFixture
	tool string
	args map[string]any
	data []byte // the ticket upload's bytes
	v    releaseView
}

func newRetryUpdate(t *testing.T, tool string) *retryUpdate {
	t.Helper()
	f := testAPI(t)
	u := &retryUpdate{f: f, tool: tool, v: mcpPublishFile(t, f, pageArgs("old", nil))}
	u.args = u.content(t, "new")
	return u
}

// content returns arguments for this update with the given page and a key that
// stays the same for the whole test.
func (u *retryUpdate) content(t *testing.T, page string) map[string]any {
	t.Helper()
	key := "retry-key-" + u.v.Token
	switch u.tool {
	case "publish_files":
		return map[string]any{"token": u.v.Token, "idempotency_key": key, "files": []map[string]any{{"path": "index.html", "text": page}}}
	case "publish_archive":
		archive := fixtureTar(t, tarFixture{"index.html", 0, page, nil})
		return map[string]any{"token": u.v.Token, "idempotency_key": key, "archive_base64": base64.StdEncoding.EncodeToString(archive)}
	}
	u.data = []byte(page)
	return map[string]any{"token": u.v.Token, "idempotency_key": key, "filename": "index.html", "size": len(page), "sha256": sumHex(u.data)}
}

// retryResult is what a client ends up with: a prompt, an error or a release.
type retryResult struct {
	asked         bool
	err, token    string
	state, raw    string
	ticket        uploadTicketView
	updated, hint string
}

func parseRetry(body []byte, r *retryResult) {
	var out struct {
		Error     string `json:"error"`
		Hint      string `json:"hint"`
		Token     string `json:"token"`
		UpdatedAt string `json:"updated_at"`
	}
	_ = json.Unmarshal(body, &out)
	r.err, r.hint, r.token, r.updated, r.raw = out.Error, out.Hint, out.Token, out.UpdatedAt, string(body)
}

// call makes the MCP call only; for a ticket update it may return a ticket.
func (u *retryUpdate) call(t *testing.T, answer map[string]any, state string) retryResult {
	t.Helper()
	c := confirmCall(t, u.f, u.tool, u.args, true, answer, state)
	r := retryResult{asked: len(c.InputRequests) == 1, state: c.RequestState, raw: c.Raw}
	if !r.asked {
		parseRetry([]byte(c.Text), &r)
		_ = json.Unmarshal([]byte(c.Text), &r.ticket)
	}
	return r
}

// finish sends the bytes of a minted ticket.
func (u *retryUpdate) finish(r retryResult) retryResult {
	if r.ticket.UploadURL != "" {
		parseRetry(putTicket(u.f, r.ticket, u.data).Body.Bytes(), &r)
	}
	return r
}

func (u *retryUpdate) run(t *testing.T, answer map[string]any, state string) retryResult {
	t.Helper()
	return u.finish(u.call(t, answer, state))
}

func (u *retryUpdate) confirm(t *testing.T) retryResult {
	t.Helper()
	r := u.run(t, nil, "")
	if !r.asked {
		t.Fatalf("%s: first update was not confirmed: %s", u.tool, r.raw)
	}
	r = u.run(t, accepted(true), r.state)
	if r.token != u.v.Token || r.updated == "" {
		t.Fatalf("%s: confirmed update failed: %s", u.tool, r.raw)
	}
	return r
}

func (u *retryUpdate) record(t *testing.T) string {
	return replayPath(t, u.f, u.args["idempotency_key"].(string))
}

func (u *retryUpdate) editRecord(t *testing.T, edit func(*apiReplay)) {
	t.Helper()
	record, err := readReplay(u.record(t))
	if err != nil {
		t.Fatal(err)
	}
	edit(&record)
	if _, err = u.f.a.writeReplay(u.record(t), record); err != nil {
		t.Fatal(err)
	}
}

// disk describes every file of the store and the API: content, manifests,
// policies, records, staging and incoming files.
func disk(t *testing.T, f apiFixture, ignore string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(f.a.s.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == ignore {
			return err
		}
		out[p] = d.Type().String()
		if d.Type().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[p] = fmt.Sprintf("%x", sha256.Sum256(b))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func unchanged(t *testing.T, f apiFixture, before map[string]string, ignore string) {
	t.Helper()
	if after := disk(t, f, ignore); !maps.Equal(before, after) {
		t.Errorf("files changed:\nbefore %v\nafter  %v", before, after)
	}
	if len(f.a.tickets) != 0 {
		t.Errorf("%d tickets left", len(f.a.tickets))
	}
}

func wantRetryError(t *testing.T, tool string, r retryResult, want string) {
	t.Helper()
	if r.asked || r.err != want || r.hint == "" || r.hint != errorHints[want] {
		t.Errorf("%s: want %q without a prompt, got %s", tool, want, r.raw)
	}
}

// A retry of a completed update returns its result without a second question
// (issue #93).
func TestRetryOfCompletedUpdateIsNotAsked(t *testing.T) {
	for _, tool := range retryTools {
		u := newRetryUpdate(t, tool)
		first := u.run(t, nil, "")
		done := u.run(t, accepted(true), first.state)
		before := disk(t, u.f, "")
		// Without an answer, with the earlier acceptance, and tampered.
		for _, c := range []struct {
			answer map[string]any
			state  string
		}{{nil, ""}, {accepted(true), first.state}, {map[string]any{"action": "decline"}, "tampered"}} {
			r := u.run(t, c.answer, c.state)
			if r.asked || r.token != u.v.Token || r.updated == "" || r.updated != done.updated {
				t.Errorf("%s: retry: %s", tool, r.raw)
			}
		}
		unchanged(t, u.f, before, "")
	}
}

// Every other recorded state is a terminal error that changes nothing.
func TestRetryNeverPublishes(t *testing.T) {
	rows := []struct {
		name, want string
		change     func(*testing.T, *retryUpdate)
	}{
		{"different body", "idempotency key was used with a different body", func(t *testing.T, u *retryUpdate) { u.args = u.content(t, "other") }},
		{"different password", "idempotency key was used with a different body", func(t *testing.T, u *retryUpdate) { u.args = with(u.args, "password", "another-password") }},
		{"pending", "previous publish outcome is ambiguous; list your uploads before retrying", func(t *testing.T, u *retryUpdate) {
			u.editRecord(t, func(r *apiReplay) { r.State = "pending" })
		}},
		{"unreadable policy", "could not read release policy", func(t *testing.T, u *retryUpdate) {
			if err := os.WriteFile(filepath.Join(u.f.a.s.policies, u.v.Token+".json"), []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"unreadable record", retryUnavailable, func(t *testing.T, u *retryUpdate) {
			if err := os.WriteFile(u.record(t), []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"release gone", "release not found", func(t *testing.T, u *retryUpdate) {
			mcpTool(t, u.f, "delete_release", map[string]any{"token": u.v.Token}, false)
		}},
	}
	for _, tool := range retryTools {
		for _, row := range rows {
			u := newRetryUpdate(t, tool)
			u.confirm(t)
			row.change(t, u)
			before := disk(t, u.f, "")
			wantRetryError(t, tool+", "+row.name, u.run(t, nil, ""), row.want)
			unchanged(t, u.f, before, "")
		}
	}
}

// A ticket minted for a retry never publishes, whatever happens to the record
// or the release before the PUT.
func TestRetryTicketAfterRecordOrReleaseVanishes(t *testing.T) {
	rows := []struct {
		name, want string
		expired    bool
		change     func(*testing.T, *retryUpdate)
	}{
		{"record removed", retryUnavailable, false, func(t *testing.T, u *retryUpdate) {
			if err := os.Remove(u.record(t)); err != nil {
				t.Fatal(err)
			}
		}},
		{"record expired", retryUnavailable, true, func(t *testing.T, u *retryUpdate) {
			u.editRecord(t, func(r *apiReplay) { r.Created = time.Now().Add(-25 * time.Hour) })
		}},
		{"record unreadable", retryUnavailable, false, func(t *testing.T, u *retryUpdate) {
			if err := os.WriteFile(u.record(t), []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"release deleted", "original release is no longer active", false, func(t *testing.T, u *retryUpdate) {
			mcpTool(t, u.f, "delete_release", map[string]any{"token": u.v.Token}, false)
		}},
	}
	for _, row := range rows {
		u := newRetryUpdate(t, "begin_upload")
		u.confirm(t)
		r := u.call(t, nil, "")
		if r.asked || r.ticket.UploadURL == "" {
			t.Fatalf("%s: retry got no ticket: %s", row.name, r.raw)
		}
		row.change(t, u)
		ignore := ""
		if row.expired {
			ignore = u.record(t) // maintenance removes expired records
		}
		before := disk(t, u.f, ignore)
		wantRetryError(t, row.name, u.finish(r), row.want)
		delete(before, ignore)
		unchanged(t, u.f, before, ignore)
	}
}

// The same for an inline publish whose record vanishes after the lookup: the
// release core publishes nothing in that mode, with or without a record.
func TestRetryModeInReleaseCoreNeverPublishes(t *testing.T) {
	f := testAPI(t)
	v := mcpPublishFile(t, f, pageArgs("old", nil))
	artifact := fixtureTar(t, tarFixture{"index.html", 0, "new", nil})
	for name, meta := range map[string]string{"update": `{"token":"` + v.Token + `"}`, "new": `{}`} {
		body, contentType := uploadBody(t, []byte(meta), artifact)
		before := disk(t, f, "")
		ctx := context.WithValue(context.WithValue(context.Background(), internalCallKey{}, true), replayOnlyKey{}, true)
		req := httptest.NewRequestWithContext(ctx, "POST", "/_api/v1/releases", strings.NewReader(string(body)))
		req.Header.Set("Authorization", "Bearer "+f.key)
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Idempotency-Key", requestID())
		w := httptest.NewRecorder()
		f.a.ServeHTTP(w, req)
		assertAPIError(t, w, 409, retryUnavailable)
		if t.Failed() {
			t.Fatal(name)
		}
		unchanged(t, f, before, "")
	}
}

func TestRetryDeclineAndExpiredRecord(t *testing.T) {
	for _, tool := range retryTools {
		u := newRetryUpdate(t, tool)
		first := u.run(t, nil, "")
		// A record appears while the question is open (an interrupted attempt).
		content := u.f.a
		record := apiReplay{Created: time.Now(), Digest: "x", State: "pending"}
		if _, err := content.writeReplay(u.record(t), record); err != nil {
			t.Fatal(err)
		}
		before := disk(t, u.f, "")
		wantRetryError(t, tool+" decline", u.run(t, map[string]any{"action": "decline"}, first.state), "cancelled: the user did not confirm")
		// Accepting cannot publish over the record either.
		wantRetryError(t, tool+" accept", u.run(t, accepted(true), first.state), "idempotency key was used with a different body")
		unchanged(t, u.f, before, "")
		// An expired record counts for nothing: the user is asked.
		u.editRecord(t, func(r *apiReplay) { r.Created = time.Now().Add(-25 * time.Hour) })
		if r := u.run(t, nil, ""); !r.asked {
			t.Errorf("%s: expired record: %s", tool, r.raw)
		}
	}
}

// The mode is the server's own: no argument or header sets it.
func TestRetryModeCannotBeRequested(t *testing.T) {
	for _, tool := range retryTools {
		u := newRetryUpdate(t, tool)
		for _, name := range []string{"replay_only", "replayOnly"} {
			c := confirmCall(t, u.f, tool, with(u.args, name, true), true, nil, "")
			if !c.IsError || c.InputRequests != nil {
				t.Errorf("%s: argument %s: %s", tool, name, c.Raw)
			}
		}
		header := func(r *http.Request) {
			r.Header.Set("Replay-Only", "true")
			r.Header.Set("X-Fserver-Replay-Only", "true")
		}
		if c := confirmCall(t, u.f, tool, u.args, true, nil, "", header); len(c.InputRequests) != 1 {
			t.Errorf("%s: header skipped the question: %s", tool, c.Raw)
		}
	}
}

// Clients that cannot confirm get the same answers as before.
func TestRetryWithoutConfirmationSupport(t *testing.T) {
	for _, tool := range retryTools {
		u := newRetryUpdate(t, tool)
		run := func() retryResult {
			c := confirmCall(t, u.f, u.tool, u.args, false, nil, "")
			var r retryResult
			parseRetry([]byte(c.Text), &r)
			_ = json.Unmarshal([]byte(c.Text), &r.ticket)
			return u.finish(r)
		}
		if r := run(); r.token != u.v.Token {
			t.Fatalf("%s: %s", tool, r.raw)
		}
		u.editRecord(t, func(r *apiReplay) { r.State = "pending" })
		wantRetryError(t, tool, run(), "previous publish outcome is ambiguous; list your uploads before retrying")
		if err := os.Remove(u.record(t)); err != nil {
			t.Fatal(err)
		}
		if r := run(); r.token != u.v.Token || r.updated == "" {
			t.Errorf("%s: without a record the update is published: %s", tool, r.raw)
		}
	}
}

func TestUpdatePromptNamesWhatChanges(t *testing.T) {
	f := testAPI(t)
	v := mcpPublishFile(t, f, pageArgs("old", map[string]any{"label": "Report"}))
	root := f.a.s.baseURL + "/" + v.Token + "/"
	ask := func(extra map[string]any) string {
		c := confirmCall(t, f, "publish_files", pageArgs("new", with(extra, "token", v.Token)), true, nil, "")
		var p struct {
			Params struct{ Message string }
		}
		if err := json.Unmarshal(c.InputRequests[confirmInputID], &p); err != nil || p.Params.Message == "" {
			t.Fatalf("no prompt: %s", c.Raw)
		}
		return p.Params.Message
	}
	plain := ask(map[string]any{})
	if !strings.Contains(plain, `"Report"`) || !strings.Contains(plain, root) || !strings.Contains(plain, "page or file link can change") ||
		strings.Contains(plain, "stays the same") {
		t.Errorf("plain: %s", plain)
	}
	for _, word := range []string{"password", "expire", "deleted", "label"} {
		if strings.Contains(plain, word) {
			t.Errorf("plain update mentions %q: %s", word, plain)
		}
	}
	// The current label again is not a new label.
	if m := ask(map[string]any{"label": "Report"}); m != plain {
		t.Errorf("same label: %s", m)
	}
	for _, c := range []struct {
		extra map[string]any
		want  string
	}{
		{map[string]any{"password": "secret-password-9"}, "A new visitor password will be set."},
		{map[string]any{"expires_in_days": 0}, "It will never expire."},
		{map[string]any{"expires_in_days": 1}, "Its link will stop working in 1 day; the release is kept."},
		{map[string]any{"expires_in_days": 30}, "Its link will stop working in 30 days; the release is kept."},
		{map[string]any{"expires_in_days": 1, "after_expiry": "delete"}, "It will be deleted automatically in 1 day."},
		{map[string]any{"expires_in_days": 30, "after_expiry": "delete"}, "It will be deleted automatically in 30 days."},
		{map[string]any{"after_expiry": "delete"}, "It will be deleted permanently when it expires."},
		{map[string]any{"after_expiry": "keep"}, "It will be kept when it expires."},
		{map[string]any{"expires_in_days": 0, "after_expiry": "delete"}, "It will never expire. If an expiry date is set later, it will be deleted permanently on that date."},
		{map[string]any{"expires_in_days": 0, "after_expiry": "keep"}, "It will never expire. If an expiry date is set later, it will be kept after that date."},
		{map[string]any{"label": "Final\u202e   report"}, `The label becomes "Final report".`},
	} {
		m := ask(c.extra)
		if !strings.Contains(m, c.want) || strings.Contains(m, "secret-password-9") {
			t.Errorf("%v: %s", c.extra, m)
		}
	}
	if m := ask(map[string]any{"label": strings.Repeat("x", 200)}); strings.Contains(m, strings.Repeat("x", confirmLabelMax)) {
		t.Errorf("long label not cut: %s", m)
	}

	// With a date that the update keeps: a kept release says nothing about
	// deletion, one set to delete names the date, inherited or passed.
	at := time.Date(2100, 3, 4, 5, 6, 0, 0, time.FixedZone("east", 2*60*60))
	if _, err := f.a.s.setExpiry(v.Token, &at); err != nil {
		t.Fatal(err)
	}
	const dated = "The release, new content included, will be deleted permanently at 2100-03-04 03:06 UTC."
	for _, word := range []string{"expire", "deleted"} {
		if m := ask(map[string]any{}); strings.Contains(m, word) {
			t.Errorf("plain update of a kept release mentions %q: %s", word, m)
		}
	}
	if m := ask(map[string]any{"after_expiry": "delete"}); !strings.Contains(m, dated) || strings.Contains(m, "when it expires") {
		t.Errorf("passed delete: %s", m)
	}
	scheduleDelete(t, f, v.Token, at)
	if m := ask(map[string]any{}); !strings.Contains(m, dated) {
		t.Errorf("inherited delete: %s", m)
	}
	for _, extra := range []map[string]any{{"after_expiry": "keep"}, {"expires_in_days": 0}, {"expires_in_days": 5}} {
		if m := ask(extra); strings.Contains(m, "2100-03-04") {
			t.Errorf("%v names a date that no longer applies: %s", extra, m)
		}
	}
	// An update that opens an expired link again says so, and only then.
	const reopened = "It has expired, so its link works again."
	if m := ask(map[string]any{"expires_in_days": 5}); strings.Contains(m, reopened) {
		t.Errorf("live release: %s", m)
	}
	expire(t, f, v.Token)
	for _, days := range []int{0, 5} {
		if m := ask(map[string]any{"expires_in_days": days}); !strings.Contains(m, reopened) {
			t.Errorf("expired release, %d days: %s", days, m)
		}
	}
}
