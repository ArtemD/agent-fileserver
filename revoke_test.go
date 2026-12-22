package main

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const keyGone = "the agent key was revoked or expired before publishing; this call published nothing"

// spoilKeys makes every key of the fixture unusable and returns how to undo it,
// which brings back the same key ID.
func spoilKeys(t *testing.T, f apiFixture, how string) (restore func()) {
	t.Helper()
	original, err := os.ReadFile(f.tokens.path)
	if err != nil {
		t.Fatal(err)
	}
	restore = func() {
		if err := os.WriteFile(f.tokens.path, original, 0600); err != nil {
			t.Fatal(err)
		}
	}
	reg, err := f.tokens.read()
	if err != nil {
		t.Fatal(err)
	}
	for i := range reg.Tokens {
		now := time.Now().UTC()
		switch how {
		case "revoked":
			reg.Tokens[i].RevokedAt = &now
		case "expired":
			at := reg.Tokens[i].CreatedAt.Add(time.Nanosecond)
			reg.Tokens[i].ExpiresAt = &at
		}
	}
	data, err := json.Marshal(reg)
	if err != nil {
		t.Fatal(err)
	}
	if how == "unreadable" {
		data = []byte("{")
	}
	if err := os.WriteFile(f.tokens.path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return restore
}

// acceptedPublish prepares one publish and returns a way to run it, which
// returns the error string ("" for a release).
func acceptedPublish(t *testing.T, f apiFixture, kind string, args map[string]any, data []byte) func() string {
	t.Helper()
	return func() string {
		t.Helper()
		var body []byte
		if kind == "begin_upload" {
			w := putTicket(f, beginUpload(t, f, args), data)
			body = w.Body.Bytes()
			if w.Code == 401 && w.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Errorf("401 without WWW-Authenticate: %v", w.Header())
			}
		} else {
			w := mcpPost(t, f, "tools/call", map[string]any{"name": kind, "arguments": args})
			var res struct {
				Result struct {
					IsError bool
					Content []struct{ Text string }
				}
			}
			if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || len(res.Result.Content) != 1 {
				t.Fatalf("MCP result: %s", w.Body)
			}
			body = []byte(res.Result.Content[0].Text)
		}
		var out apiErrorBody
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatal(err)
		}
		if out.Error != "" && out.Hint != errorHints[out.Error] || out.Error == "" && !strings.Contains(string(body), `"token"`) {
			t.Errorf("unexpected body: %s", body)
		}
		return out.Error
	}
}

func publishInputs(t *testing.T, kind string) (map[string]any, []byte) {
	t.Helper()
	archive := fixtureTar(t, tarFixture{"index.html", 0, "new", nil})
	switch kind {
	case "publish_files":
		return fileArgs("index.html", "new", nil), nil
	case "publish_archive":
		return map[string]any{"idempotency_key": requestID(), "archive_base64": base64.StdEncoding.EncodeToString(archive)}, nil
	}
	return beginArgs(archive, nil), archive
}

// A key revoked or expired after the publish was accepted stops it, whether
// that happens before the publisher starts or just before activation
// (issue #94). No attempt is recorded, so the idempotency key stays usable.
func TestRevokedKeyStopsAcceptedPublish(t *testing.T) {
	for _, kind := range retryTools {
		for _, update := range []bool{false, true} {
			for _, how := range []string{"revoked", "expired", "unreadable"} {
				for _, when := range []int{1, 2} { // the check that first sees it
					name := strings.Join([]string{kind, how, map[bool]string{false: "new", true: "update"}[update], map[int]string{1: "at start", 2: "before activation"}[when]}, ", ")
					f := testAPI(t)
					args, data := publishInputs(t, kind)
					if update {
						args["token"] = mcpPublishFile(t, f, pageArgs("old", nil)).Token
					}
					run := acceptedPublish(t, f, kind, args, data)
					lock := filepath.Join(f.a.s.manifests, ".publish.lock") // created on first use
					before := disk(t, f, lock)
					checks, restore := 0, func() {}
					f.a.keyActive = func(id string, now time.Time) bool {
						checks++
						if checks == 1 && when == 1 {
							restore = spoilKeys(t, f, how)
						}
						active := f.tokens.Active(id, now)
						if checks == 1 && when == 2 {
							restore = spoilKeys(t, f, how)
						}
						return active
					}
					if got := run(); got != keyGone || checks != when {
						t.Errorf("%s: %q after %d checks", name, got, checks)
					}
					unchanged(t, f, before, lock)
					// The same key ID and idempotency key work again.
					restore()
					f.a.keyActive = f.tokens.Active
					if got := run(); got != "" {
						t.Errorf("%s: retry: %q", name, got)
					}
				}
			}
		}
	}
}

// Revocation while the bytes of a ticket are still arriving, through the real
// check.
func TestKeyRevokedWhileUploading(t *testing.T) {
	f := testAPI(t)
	args, data := publishInputs(t, "begin_upload")
	v := beginUpload(t, f, args)
	lock := filepath.Join(f.a.s.manifests, ".publish.lock")
	before := disk(t, f, lock)
	body := io.MultiReader(strings.NewReader(string(data[:10])), readerFunc(func([]byte) (int, error) {
		spoilKeys(t, f, "revoked")
		return 0, io.EOF
	}), strings.NewReader(string(data[10:])))
	w := f.put(body, putOpts{auth: []string{v.Headers["Authorization"]}, length: int64(len(data))})
	assertAPIError(t, w, 401, keyGone)
	// The registry is outside the store root, so nothing else differs.
	unchanged(t, f, before, lock)
}

type readerFunc func([]byte) (int, error)

func (r readerFunc) Read(p []byte) (int, error) { return r(p) }

// A retry answered from its record also needs a usable key.
func TestRevokedKeyGetsNoRecordedResult(t *testing.T) {
	for _, tool := range retryTools {
		u := newRetryUpdate(t, tool)
		u.confirm(t)
		before := disk(t, u.f, "")
		u.f.a.keyActive = func(id string, now time.Time) bool {
			spoilKeys(t, u.f, "revoked")
			return u.f.tokens.Active(id, now)
		}
		r := u.call(t, nil, "")
		if tool == "begin_upload" {
			r = u.finish(r)
		}
		wantRetryError(t, tool, r, keyGone)
		unchanged(t, u.f, before, "")
	}
}
