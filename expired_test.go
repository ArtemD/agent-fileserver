package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func expire(t *testing.T, f apiFixture, token string) {
	t.Helper()
	past := time.Now().Add(-time.Minute)
	if _, err := f.a.s.setExpiry(token, &past); err != nil {
		t.Fatal(err)
	}
}

// visit is the status Caddy would get for the release's page.
func visit(f apiFixture, token string) int {
	r := httptest.NewRequest("GET", "/_internal/authorize", nil)
	r.Header.Set("X-Fserver-Client-IP", "192.0.2.1")
	r.Header.Set("X-Forwarded-Uri", "/"+token+"/")
	w := httptest.NewRecorder()
	f.a.ServeHTTP(w, r)
	return w.Code
}

// plain is the update from a client that cannot confirm.
func (u *retryUpdate) plain(t *testing.T) retryResult {
	t.Helper()
	c := confirmCall(t, u.f, u.tool, u.args, false, nil, "")
	var r retryResult
	parseRetry([]byte(c.Text), &r)
	_ = json.Unmarshal([]byte(c.Text), &r.ticket)
	return u.finish(r)
}

// An update cannot bring an expired release back by accident: it needs
// expires_in_days (issue #95).
func TestUpdateOfExpiredReleaseNeedsExpiry(t *testing.T) {
	for _, tool := range retryTools {
		for _, confirming := range []bool{false, true} {
			for _, days := range []int{0, 3} {
				u := newRetryUpdate(t, tool)
				expire(t, u.f, u.v.Token)
				before := disk(t, u.f, "")
				update := u.plain
				if confirming {
					update = func(t *testing.T) retryResult { return u.call(t, nil, "") }
				}
				wantRetryError(t, tool, update(t), "release not found")
				unchanged(t, u.f, before, "")

				u.args["expires_in_days"] = days
				r := update(t)
				if confirming {
					if !r.asked {
						t.Fatalf("%s: not asked: %s", tool, r.raw)
					}
					r = u.run(t, accepted(true), r.state)
				}
				m, err := u.f.a.s.info(u.v.Token)
				if r.token != u.v.Token || err != nil || m.expired(time.Now()) || (m.ExpiresAt == nil) != (days == 0) ||
					days > 0 && m.ExpiresAt.Before(time.Now().Add(71*time.Hour)) || visit(u.f, u.v.Token) != 204 {
					t.Errorf("%s, confirming %v, %d days: %s; %+v (%v)", tool, confirming, days, r.raw, m, err)
				}
			}
		}
	}
}

// The release may expire while the user decides, while a ticket waits, or
// after the last check before the publish lock.
func TestReleaseExpiringDuringUpdate(t *testing.T) {
	for _, tool := range retryTools {
		u := newRetryUpdate(t, tool)
		r := u.call(t, nil, "")
		expire(t, u.f, u.v.Token)
		before := disk(t, u.f, "")
		wantRetryError(t, tool, u.run(t, accepted(true), r.state), "release not found")
		unchanged(t, u.f, before, "")
	}

	u := newRetryUpdate(t, "begin_upload")
	v := beginUpload(t, u.f, u.args)
	expire(t, u.f, u.v.Token)
	before := disk(t, u.f, "")
	assertAPIError(t, putTicket(u.f, v, u.data), 404, "release not found")
	unchanged(t, u.f, before, "")

	f := testAPI(t)
	old := mcpPublishFile(t, f, pageArgs("old", nil))
	key := requestID()
	ctx := context.Background()
	var expired map[string]string
	ctx = onStaging(f, ctx, func() {
		expire(t, f, old.Token)
		m, err := os.ReadFile(filepath.Join(f.a.s.manifests, old.Token+".json"))
		if err != nil {
			t.Fatal(err)
		}
		expired = map[string]string{"manifest": string(m)}
	})
	assertAPIError(t, publishDirect(t, f, ctx, key, uploadMetadata{Token: old.Token}), 404, "release not found")
	after, err := os.ReadFile(filepath.Join(f.a.s.manifests, old.Token+".json"))
	if err != nil || expired == nil || string(after) != expired["manifest"] {
		t.Fatalf("expired release changed: %s (%v)", after, err)
	}
	if _, err = os.Stat(replayPath(t, f, key)); !os.IsNotExist(err) {
		t.Fatalf("an attempt was recorded: %v", err)
	}
}

// A retry of a completed update returns its result, also after the release
// has expired.
func TestRetryOfUpdateAfterExpiry(t *testing.T) {
	for _, tool := range retryTools {
		u := newRetryUpdate(t, tool)
		if r := u.plain(t); r.updated == "" {
			t.Fatalf("%s: update failed: %s", tool, r.raw)
		}
		expire(t, u.f, u.v.Token)
		before := disk(t, u.f, "")
		for _, retry := range []func() retryResult{
			func() retryResult { return u.plain(t) },
			func() retryResult { return u.run(t, nil, "") },
		} {
			if r := retry(); r.asked || r.token != u.v.Token || r.err != "" {
				t.Errorf("%s: retry: %s", tool, r.raw)
			}
		}
		unchanged(t, u.f, before, "")
	}

	// A record that lapses after the ticket was minted is not reported as a
	// missing release: that retry was never going to publish.
	u := newRetryUpdate(t, "begin_upload")
	u.confirm(t)
	expire(t, u.f, u.v.Token)
	r := u.call(t, nil, "")
	if err := os.Remove(u.record(t)); err != nil {
		t.Fatal(err)
	}
	wantRetryError(t, u.tool, u.finish(r), retryUnavailable)
}

// The panel is not opened for an update that begin_upload would refuse.
func TestUploadPanelForExpiredRelease(t *testing.T) {
	f := testAPI(t)
	v := mcpPublishFile(t, f, pageArgs("old", nil))
	expire(t, f, v.Token)
	if e := mcpRefused(t, f, "upload_from_computer", map[string]any{"token": v.Token}); e.Error != "release not found" {
		t.Fatal(e)
	}
	mcpTool(t, f, "upload_from_computer", map[string]any{"token": v.Token, "expires_in_days": 0}, false)
}

// A release is expired from the instant of expires_at, for updates as for
// visitors and the sweeper.
func TestExpiryBoundary(t *testing.T) {
	at := time.Now()
	m := manifest{ExpiresAt: &at}
	if !m.expired(at) || m.expired(at.Add(-time.Nanosecond)) {
		t.Fatal("expiry boundary moved")
	}
}
