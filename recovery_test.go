package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A token with hyphens, which also separate the parts of a delete- name.
const hyphenToken = "a-b_c-D9-e-f-g-h-i-j-k"

// frozenTree is a directory as a crash leaves it: read-only, like a release.
func frozenTree(t *testing.T, dir string) {
	t.Helper()
	put(t, dir, "release/sub/data", []byte("leftover"))
	// Innermost first.
	for _, c := range []struct {
		path string
		mode fs.FileMode
	}{{"release/sub/data", 0444}, {"release/sub", 0}, {"release", 0555}, {".", 0555}} {
		if err := os.Chmod(filepath.Join(dir, c.path), c.mode); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { removeStage(dir) })
}

// leftovers plants one of every leftover and returns their paths.
func leftovers(t *testing.T, staging, incoming string) []string {
	t.Helper()
	var all []string
	for _, p := range []string{
		filepath.Join(staging, "release-0"),
		filepath.Join(staging, "delete-"+hyphenToken+"-4294967295"),
		filepath.Join(incoming, "api-extract-7"),
	} {
		frozenTree(t, p)
		all = append(all, p)
	}
	for _, p := range [][2]string{{staging, "compress-1"}, {incoming, "api-upload-8"}, {incoming, "api-upload-put-9"}, {incoming, "api-upload-mcp-10"}} {
		all = append(all, put(t, p[0], p[1], []byte("leftover")))
	}
	// Names exactly as the service's own calls make them.
	for _, p := range [][2]string{{staging, "release-"}, {staging, "delete-" + hyphenToken + "-"}, {incoming, "api-extract-"}} {
		dir, err := os.MkdirTemp(p[0], p[1])
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, dir)
	}
	for _, p := range [][2]string{{staging, "compress-"}, {incoming, "api-upload-"}, {incoming, "api-upload-put-"}, {incoming, "api-upload-mcp-"}} {
		f, err := os.CreateTemp(p[0], p[1])
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
		all = append(all, f.Name())
	}
	return all
}

func assertGone(t *testing.T, paths []string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Error("leftover kept:", filepath.Base(p), err)
		}
	}
}

func assertKept(t *testing.T, paths []string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Lstat(p); err != nil {
			t.Error("removed:", filepath.Base(p), err)
		}
	}
}

