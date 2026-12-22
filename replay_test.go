package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// hookContext runs hook whenever the publisher looks for cancellation, so a
// test can act at an exact step of a publish.
type hookContext struct {
	context.Context
	hook func()
}

func (c hookContext) Err() error {
	c.hook()
	return c.Context.Err()
}

// onStaging runs act once, when the publisher has started staging a release.
func onStaging(f apiFixture, ctx context.Context, act func()) context.Context {
	done := false
	return hookContext{ctx, func() {
		if es, _ := os.ReadDir(f.a.s.staging); !done && len(es) > 0 {
			done = true
			act()
		}
	}}
}

func replayPath(t *testing.T, f apiFixture, key string) string {
	t.Helper()
	identity, err := f.tokens.Authenticate(f.key, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	kh := sha256.Sum256([]byte(identity.ID + "\x00" + key))
	return filepath.Join(f.a.state, hex.EncodeToString(kh[:])+".json")
}

// publishDirect runs publishSpool with the test's own context.
func publishDirect(t *testing.T, f apiFixture, ctx context.Context, key string, meta uploadMetadata) *httptest.ResponseRecorder {
	t.Helper()
	identity, err := f.tokens.Authenticate(f.key, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	policy, err := makeAccessPolicy(meta.Password)
	if err != nil {
		t.Fatal(err)
	}
	artifact := fixtureTar(t, tarFixture{"index.html", 0, "hi", nil})
	spool, err := os.Open(put(t, f.a.incoming, "api-upload-direct", artifact))
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(spool.Name())
	defer spool.Close()
	digest := spoolDigest(meta)
	digest.Write(artifact)
	w := httptest.NewRecorder()
	id := requestID()
	w.Header().Set("X-Request-ID", id)
	f.a.publishSpool(ctx, &apiResponse{ResponseWriter: w}, id, identity, key, meta, policy, spool,
		hex.EncodeToString(digest.Sum(nil)), f.a.mcpLimits(), nil, false)
	return w
}

func assertAPIError(t *testing.T, w *httptest.ResponseRecorder, status int, msg string) {
	t.Helper()
	assertAPIStatus(t, w, status)
	if got := decodeErrorBody(t, w.Body.Bytes()); got.Error != msg {
		t.Fatalf("error=%q want %q", got.Error, msg)
	}
}

func requireNoRecord(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("replay record left behind", err)
	}
}

func TestReplayStagingFailureKeepsKeyUsable(t *testing.T) {
	f := testAPI(t)
	old := publishAPI(t, f, `{}`, tarFixture{"index.html", 0, "old", nil})
	for _, meta := range []uploadMetadata{{}, {Token: old.Token}} {
		key := requestID()
		// A file in place of the staging directory fails every staging step.
		if err := os.Remove(f.a.s.staging); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.a.s.staging, nil, 0600); err != nil {
			t.Fatal(err)
		}
		assertAPIError(t, publishDirect(t, f, context.Background(), key, meta), 500, "could not prepare confirmed publish")
		requireNoRecord(t, replayPath(t, f, key))
		if err := os.Remove(f.a.s.staging); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(f.a.s.staging, 0700); err != nil {
			t.Fatal(err)
		}
		assertAPIStatus(t, publishDirect(t, f, context.Background(), key, meta), 201)
	}
}

