package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// auditLines runs act and returns the audit lines it writes.
func auditLines(t *testing.T, act func()) []map[string]any {
	t.Helper()
	log, err := os.CreateTemp(t.TempDir(), "audit")
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	previous := os.Stderr
	os.Stderr = log
	defer func() { os.Stderr = previous }()
	act()
	raw, err := os.ReadFile(log.Name())
	if err != nil {
		t.Fatal(err)
	}
	var lines []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		var v map[string]any
		if err := json.Unmarshal(line, &v); err != nil {
			t.Fatalf("audit line %q: %v", line, err)
		}
		lines = append(lines, v)
	}
	return lines
}

func TestSweepSkipsUnreadableManifests(t *testing.T) {
	f := testAPI(t)
	var releases [3]releaseView
	for i := range releases {
		releases[i] = publishAPI(t, f, `{}`, tarFixture{"index.html", 0, "hi", nil})
	}
	expired, damaged, missing := releases[0], releases[1], releases[2]
	past := time.Now().Add(-time.Minute)
	if _, err := f.a.s.setExpiry(expired.Token, &past); err != nil {
		t.Fatal(err)
	}
	manifestPath := func(token string) string { return filepath.Join(f.a.s.manifests, token+".json") }
	broken := []byte(`{"token": "private text`)
	if err := os.WriteFile(manifestPath(damaged.Token), broken, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(manifestPath(missing.Token)); err != nil {
		t.Fatal(err)
	}

	var n int
	var err error
	lines := auditLines(t, func() { n, err = f.a.sweepExpired(time.Now()) })
	if err != nil || n != 1 {
		t.Fatalf("swept %d, %v", n, err)
	}
	if _, err = os.Lstat(filepath.Join(f.a.s.public, expired.Token)); !os.IsNotExist(err) {
		t.Fatal("expired release kept", err)
	}
	for _, token := range []string{damaged.Token, missing.Token} {
		if _, err = os.Lstat(filepath.Join(f.a.s.public, token, "index.html")); err != nil {
			t.Fatal("unreadable release deleted", err)
		}
	}
	if got, err := os.ReadFile(manifestPath(damaged.Token)); err != nil || !bytes.Equal(got, broken) {
		t.Fatal("damaged manifest changed", err)
	}
	seen := map[any]map[string]any{}
	for _, line := range lines {
		seen[line["release"]] = line
	}
	if len(lines) != 3 || seen[expired.Token]["status"] != 200.0 {
		t.Fatalf("audit %v", lines)
	}
	for _, token := range []string{damaged.Token, missing.Token} {
		if l := seen[token]; l["operation"] != "expire" || l["status"] != 500.0 || l["error"] != "unreadable manifest" {
			t.Fatalf("audit %v", lines)
		}
	}
	// Migration stays strict; list_releases says that it is incomplete.
	if l := listReleases(t, f); !l.Incomplete {
		t.Fatalf("list skipped a damaged manifest silently: %s", l.raw)
	}
	if err = f.a.s.migratePolicies(); err == nil {
		t.Fatal("migrate-policies skipped a damaged manifest")
	}
}

func TestSweepFailsWhenReleasesCannotBeListed(t *testing.T) {
	f := testAPI(t)
	if err := os.Remove(f.a.s.public); err != nil {
		t.Fatal(err)
	}
	var err error
	lines := auditLines(t, func() { _, err = f.a.sweepExpired(time.Now()) })
	if err == nil || len(lines) != 1 || lines[0]["status"] != 500.0 || lines[0]["release"] != "" {
		t.Fatal(err, lines)
	}
}