// snapshot records the type, mode and content of everything under the roots.
func snapshot(t *testing.T, roots ...string) string {
	t.Helper()
	var b strings.Builder
	for _, root := range roots {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			b.WriteString(p + " " + info.Mode().String())
			if d.Type().IsRegular() {
				raw, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				b.WriteString(" " + string(raw))
			}
			b.WriteString("\n")
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return b.String()
}

func TestRemoveLeftovers(t *testing.T) {
	f := testAPI(t)
	s := f.a.s
	live := publishAPI(t, f, `{}`, tarFixture{"index.html", 0, "live", nil})
	private := []string{s.public, s.manifests, s.policies, s.trash, f.a.state}
	before := snapshot(t, private...)

	planted := leftovers(t, s.staging, f.a.incoming)
	removeLeftovers(s, f.a.incoming)
	assertGone(t, planted)
	if snapshot(t, private...) != before {
		t.Fatal("recovery changed releases or private records")
	}

	// The service works normally afterwards.
	next := publishAPI(t, f, `{}`, tarFixture{"index.html", 0, "next", nil})
	for _, token := range []string{live.Token, next.Token} {
		if _, err := s.deleteRelease(token); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRemoveLeftoversKeepsEverythingElse(t *testing.T) {
	f := testAPI(t)
	s := f.a.s
	outside := t.TempDir()
	target := put(t, outside, "dir/file", []byte("outside"))
	if err := os.Chmod(filepath.Dir(target), 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { removeStage(outside) })

	var kept []string
	file := func(dir, name string) {
		kept = append(kept, put(t, dir, name, []byte("keep")))
	}
	dir := func(parent, name string) {
		file(parent, name+"/data")
		kept = append(kept, filepath.Join(parent, name))
	}
	for _, name := range []string{
		"notes.txt", "release-", "release-abc", "release-1x", "release-01", "release-+1", "release-4294967296",
		"Release-1", "old-release-1", "delete-" + hyphenToken, "delete-" + hyphenToken + "-", "delete-short-1",
		"delete-" + hyphenToken + "x-1", "delete-" + strings.Repeat(".", 22) + "-1",
		// Belongs in incoming.
		"api-extract-1",
	} {
		dir(s.staging, name)
	}
	for _, name := range []string{"compress-", "compress-1.bak", "api-upload-2"} {
		file(s.staging, name)
	}
	for _, name := range []string{"api-extract-", "api-extract-stale", "release-3"} {
		dir(f.a.incoming, name)
	}
	for _, name := range []string{"api-upload-", "api-upload-recent", "api-upload-get-1", "api-upload-put-", "api-upload-put-mcp-1", "compress-3", ".archive"} {
		file(f.a.incoming, name)
	}
	// Known names of the wrong type.
	file(s.staging, "release-2")
	file(s.staging, "delete-"+hyphenToken+"-2")
	dir(s.staging, "compress-2")
	file(f.a.incoming, "api-extract-2")
	dir(f.a.incoming, "api-upload-3")
	dir(f.a.incoming, "api-upload-put-3")
	fifo := filepath.Join(s.staging, "compress-5")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	kept = append(kept, fifo)
	// Links with known names, and links inside a leftover.
	for link, to := range map[string]string{
		filepath.Join(s.staging, "release-4"):        filepath.Dir(target),
		filepath.Join(s.staging, "compress-4"):       target,
		filepath.Join(f.a.incoming, "api-upload-4"):  target,
		filepath.Join(f.a.incoming, "api-extract-4"): outside,
	} {
		if err := os.Symlink(to, link); err != nil {
			t.Fatal(err)
		}
		kept = append(kept, link)
	}
	leftover := filepath.Join(s.staging, "release-6")
	put(t, leftover, "data", nil)
	for name, to := range map[string]string{"dir": filepath.Dir(target), "file": target} {
		if err := os.Symlink(to, filepath.Join(leftover, name)); err != nil {
			t.Fatal(err)
		}
	}
	before := snapshot(t, outside)

	removeLeftovers(s, f.a.incoming)
	assertKept(t, kept)
	assertGone(t, []string{leftover})
	if snapshot(t, outside) != before {
		t.Fatal("recovery followed a link")
	}
}

func TestRemoveLeftoversReportsFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes from read-only directories")
	}
	f := testAPI(t)
	s := f.a.s
	stuck := []string{put(t, s.staging, "compress-1", nil), filepath.Join(s.staging, "release-1")}
	frozenTree(t, stuck[1])
	other := put(t, f.a.incoming, "api-upload-1", nil)
	if err := os.Chmod(s.staging, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(s.staging, 0700) })

	lines := auditLines(t, func() { removeLeftovers(s, f.a.incoming) })
	assertKept(t, stuck)
	assertGone(t, []string{other}) // one failure does not stop the rest
	if len(lines) != 2 {
		t.Fatalf("log: %v", lines)
	}
	for _, l := range lines {
		if l["operation"] != "recover" || l["status"] != 500.0 || l["error"] != "could not remove a crash leftover" || l["release"] != "" {
			t.Fatalf("log: %v", l)
		}
	}
}

// TestServeHelperProcess is the service in a process of its own.
func TestServeHelperProcess(t *testing.T) {
	socket := os.Getenv("FSERVER_TEST_SERVE_SOCKET")
	if socket == "" {
		return
	}
	if err := run([]string{"serve", "--socket", socket}, os.Stdout, os.Stderr); err != nil {
		os.Stderr.WriteString(err.Error() + "\n")
		os.Exit(1)
	}
	os.Exit(0)
}

type serveProcess struct {
	cmd    *exec.Cmd
	output bytes.Buffer
	done   chan error
}