func TestReplayMetadataFailureKeepsKeyUsable(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := testAPI(t)
	for _, dir := range []string{f.a.s.manifests, f.a.s.policies} {
		key := requestID()
		// Readable but not writable: only the write of that record fails.
		if err := os.Chmod(dir, 0500); err != nil {
			t.Fatal(err)
		}
		w := publishDirect(t, f, context.Background(), key, uploadMetadata{})
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		assertAPIError(t, w, 500, "could not prepare confirmed publish")
		requireNoRecord(t, replayPath(t, f, key))
		requireEmpty(t, f.a.s.public)
		assertAPIStatus(t, publishDirect(t, f, context.Background(), key, uploadMetadata{}), 201)
		ms, err := f.a.s.list()
		if err != nil || len(ms) != 1 {
			t.Fatal(len(ms), err)
		}
		if _, err = f.a.s.unpublish(ms[0].Token); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReplayCancellationBeforeIntent(t *testing.T) {
	f := testAPI(t)
	key := requestID()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	assertAPIError(t, publishDirect(t, f, onStaging(f, ctx, cancel), key, uploadMetadata{}), 408, "request cancelled or timed out")
	requireNoRecord(t, replayPath(t, f, key))
	requireEmpty(t, f.a.s.public)
	assertAPIStatus(t, publishDirect(t, f, context.Background(), key, uploadMetadata{}), 201)

	// The check right before the intent: nothing is recorded or written.
	policy, err := makeAccessPolicy("")
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	_, err = f.a.s.activateLocked(ctx, &stagedRelease{name: "x"}, releaseOptions{Policy: &policy, BeforeActivate: func() error {
		t.Error("intent recorded after cancellation")
		return nil
	}})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestReplayTargetRemovedDuringUpdate(t *testing.T) {
	f := testAPI(t)
	old := publishAPI(t, f, `{}`, tarFixture{"index.html", 0, "old", nil})
	key := requestID()
	ctx := onStaging(f, context.Background(), func() {
		if _, err := f.a.s.deleteReleaseConfirmed(old.Token, nil); err != nil {
			t.Error(err)
		}
	})
	assertAPIError(t, publishDirect(t, f, ctx, key, uploadMetadata{Token: old.Token}), 404, "release not found")
	requireNoRecord(t, replayPath(t, f, key))
}

// Records written by earlier versions: same file name, fields and digest.
func TestReplayOldRecords(t *testing.T) {
	f := testAPI(t)
	artifact := fixtureTar(t, tarFixture{"index.html", 0, "hi", nil})
	digest := sha256.Sum256(append([]byte(`{"label":"old","spa":false}`+"\x00"), artifact...))
	b, ct := uploadBody(t, []byte(`{"label":"old"}`), artifact)
	v := publishAPI(t, f, `{}`, tarFixture{"index.html", 0, "earlier", nil})
	release, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	created := time.Now().UTC().Format(time.RFC3339Nano)
	for _, tc := range []struct {
		state, release string
		status         int
	}{{"pending", `{"token":""}`, 409}, {"complete", string(release), 201}} {
		key := "old-record-key-" + tc.state
		record := `{"created":"` + created + `","digest":"` + hex.EncodeToString(digest[:]) + `","state":"` + tc.state + `","release":` + tc.release + "}\n"
		if err := os.WriteFile(replayPath(t, f, key), []byte(record), 0600); err != nil {
			t.Fatal(err)
		}
		w := f.do("POST", "/_api/v1/releases", b, ct, key)
		assertAPIStatus(t, w, tc.status)
		var got releaseView
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if tc.status == 201 && got.Token != v.Token {
			t.Fatal("published again", got.Token)
		}
	}
}

// A ticket upload must leave replay records alone until it holds the publisher
// slot: a publish holding it may be replacing an expired record right now.
func TestReplayCleanupWaitsForPublisher(t *testing.T) {
	f := testAPI(t)
	rp := replayPath(t, f, "an-expired-record-key")
	if err := os.WriteFile(rp, []byte(`{"created":"2000-01-01T00:00:00Z","digest":"x","state":"pending","release":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	artifact := fixtureTar(t, tarFixture{"index.html", 0, "hi", nil})
	args := beginArgs(artifact, nil)
	ticket := beginUpload(t, f, args)
	f.a.job <- struct{}{}
	done := make(chan int)
	go func() { done <- putTicket(f, ticket, artifact).Code }()
	spooled := false
	for deadline := time.Now().Add(10 * time.Second); !spooled && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		matches, _ := filepath.Glob(filepath.Join(f.a.incoming, "api-upload-put-*"))
		if len(matches) == 1 {
			st, err := os.Stat(matches[0])
			spooled = err == nil && st.Size() >= int64(len(artifact))
		}
	}
	_, statErr := os.Stat(rp)
	<-f.a.job
	if code := <-done; code != 201 {
		t.Fatal("upload", code)
	}
	if !spooled || statErr != nil {
		t.Fatal("record removed outside the publisher slot", spooled, statErr)
	}
	requireNoRecord(t, rp)
}

// failReplay makes the write of one record state fail, before or after the
// rename, until the returned function is called.
func failReplay(f apiFixture, state string, written bool) func() {
	f.a.persistReplay = func(p string, r apiReplay) (bool, error) {
		if r.State != state {
			return f.a.writeReplay(p, r)
		}
		if written {
			if _, err := f.a.writeReplay(p, r); err != nil {
				return false, err
			}
		}
		return written, errors.New("injected write failure")
	}
	return func() { f.a.persistReplay = f.a.writeReplay }
}

func TestReplayWriteFailures(t *testing.T) {
	ambiguous := "previous publish outcome is ambiguous; list your uploads before retrying"
	for _, tc := range []struct {
		state           string
		written         bool
		first           string
		releases, retry int
	}{
		{"pending", false, "could not persist publish intent", 0, 201},
		{"pending", true, "publish failed; list your uploads before retrying with a new key", 0, 409},
		{"complete", false, "publish outcome is ambiguous; list your uploads before retrying", 1, 409},
		{"complete", true, "publish outcome is ambiguous; list your uploads before retrying", 1, 201},
	} {
		f := testAPI(t)
		key := requestID()
		restore := failReplay(f, tc.state, tc.written)
		assertAPIError(t, publishDirect(t, f, context.Background(), key, uploadMetadata{}), 500, tc.first)
		restore()
		if ms, err := f.a.s.list(); err != nil || len(ms) != tc.releases {
			t.Fatal(tc.state, tc.written, len(ms), err)
		}
		w := publishDirect(t, f, context.Background(), key, uploadMetadata{})
		if tc.retry == 409 {
			assertAPIError(t, w, 409, ambiguous)
		} else {
			assertAPIStatus(t, w, tc.retry)
		}
	}
}

func TestReplayWriteReportsRename(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := testAPI(t)
	rp := replayPath(t, f, "a-record-of-its-own")
	record := apiReplay{Created: time.Now(), Digest: "x", State: "pending"}
	// Without write permission nothing reaches the directory; without read
	// permission the rename succeeds and only the directory sync fails.
	for _, tc := range []struct {
		mode    os.FileMode
		written bool
	}{{0500, false}, {0300, true}} {
		if err := os.Chmod(f.a.state, tc.mode); err != nil {
			t.Fatal(err)
		}
		written, err := f.a.writeReplay(rp, record)
		if e := os.Chmod(f.a.state, 0700); e != nil {
			t.Fatal(e)
		}
		if err == nil || written != tc.written {
			t.Fatalf("mode %o: written=%v err=%v", tc.mode, written, err)
		}
		if _, err = os.Lstat(rp); (err == nil) != tc.written {
			t.Fatalf("mode %o: record %v", tc.mode, err)
		}
	}
}