func startServe(t *testing.T, socket string) *serveProcess {
	t.Helper()
	p := &serveProcess{cmd: exec.Command(os.Args[0], "-test.run=^TestServeHelperProcess$"), done: make(chan error, 1)}
	p.cmd.Env = append(os.Environ(), "FSERVER_TEST_SERVE_SOCKET="+socket)
	p.cmd.Stdout, p.cmd.Stderr = &p.output, &p.output
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.done <- p.cmd.Wait() }()
	t.Cleanup(func() {
		_ = p.cmd.Process.Kill()
		p.done <- <-p.done
	})
	return p
}

func (p *serveProcess) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-p.done:
		p.done <- err
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not exit")
		return nil
	}
}

func (p *serveProcess) healthy(t *testing.T, socket string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for healthcheck(socket) != nil {
		select {
		case err := <-p.done:
			p.done <- err
			t.Fatalf("serve exited: %v %s", err, p.output.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("serve did not become healthy")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// serveData points the environment at a fresh store and returns it with a short
// directory for sockets (Unix socket paths are limited to about 100 bytes).
func serveData(t *testing.T) (*store, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "data")
	t.Setenv("FSERVER_ROOT", root)
	t.Setenv("FSERVER_BASE_URL", "https://files.example.com")
	t.Setenv("FSERVER_TOKEN_FILE", filepath.Join(root, "credentials", "tokens.json"))
	s, err := newStore(root, "https://files.example.com")
	if err != nil {
		t.Fatal(err)
	}
	sockets, err := os.MkdirTemp("", "s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockets) })
	return s, sockets
}

func TestOneServePerDataDirectory(t *testing.T) {
	s, sockets := serveData(t)
	incoming := filepath.Join(s.root, "incoming")
	socket := filepath.Join(sockets, "a")

	planted := leftovers(t, s.staging, incoming)
	first := startServe(t, socket)
	first.healthy(t, socket)
	assertGone(t, planted)

	// Stand in for the first service's work in progress, old enough that the
	// age-based cleanup of a second service would take it too.
	live := leftovers(t, s.staging, incoming)
	old := time.Now().Add(-25 * time.Hour)
	for _, p := range live {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	for _, other := range []string{socket, filepath.Join(sockets, "b")} {
		second := startServe(t, other)
		if err := second.wait(t); err == nil {
			t.Fatal("a second service started")
		}
		out := second.output.String()
		if !strings.Contains(out, "another agent-fileserver service is using this data directory") || strings.Contains(out, s.root) {
			t.Fatalf("refusal: %q", out)
		}
		assertKept(t, live)
	}
	// The admin commands and the health check still work beside the lock.
	for _, args := range [][]string{
		{"token", "create", "--label", "test", "--account", "owner", "--days", "1"},
		{"token", "list"}, {"token", "revoke", "test"}, {"migrate-policies"}, {"healthcheck", "--socket", socket},
	} {
		var out, diagnostics bytes.Buffer
		if err := run(args, &out, &diagnostics); err != nil {
			t.Fatal(args, err)
		}
	}

	// A kill releases the lock and leaves a stale socket.
	if err := first.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	first.wait(t)
	third := startServe(t, socket)
	third.healthy(t, socket)
	assertGone(t, live)

	// So does an ordinary stop.
	if err := third.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := third.wait(t); err != nil {
		t.Fatal(err, third.output.String())
	}
	lock, err := lockDataDirectory(s)
	if err != nil {
		t.Fatal(err)
	}
	lock.Close()
}

// A service from before the lock holds none; its live socket still refuses the
// new one before anything is removed.
func TestServeKeepsFilesOfServiceWithoutLock(t *testing.T) {
	s, sockets := serveData(t)
	socket := filepath.Join(sockets, "a")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	live := leftovers(t, s.staging, filepath.Join(s.root, "incoming"))
	old := time.Now().Add(-25 * time.Hour)
	for _, p := range live {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	p := startServe(t, socket)
	if err := p.wait(t); err == nil || !strings.Contains(p.output.String(), "in use by a running service") {
		t.Fatal(err, p.output.String())
	}
	assertKept(t, live)
}

// After a power loss, startup deletes what is still in staging, so a release
// must be durably in public/ before a publish succeeds, and an update must keep
// the old bytes until the new selection is durable.
func TestActivationIsDurable(t *testing.T) {
	f := testAPI(t)
	s := f.a.s
	exists := func(p string) bool { _, err := os.Lstat(p); return err == nil }
	var synced []string
	s.syncDir = func(p string) error {
		if p == s.public && len(entries(t, s.public)) != 1 {
			t.Error("public/ synced before the release was there")
		}
		synced = append(synced, p)
		return syncDir(p)
	}
	v := publishAPI(t, f, `{}`, tarFixture{"index.html", 0, "one", nil})
	if n := len(synced); n < 2 || !slices.Equal(synced[n-2:], []string{s.manifests, s.public}) {
		t.Fatal("publish synced", synced)
	}

	container := filepath.Join(s.public, v.Token)
	first := filepath.Join(container, v.Token)
	if !exists(first) {
		first = filepath.Join(container, "index.html")
	}
	synced = nil
	s.syncDir = func(p string) error {
		if !exists(first) {
			t.Error("old bytes removed before the new selection was durable")
		}
		synced = append(synced, p)
		if p == s.manifests {
			return errors.New("disk failure")
		}
		return syncDir(p)
	}
	publishAPI(t, f, `{"token":"`+v.Token+`"}`, tarFixture{"index.html", 0, "two", nil})
	if n := len(synced); n < 4 || !strings.Contains(synced[n-4], "/.revisions/") || synced[n-1] != s.manifests || !exists(first) {
		t.Fatal("update synced", synced, exists(first))
	}

	// A publish that cannot be made durable is undone and reported.
	s.syncDir = func(p string) error {
		if p == s.public {
			return errors.New("disk failure")
		}
		return syncDir(p)
	}
	before := snapshot(t, s.manifests, s.policies)
	b, ct := uploadBody(t, []byte(`{}`), fixtureTar(t, tarFixture{"index.html", 0, "three", nil}))
	if w := f.do("POST", "/_api/v1/releases", b, ct, requestID()); w.Code != 500 || len(entries(t, s.public)) != 1 || snapshot(t, s.manifests, s.policies) != before {
		t.Fatal(w.Code, w.Body, entries(t, s.public))
	}
}

// The read-only modes let Caddy, another user, read a release, so they must be
// durable too. Copied files are synced with theirs; the rest is synced after it.
func TestFrozenModesAreDurable(t *testing.T) {
	f := testAPI(t)
	s := f.a.s
	synced := map[string]fs.FileMode{}
	s.syncDir = func(p string) error {
		if rel, ok := strings.CutPrefix(p, s.staging+"/"); ok {
			st, err := os.Lstat(p)
			if err != nil {
				t.Fatal(err)
			}
			_, name, _ := strings.Cut(rel, "/")
			synced[name] = st.Mode().Perm()
		}
		return syncDir(p)
	}
	big := strings.Repeat("compress me ", 500)
	publishAPI(t, f, `{"spa":true}`, tarFixture{"index.html", 0, big, nil}, tarFixture{"a/b/c.txt", 0, "x", nil})
	want := map[string]fs.FileMode{"": 0755, "a": 0555, "a/b": 0555, ".fserver-spa": 0444}
	if !maps.Equal(synced, want) {
		t.Fatalf("synced %v, want %v", synced, want)
	}
}

// Syncing many directories is slow, so a cancelled publish must stop there.
func TestFreezeStopsWhenCancelled(t *testing.T) {
	s := testStore(t)
	source := t.TempDir()
	for _, d := range []string{"a", "b", "c", "d"} {
		if err := os.Mkdir(filepath.Join(source, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(source, "index.html"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	synced := 0
	s.syncDir = func(string) error { synced++; cancel(); return nil }
	if _, err := s.stageRelease(ctx, source, false); !errors.Is(err, context.Canceled) || synced != 1 {
		t.Fatalf("%d directories synced, %v", synced, err)
	}
	if left, err := os.ReadDir(s.staging); err != nil || len(left) != 0 {
		t.Fatal("staging not cleaned", left, err)
	}
}
