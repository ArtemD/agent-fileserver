package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var (
	longPage  = "<!doctype html><title>t</title><body>" + strings.Repeat("<p>hello comments</p>", 200) + "</body></html>"
	longAsset = strings.Repeat("console.log('a long asset');\n", 200)
)

func boolPtr(b bool) *bool { return &b }

func testPolicies(t *testing.T) (protected, public accessPolicy) {
	t.Helper()
	protected, err := makeAccessPolicy("test-password")
	if err != nil {
		t.Fatal(err)
	}
	public, err = makeAccessPolicy("")
	if err != nil {
		t.Fatal(err)
	}
	return protected, public
}

func siteDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(sourceDir(t), "site")
	for name, data := range files {
		put(t, dir, name, []byte(data))
	}
	return dir
}

func publishSite(t *testing.T, s *store, o releaseOptions, files map[string]string) manifest {
	t.Helper()
	m, _, err := s.publishRelease(context.Background(), siteDir(t, files), o)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func info(t *testing.T, s *store, token string) manifest {
	t.Helper()
	m, err := s.info(token)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func gunzipFile(t *testing.T, path string) string {
	t.Helper()
	z, err := gzip.NewReader(strings.NewReader(read(t, path)))
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// dataState is every name, mode and byte of the data directory outside staging,
// which callers check is empty.
func dataState(t *testing.T, s *store) string {
	t.Helper()
	var out strings.Builder
	err := filepath.WalkDir(s.root, func(p string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.Name() == ".publish.lock" {
			return nil
		}
		if p == s.staging {
			return filepath.SkipDir
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		fmt.Fprintf(&out, "%s %s", strings.TrimPrefix(p, s.root), st.Mode())
		if st.Mode().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			fmt.Fprintf(&out, " %x", sha256.Sum256(b))
		}
		out.WriteByte('\n')
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// views lists every view directory below public, relative to it.
func views(t *testing.T, s *store) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(s.public, func(p string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.IsDir() && filepath.Base(filepath.Dir(p)) == ".views" {
			rel, _ := filepath.Rel(s.public, p)
			found = append(found, rel)
			return filepath.SkipDir
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// consistent asserts the one state a release may be in: originals untouched and,
// with comments on, a complete frozen view of exactly them.
func consistent(t *testing.T, s *store, token string) manifest {
	t.Helper()
	m := info(t, s, token)
	if m.Comments != (m.View != "") {
		t.Fatalf("comments %t with view %q", m.Comments, m.View)
	}
	root := s.releaseDir(m)
	served := filepath.Join(s.public, m.servedRoot(), token)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.Name() == ".views" || d.Name() == ".revisions" {
			return filepath.SkipDir
		}
		rel, _ := filepath.Rel(root, p)
		st, err := os.Lstat(filepath.Join(served, rel))
		ext := filepath.Ext(rel)
		_, sibling := os.Lstat(strings.TrimSuffix(p, ext))
		page := isHTML(strings.TrimSuffix(rel, ext)) && (ext == ".gz" || ext == ".br") && sibling == nil
		if err != nil {
			// A sidecar is only kept when it is smaller.
			if page {
				return nil
			}
			return err
		}
		orig, err := d.Info()
		if err != nil {
			return err
		}
		if st.Mode().Perm() != orig.Mode().Perm() && rel != "." {
			t.Errorf("%s: mode %s, original %s", rel, st.Mode(), orig.Mode())
		}
		if d.IsDir() {
			return nil
		}
		if orig.Mode().Perm() != 0444 {
			t.Errorf("%s: original mode %s", rel, orig.Mode())
		}
		switch {
		case !m.Comments:
		case isHTML(rel):
			want := read(t, p)
			if !wideBOM([]byte(want)) {
				if strings.Contains(strings.ToLower(want), "<base ") {
					want += commentLoader
				} else {
					want += commentTag
				}
			}
			if got := read(t, filepath.Join(served, rel)); got != want {
				t.Errorf("%s: served %q", rel, got)
			}
		case page:
			if os.SameFile(st, orig) && !wideBOM([]byte(read(t, strings.TrimSuffix(p, ext)))) {
				t.Errorf("%s: sidecar of a tagged page is the original's", rel)
			}
		default:
			if !os.SameFile(st, orig) {
				t.Errorf("%s: not a hard link", rel)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if m.Comments {
		for _, dir := range []string{filepath.Join(root, ".views"), filepath.Join(root, ".views", m.View), served} {
			if st, err := os.Lstat(dir); err != nil || st.Mode().Perm() != 0555 {
				t.Errorf("view directory not frozen: %v %v", st, err)
			}
		}
	}
	return m
}

func TestCommentsPublishMatrix(t *testing.T) {
	protected, public := testPolicies(t)
	choices := map[string]*bool{"keep": nil, "on": boolPtr(true), "off": boolPtr(false)}
	files := map[string]string{"index.html": longPage, "a.js": longAsset}
	for name, choice := range choices {
		for policyName, policy := range map[string]accessPolicy{"protected": protected, "public": public} {
			t.Run("new/"+policyName+"/"+name, func(t *testing.T) {
				s := testStore(t)
				m, _, err := s.publishRelease(context.Background(), siteDir(t, files), releaseOptions{Policy: &policy, Comments: choice})
				on := choice != nil && *choice
				if on && !policy.Protected {
					if !errors.Is(err, errCommentsNeedPassword) {
						t.Fatalf("got %v", err)
					}
					requireFailureClean(t, s)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if m = consistent(t, s, m.Token); m.Comments != on || len(views(t, s)) != map[bool]int{true: 1}[on] {
					t.Fatalf("comments %t, views %v", m.Comments, views(t, s))
				}
				requireEmpty(t, s.staging)
			})
		}
		for _, was := range []bool{false, true} {
			// nil keeps the current policy.
			for policyName, next := range map[string]*accessPolicy{"keep": nil, "protected": &protected, "public": &public} {
				for currentName, current := range map[string]accessPolicy{"protected": protected, "public": public} {
					if was && !current.Protected {
						continue
					}
					t.Run(fmt.Sprintf("update/was=%t/%s/%s/%s", was, currentName, policyName, name), func(t *testing.T) {
						s := testStore(t)
						old := publishSite(t, s, releaseOptions{Policy: &current, Comments: &was}, files)
						before := dataState(t, s)
						m, _, err := s.publishRelease(context.Background(), siteDir(t, map[string]string{"index.html": "<p>new</p>", "b.js": "b"}),
							releaseOptions{Replace: old.Token, Policy: next, Comments: choice, KeepExpiry: true})
						want := was
						if choice != nil {
							want = *choice
						}
						effective := current
						if next != nil {
							effective = *next
						}
						if want && !effective.Protected {
							if !errors.Is(err, errCommentsNeedPassword) {
								t.Fatalf("got %v", err)
							}
							requireEmpty(t, s.staging)
							if after := dataState(t, s); after != before {
								t.Fatalf("a refusal changed data:\n%s\n%s", before, after)
							}
							return
						}
						if err != nil {
							t.Fatal(err)
						}
						m = consistent(t, s, m.Token)
						if m.Comments != want || m.View != "" && m.View == old.View {
							t.Fatalf("comments %t view %q, old %q", m.Comments, m.View, old.View)
						}
						if len(views(t, s)) != map[bool]int{true: 1}[want] {
							t.Fatalf("views %v", views(t, s))
						}
						requireEmpty(t, s.staging)
					})
				}
			}
		}
	}
}

func TestCommentsViewContents(t *testing.T) {
	protected, _ := testPolicies(t)
	s := testStore(t)
	utf16 := "\xff\xfe<\x00p\x00>\x00" + strings.Repeat("a\x00", 800)
	files := map[string]string{
		"index.html":           longPage,
		"UPPER.HTM":            "<p>upper</p>",
		"sub/page.html":        "<head><BASE href=\"https://elsewhere.example/\"></head>",
		"sub/basefont.html":    "<basefont size=2>",
		"frames.html":          "<FrameSet cols=\"*\"></frameset>",
		"csp.html":             "<meta content=\"default-src 'none'\" HTTP-EQUIV='Content-Security-Policy'>",
		"report.html":          "<meta http-equiv=\"Content-Security-Policy-Report-Only\" content=\"x\">",
		"late.html":            strings.Repeat("x", 64<<10+4096-4) + "<frameset>",
		"wide.html":            utf16,
		"a.js":                 longAsset,
		"data.txt":             "plain",
		"lone.html.gz":         "not a sidecar",
		"sub/deeper/image.png": "\x89PNG",
	}
	m := publishSite(t, s, releaseOptions{Policy: &protected, Comments: boolPtr(true), SPA: true}, files)
	m = consistent(t, s, m.Token)
	view := filepath.Join(s.public, m.servedRoot(), m.Token)
	if !strings.HasSuffix(view, filepath.Join(m.Token, ".views", m.View, m.Token)) || strings.HasPrefix(m.servedRoot(), "/") {
		t.Fatalf("served root %q", m.servedRoot())
	}
	if got := read(t, filepath.Join(view, "sub", "page.html")); strings.Contains(got, commentTag) || !strings.HasSuffix(got, commentLoader) {
		t.Fatalf("base page: %q", got)
	}
	if got := read(t, filepath.Join(view, "sub", "basefont.html")); !strings.HasSuffix(got, commentTag) {
		t.Fatalf("basefont page: %q", got)
	}
	if got := read(t, filepath.Join(view, "wide.html")); got != utf16 {
		t.Fatal("a UTF-16 page was changed")
	}
	if got := gunzipFile(t, filepath.Join(view, "index.html.gz")); got != longPage+commentTag {
		t.Fatalf("gz sidecar: %q", got)
	}
	if _, err := os.Stat(filepath.Join(view, "index.html.br")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(view, ".fserver-spa")); err != nil {
		t.Fatal(err)
	}
	want := []string{"csp.html", "frames.html", "late.html", "wide.html"}
	if got := s.uncommentable(context.Background(), m); !slices.Equal(got, want) {
		t.Fatalf("uncommentable %v", got)
	}
	off := m
	off.Comments = false
	if off.servedRoot() != off.contentRoot() || s.uncommentable(context.Background(), off) != nil {
		t.Fatal("comments off must serve and report nothing extra")
	}

	many := map[string]string{}
	for i := range 30 {
		many[fmt.Sprintf("f%02d.html", i)] = "<frameset>"
	}
	m = publishSite(t, s, releaseOptions{Policy: &protected, Comments: boolPtr(true)}, many)
	if got := s.uncommentable(context.Background(), m); len(got) != 20 || got[0] != "f00.html" || got[19] != "f19.html" {
		t.Fatalf("capped list %v", got)
	}
}

func TestCommentsSetOnAndOff(t *testing.T) {
	protected, _ := testPolicies(t)
	for _, revised := range []bool{false, true} {
		t.Run(fmt.Sprintf("revision=%t", revised), func(t *testing.T) {
			s := testStore(t)
			files := map[string]string{"index.html": longPage, "sub/a.js": longAsset}
			m := publishSite(t, s, releaseOptions{Policy: &protected}, files)
			if revised {
				m = publishSite(t, s, releaseOptions{Replace: m.Token, KeepExpiry: true}, files)
			}
			original := dataState(t, s)

			// Off when already off changes nothing.
			if _, err := s.setComments(context.Background(), m.Token, "", false); err != nil || dataState(t, s) != original {
				t.Fatalf("off twice: %v", err)
			}
			on, err := s.setComments(context.Background(), m.Token, "", true)
			if err != nil || !on.Comments || on.Revision != m.Revision {
				t.Fatalf("on: %+v %v", on, err)
			}
			consistent(t, s, m.Token)
			requireEmpty(t, s.staging)
			state := dataState(t, s)
			if again, err := s.setComments(context.Background(), m.Token, "", true); err != nil || again.View != on.View || dataState(t, s) != state {
				t.Fatalf("on twice: %v", err)
			}
			off, err := s.setComments(context.Background(), m.Token, "", false)
			if err != nil || off.Comments || off.View != "" {
				t.Fatalf("off: %+v %v", off, err)
			}
			consistent(t, s, m.Token)
			if got := dataState(t, s); got != original {
				t.Fatalf("off did not restore the release:\n%s\n%s", original, got)
			}
			again, err := s.setComments(context.Background(), m.Token, "", true)
			if err != nil || again.View == on.View {
				t.Fatalf("view name reused: %v", err)
			}
			if _, err = s.deleteRelease(m.Token); err != nil {
				t.Fatal(err)
			}
			requireFailureClean(t, s)
		})
	}
}

func TestCommentsDownloadsReturnOriginals(t *testing.T) {
	protected, _ := testPolicies(t)
	f := testAPI(t)
	for _, single := range []bool{false, true} {
		source := siteDir(t, map[string]string{"index.html": longPage, "a.js": longAsset})
		if single {
			source = filepath.Join(source, "index.html")
		}
		m, _, err := f.a.s.publishRelease(context.Background(), source, releaseOptions{Policy: &protected, Comments: boolPtr(true)})
		if err != nil {
			t.Fatal(err)
		}
		consistent(t, f.a.s, m.Token)
		w := httptest.NewRecorder()
		f.a.download(w, httptest.NewRequest("GET", "/", nil), "test", m)
		if w.Code != 200 {
			t.Fatalf("download: %d %s", w.Code, w.Body)
		}
		if single {
			if w.Body.String() != longPage {
				t.Fatal("single-file download changed")
			}
			continue
		}
		gz, err := gzip.NewReader(w.Body)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for tr := tar.NewReader(gz); ; {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if h.Typeflag != tar.TypeDir {
				b, _ := io.ReadAll(tr)
				got[h.Name] = string(b)
			}
		}
		if len(got) != 2 || got["site/index.html"] != longPage || got["site/a.js"] != longAsset {
			t.Fatalf("archive: %d entries", len(got))
		}
	}
}

func TestCommentsReservedName(t *testing.T) {
	protected, _ := testPolicies(t)
	s := testStore(t)
	for _, name := range []string{"_fserver-comments", "_fserver-comments/a.txt", "_FServer-Comments"} {
		for _, comments := range []bool{false, true} {
			_, _, err := s.publishRelease(context.Background(), siteDir(t, map[string]string{"index.html": "x", name: "y"}),
				releaseOptions{Policy: &protected, Comments: &comments})
			var refusal *sourceRefusal
			if !errors.As(err, &refusal) || !strings.Contains(refusal.reason, "reserved") {
				t.Fatalf("%s: %v", name, err)
			}
		}
	}
	single := put(t, sourceDir(t), "_fserver-comments", []byte("x"))
	var refusal *sourceRefusal
	if _, _, err := s.publishRelease(context.Background(), single, releaseOptions{Policy: &protected}); !errors.As(err, &refusal) {
		t.Fatalf("single file: %v", err)
	}
	requireFailureClean(t, s)
	// Only the top level is reserved.
	m := publishSite(t, s, releaseOptions{Policy: &protected}, map[string]string{"sub/_fserver-comments": "y"})

	// An older release can hold the name already.
	dir := s.releaseDir(m)
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	put(t, dir, "_fserver-comments", []byte("old"))
	if err := os.Chmod(dir, 0555); err != nil {
		t.Fatal(err)
	}
	before := dataState(t, s)
	if _, err := s.setComments(context.Background(), m.Token, "", true); !errors.Is(err, errCommentsName) || dataState(t, s) != before {
		t.Fatalf("got %v", err)
	}
}

func TestCommentsRefusalsChangeNothing(t *testing.T) {
	protected, public := testPolicies(t)
	s := testStore(t)
	files := map[string]string{"index.html": longPage}
	open := publishSite(t, s, releaseOptions{Policy: &public}, files)
	off := publishSite(t, s, releaseOptions{Policy: &protected}, files)
	on := publishSite(t, s, releaseOptions{Policy: &protected, Comments: boolPtr(true)}, files)
	past := time.Now().Add(-time.Hour)
	expired := publishSite(t, s, releaseOptions{Policy: &protected, ExpiresAt: &past}, files)
	before := dataState(t, s)
	set := func(token, account string, value bool) error {
		_, err := s.setComments(context.Background(), token, account, value)
		return err
	}
	update := func(token string, o releaseOptions) error {
		o.Replace = token
		_, _, err := s.publishRelease(context.Background(), siteDir(t, files), o)
		return err
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, c := range map[string]struct{ got, want error }{
		"no password":            {set(open.Token, "", true), errCommentsNeedPassword},
		"another account on":     {set(off.Token, "other", true), errNotOwner},
		"another account off":    {set(on.Token, "other", false), errNotOwner},
		"expired on":             {set(expired.Token, "", true), errNotActive},
		"expired off":            {set(expired.Token, "", false), errNotActive},
		"unknown":                {set(strings.Repeat("a", 22), "", true), errNotActive},
		"cancelled":              {func() error { _, err := s.setComments(cancelled, off.Token, "", true); return err }(), context.Canceled},
		"remove password":        {s.setPolicy(on.Token, public), errCommentsPassword},
		"update other account":   {update(on.Token, releaseOptions{Owner: "other", KeepExpiry: true}), errNotOwner},
		"update expired keeping": {update(expired.Token, releaseOptions{Comments: boolPtr(true), KeepExpiry: true}), errNotActive},
	} {
		if !errors.Is(c.got, c.want) {
			t.Errorf("%s: %v, want %v", name, c.got, c.want)
		}
	}
	requireEmpty(t, s.staging)
	if got := dataState(t, s); got != before {
		t.Fatalf("a refusal changed data:\n%s\n%s", before, got)
	}
	// Removing the password works once comments are off.
	if err := set(on.Token, "", false); err != nil {
		t.Fatal(err)
	}
	if err := s.setPolicy(on.Token, public); err != nil {
		t.Fatal(err)
	}
}

// A release with comments on and no password can only be damage: it serves
// nothing, and migration does not turn it into a public one.
func TestCommentsFailClosedWithoutPassword(t *testing.T) {
	protected, public := testPolicies(t)
	f := testAPI(t)
	s := f.a.s
	files := map[string]string{"index.html": "x", "a.txt": "a"}
	m := publishSite(t, s, releaseOptions{Policy: &protected, Comments: boolPtr(true)}, files)
	legacy := publishSite(t, s, releaseOptions{Policy: &public}, files)
	policy := filepath.Join(s.policies, m.Token+".json")
	if err := writePrivateJSON(policy, public); err != nil {
		t.Fatal(err)
	}
	if w := authorizeStatus(f, m.Token); w.Code != 404 || w.Header().Get("X-Fserver-Content-Root") != "" {
		t.Fatalf("authorize: %d %s", w.Code, w.Header())
	}
	for _, token := range []string{m.Token, legacy.Token} {
		if err := os.Remove(filepath.Join(s.policies, token+".json")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.migratePolicies(); !errors.Is(err, errCommentsPassword) {
		t.Fatalf("migrate: %v", err)
	}
	if _, err := os.Stat(policy); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("migration wrote a policy: %v", err)
	}
	if p, err := s.policy(legacy.Token); err != nil || p.Protected {
		t.Fatalf("other releases must still migrate: %v", err)
	}
}

func TestCommentsAuthorizeSelectsServedRoot(t *testing.T) {
	protected, _ := testPolicies(t)
	f := testAPI(t)
	m := publishSite(t, f.a.s, releaseOptions{Policy: &protected, Comments: boolPtr(true)}, map[string]string{"a.txt": "a"})
	r := httptest.NewRequest("GET", "/_internal/authorize", nil)
	r.Header.Set("X-Forwarded-Uri", "/"+m.Token+"/a.txt")
	r.Header.Set("X-Fserver-Client-IP", "192.0.2.99")
	r.SetBasicAuth("viewer", "test-password")
	w := httptest.NewRecorder()
	f.a.ServeHTTP(w, r)
	if w.Code != 204 || w.Header().Get("X-Fserver-Content-Root") != m.Token+"/.views/"+m.View {
		t.Fatalf("authorize: %d %q", w.Code, w.Header().Get("X-Fserver-Content-Root"))
	}
}

func TestCommentsViewNameNeverLeaves(t *testing.T) {
	protected, _ := testPolicies(t)
	f := testAPI(t)
	m := publishSite(t, f.a.s, releaseOptions{Policy: &protected, Comments: boolPtr(true)}, map[string]string{"a.txt": "a"})
	view := releaseViewOf(m, protected, time.Now())
	for _, v := range []releaseView{view, view.stored()} {
		raw, err := json.Marshal(v)
		if err != nil || strings.Contains(string(raw), m.View) || strings.Contains(string(raw), `"view"`) {
			t.Fatalf("view leaked: %s %v", raw, err)
		}
	}
	if !view.Comments || view.stored().Comments {
		t.Fatal("the choice is shown in responses and left out of records")
	}
	for tool, args := range map[string]map[string]any{"release_info": {"token": m.Token}, "list_releases": {}} {
		if raw := mcpTool(t, f, tool, args, false); strings.Contains(string(raw), m.View) {
			t.Fatalf("%s leaked the view: %s", tool, raw)
		}
	}
}

func TestCommentsDamagedViewIsRefused(t *testing.T) {
	protected, _ := testPolicies(t)
	s := testStore(t)
	m := publishSite(t, s, releaseOptions{Policy: &protected, Comments: boolPtr(true)}, map[string]string{"a.txt": "a"})
	selected := func(view string) manifest {
		damaged := m
		damaged.View = view
		if err := s.writeManifest(damaged); err != nil {
			t.Fatal(err)
		}
		return damaged
	}
	// A name that is not one is a damaged manifest.
	selected("../..")
	if _, err := s.info(m.Token); err == nil {
		t.Error("a path was accepted")
	}
	// A missing or linked copy is not served, and the release stays readable.
	bad := func(what, view string) {
		if damaged := selected(view); s.copyIntact(damaged) {
			t.Errorf("%s was accepted for serving", what)
		}
		if _, err := s.info(m.Token); err != nil {
			t.Errorf("%s makes the release unreadable: %v", what, err)
		}
	}
	bad("a missing view", strings.Repeat("a", 22))
	views := filepath.Join(s.releaseDir(m), ".views")
	if err := os.Chmod(views, 0755); err != nil {
		t.Fatal(err)
	}
	link := strings.Repeat("b", 22)
	if err := os.Symlink(m.View, filepath.Join(views, link)); err != nil {
		t.Fatal(err)
	}
	bad("a link", link)
}

func TestCommentsKeepDiskReserve(t *testing.T) {
	protected, _ := testPolicies(t)
	f := testAPI(t)
	s := f.a.s
	files := map[string]string{"index.html": longPage}
	plain := publishSite(t, s, releaseOptions{Policy: &protected}, files)
	if s.minFree == 0 || s.minFree != f.a.cfg.MinFreeBytes {
		t.Fatal("the store must know the reserve from the start")
	}
	s.minFree = 1 << 62
	before := dataState(t, s)
	if _, err := s.setComments(context.Background(), plain.Token, "", true); !errors.Is(err, errCommentsSpace) {
		t.Fatalf("set: %v", err)
	}
	for _, o := range []releaseOptions{{Policy: &protected, Comments: boolPtr(true)}, {Replace: plain.Token, Comments: boolPtr(true), KeepExpiry: true}} {
		if _, _, err := s.publishRelease(context.Background(), siteDir(t, files), o); !errors.Is(err, errCommentsSpace) {
			t.Fatalf("publish: %v", err)
		}
	}
	requireEmpty(t, s.staging)
	if got := dataState(t, s); got != before {
		t.Fatalf("a refusal changed data:\n%s\n%s", before, got)
	}
}

// duringBuild runs fn once, the first time a view in staging is made durable:
// after the snapshot and before the lock that installs it.
func duringBuild(s *store, fn func()) {
	fired := false
	s.syncDir = func(path string) error {
		rel, err := filepath.Rel(s.staging, path)
		if !fired && err == nil && !strings.HasPrefix(rel, "..") && strings.Count(rel, string(filepath.Separator)) >= 2 {
			// Set first: fn publishes through the same hook.
			fired = true
			fn()
		}
		return syncDir(path)
	}
}

func TestCommentsRacesWithChanges(t *testing.T) {
	protected, public := testPolicies(t)
	files := map[string]string{"sub/index.html": longPage}
	newFiles := map[string]string{"sub/index.html": "<p>new</p>"}
	later := time.Now().Add(48 * time.Hour)
	for name, c := range map[string]struct {
		change func(*testing.T, *store, string)
		want   error
	}{
		"update": {func(t *testing.T, s *store, token string) {
			publishSite(t, s, releaseOptions{Replace: token, KeepExpiry: true}, newFiles)
		}, errCommentsBusy},
		"expiry": {func(t *testing.T, s *store, token string) {
			if _, err := s.setExpiry(token, &later); err != nil {
				t.Fatal(err)
			}
		}, errCommentsBusy},
		"password removed": {func(t *testing.T, s *store, token string) {
			if err := s.setPolicy(token, public); err != nil {
				t.Fatal(err)
			}
		}, errCommentsBusy},
		"delete": {func(t *testing.T, s *store, token string) {
			if _, err := s.deleteRelease(token); err != nil {
				t.Fatal(err)
			}
		}, errNotActive},
		"the same call": {func(t *testing.T, s *store, token string) {
			if _, err := s.setComments(context.Background(), token, "", true); err != nil {
				t.Fatal(err)
			}
		}, nil},
	} {
		t.Run("set/"+name, func(t *testing.T) {
			s := testStore(t)
			m := publishSite(t, s, releaseOptions{Policy: &protected}, files)
			after := ""
			duringBuild(s, func() {
				c.change(t, s, m.Token)
				after = dataState(t, s)
			})
			_, err := s.setComments(context.Background(), m.Token, "", true)
			if !errors.Is(err, c.want) || after == "" {
				t.Fatalf("got %v, want %v", err, c.want)
			}
			requireEmpty(t, s.staging)
			switch name {
			case "delete":
				requireFailureClean(t, s)
			case "the same call":
				consistent(t, s, m.Token)
				if len(views(t, s)) != 1 {
					t.Fatalf("views %v", views(t, s))
				}
			default:
				// The other change stands, and nothing of this one.
				if len(views(t, s)) != 0 || consistent(t, s, m.Token).Comments {
					t.Fatalf("views %v", views(t, s))
				}
			}
		})
	}
	for _, was := range []bool{false, true} {
		t.Run(fmt.Sprintf("update/was=%t", was), func(t *testing.T) {
			s := testStore(t)
			m := publishSite(t, s, releaseOptions{Policy: &protected, Comments: &was}, files)
			// Turning off during the update's build comes after its snapshot.
			// Turning on during its first freeze comes before it.
			fired, after := false, ""
			s.syncDir = func(path string) error {
				if !fired && strings.HasPrefix(path, s.staging) && (!was || strings.Contains(path, ".views")) {
					fired = true
					if _, err := s.setComments(context.Background(), m.Token, "", !was); err != nil {
						t.Fatal(err)
					}
					after = dataState(t, s)
				}
				return syncDir(path)
			}
			_, _, err := s.publishRelease(context.Background(), siteDir(t, newFiles), releaseOptions{Replace: m.Token, KeepExpiry: true})
			if !was {
				// The change came before the snapshot, which therefore saw it.
				if err != nil || !consistent(t, s, m.Token).Comments {
					t.Fatalf("update: %v", err)
				}
				return
			}
			if !errors.Is(err, errCommentsBusy) || dataState(t, s) != after {
				t.Fatalf("update: %v", err)
			}
			requireEmpty(t, s.staging)
		})
	}
	// Turned on between an update's snapshot and its lock: there is no view to
	// install. BeforeActivate must not have run.
	t.Run("update/choice changed", func(t *testing.T) {
		s := testStore(t)
		m := publishSite(t, s, releaseOptions{Policy: &protected}, files)
		on, err := s.setComments(context.Background(), m.Token, "", true)
		if err != nil {
			t.Fatal(err)
		}
		r, err := s.stageRelease(context.Background(), siteDir(t, newFiles), false)
		if err != nil {
			t.Fatal(err)
		}
		defer removeStage(r.dir)
		before := dataState(t, s)
		unlock, err := s.lock()
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		_, err = s.replaceLocked(context.Background(), r, releaseOptions{Replace: on.Token, KeepExpiry: true,
			BeforeActivate: func() error { t.Error("intent recorded"); return nil }})
		if !errors.Is(err, errCommentsBusy) || dataState(t, s) != before {
			t.Fatalf("got %v", err)
		}
	})
}

func TestCommentsConcurrentChanges(t *testing.T) {
	protected, _ := testPolicies(t)
	s := testStore(t)
	files := map[string]string{"index.html": longPage, "a.js": longAsset}
	m := publishSite(t, s, releaseOptions{Policy: &protected}, files)
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 8 {
				var err error
				if i == 0 {
					_, _, err = s.publishRelease(context.Background(), siteDir(t, files), releaseOptions{Replace: m.Token, KeepExpiry: true})
				} else {
					_, err = s.setComments(context.Background(), m.Token, "", (i+j)%2 == 0)
				}
				if err != nil && !errors.Is(err, errCommentsBusy) {
					t.Errorf("%d/%d: %v", i, j, err)
				}
			}
		}()
	}
	wg.Wait()
	consistent(t, s, m.Token)
	requireEmpty(t, s.staging)
	removeViewLeftovers(s)
	if n := len(views(t, s)); n > 1 {
		t.Fatalf("views %v", views(t, s))
	}
}

// Every directory sync of every operation fails once, in turn. The release is
// then in the old or the new state, never between.
func TestCommentsSyncFailures(t *testing.T) {
	protected, _ := testPolicies(t)
	files := map[string]string{"index.html": longPage, "sub/a.js": longAsset}
	newFiles := map[string]string{"index.html": "<p>new</p>"}
	ops := map[string]struct {
		was bool
		run func(*testing.T, *store, string) error
	}{
		"set on": {false, func(_ *testing.T, s *store, token string) error {
			_, err := s.setComments(context.Background(), token, "", true)
			return err
		}},
		"set off": {true, func(_ *testing.T, s *store, token string) error {
			_, err := s.setComments(context.Background(), token, "", false)
			return err
		}},
		"update": {true, func(t *testing.T, s *store, token string) error {
			_, _, err := s.publishRelease(context.Background(), siteDir(t, newFiles), releaseOptions{Replace: token, KeepExpiry: true})
			return err
		}},
		"new": {false, func(t *testing.T, s *store, _ string) error {
			_, _, err := s.publishRelease(context.Background(), siteDir(t, files), releaseOptions{Policy: &protected, Comments: boolPtr(true)})
			return err
		}},
	}
	for name, op := range ops {
		t.Run(name, func(t *testing.T) {
			for k := 1; ; k++ {
				s := testStore(t)
				m := publishSite(t, s, releaseOptions{Policy: &protected, Comments: &op.was}, files)
				calls, failed := 0, false
				s.syncDir = func(path string) error {
					if calls++; calls == k {
						failed = true
						return errors.New("injected sync failure")
					}
					return syncDir(path)
				}
				err := op.run(t, s, m.Token)
				s.syncDir = syncDir
				if !failed {
					if err != nil || k == 1 {
						t.Fatalf("%d syncs: %v", calls, err)
					}
					return
				}
				releases, unreadable := func() ([]manifest, []string) {
					unlock, err := s.lock()
					if err != nil {
						t.Fatal(err)
					}
					defer unlock()
					r, u, err := s.scanLocked()
					if err != nil {
						t.Fatal(err)
					}
					return r, u
				}()
				if len(unreadable) != 0 {
					t.Fatalf("sync %d left unreadable releases", k)
				}
				removeLeftovers(s, t.TempDir())
				for _, r := range releases {
					consistent(t, s, r.Token)
				}
				on := 0
				for _, r := range releases {
					if info(t, s, r.Token).Comments {
						on++
					}
				}
				if len(views(t, s)) != on {
					t.Fatalf("sync %d: %d releases with comments, views %v", k, on, views(t, s))
				}
				requireEmpty(t, s.staging)
				if t.Failed() {
					t.Fatalf("at sync %d (%v)", k, err)
				}
			}
		})
	}
}

func TestCommentsWriteAndRenameFailures(t *testing.T) {
	protected, _ := testPolicies(t)
	files := map[string]string{"index.html": longPage}
	t.Run("manifest write", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("directory modes do not bind root")
		}
		for _, was := range []bool{false, true} {
			s := testStore(t)
			m := publishSite(t, s, releaseOptions{Policy: &protected, Comments: &was}, files)
			if err := os.Chmod(s.manifests, 0500); err != nil {
				t.Fatal(err)
			}
			_, setErr := s.setComments(context.Background(), m.Token, "", !was)
			_, _, updateErr := s.publishRelease(context.Background(), siteDir(t, files), releaseOptions{Replace: m.Token, KeepExpiry: true})
			_, _, newErr := s.publishRelease(context.Background(), siteDir(t, files), releaseOptions{Policy: &protected, Comments: boolPtr(true)})
			if err := os.Chmod(s.manifests, 0700); err != nil {
				t.Fatal(err)
			}
			if setErr == nil || updateErr == nil || newErr == nil {
				t.Fatalf("was=%t: %v, %v, %v", was, setErr, updateErr, newErr)
			}
			// The update leaves an empty .revisions, as it did before comments.
			removeViewLeftovers(s)
			if got := info(t, s, m.Token); got.View != m.View || got.Comments != was || len(views(t, s)) != map[bool]int{true: 1}[was] {
				t.Fatalf("was=%t: %+v, views %v", was, got, views(t, s))
			}
			consistent(t, s, m.Token)
			requireEmpty(t, s.staging)
		}
	})
	t.Run("install", func(t *testing.T) {
		s := testStore(t)
		m := publishSite(t, s, releaseOptions{Policy: &protected}, files)
		// Something in the way of the views directory, placed during the build.
		blocked := filepath.Join(s.releaseDir(m), ".views")
		s.syncDir = func(path string) error {
			if strings.HasPrefix(path, s.staging) {
				if err := errors.Join(os.Chmod(s.releaseDir(m), 0755), os.WriteFile(blocked, nil, 0444), os.Chmod(s.releaseDir(m), 0555)); err != nil && !errors.Is(err, fs.ErrPermission) {
					t.Fatal(err)
				}
			}
			return syncDir(path)
		}
		if _, err := s.setComments(context.Background(), m.Token, "", true); err == nil {
			t.Fatal("installed over a file")
		}
		if got := info(t, s, m.Token); got.Comments || got.View != "" {
			t.Fatalf("manifest changed: %+v", got)
		}
		if st, err := os.Stat(s.releaseDir(m)); err != nil || st.Mode().Perm() != 0555 {
			t.Fatalf("not frozen: %v", err)
		}
		requireEmpty(t, s.staging)
	})
}

func TestCommentsRestartRemovesUnselectedViews(t *testing.T) {
	protected, _ := testPolicies(t)
	s := testStore(t)
	files := map[string]string{"index.html": longPage}
	on := publishSite(t, s, releaseOptions{Policy: &protected, Comments: boolPtr(true)}, files)
	off := publishSite(t, s, releaseOptions{Policy: &protected}, files)
	revised := publishSite(t, s, releaseOptions{Policy: &protected}, files)
	revised = publishSite(t, s, releaseOptions{Replace: revised.Token, Comments: boolPtr(true), KeepExpiry: true}, files)
	thaw := func(dirs ...string) {
		for _, d := range dirs {
			if err := os.Chmod(d, 0755); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A crash between moving a view in and selecting it, or before removing it.
	orphan := func(tree string) string {
		view, err := newToken()
		if err != nil {
			t.Fatal(err)
		}
		thaw(tree)
		if _, err = os.Lstat(filepath.Join(tree, ".views")); err == nil {
			thaw(filepath.Join(tree, ".views"))
		}
		dir := filepath.Join(tree, ".views", view)
		put(t, dir, "x/index.html", []byte("orphan"))
		return dir
	}
	// The tree of a superseded revision that a crash kept.
	container := filepath.Join(s.public, revised.Token)
	thaw(container, filepath.Join(container, ".revisions"))
	stale := filepath.Join(container, ".revisions", strings.Repeat("c", 22), revised.Token)
	put(t, stale, "keep.txt", []byte("k"))
	gone := []string{orphan(s.releaseDir(on)), orphan(s.releaseDir(off)), orphan(s.releaseDir(revised)), orphan(stale)}
	// Not the server's names or types: left alone.
	kept := []string{
		filepath.Join(s.releaseDir(off), ".views", "not-a-view"),
		filepath.Join(s.releaseDir(off), ".views", strings.Repeat("f", 22)),
	}
	put(t, kept[0], "a", nil)
	put(t, filepath.Dir(kept[1]), filepath.Base(kept[1]), nil)

	removeLeftovers(s, t.TempDir())
	for _, dir := range gone {
		if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s remains: %v", dir, err)
		}
	}
	for _, path := range kept {
		if _, err := os.Lstat(path); err != nil {
			t.Error(err)
		}
	}
	consistent(t, s, on.Token)
	consistent(t, s, revised.Token)
	if read(t, filepath.Join(stale, "keep.txt")) != "k" {
		t.Fatal("removed more than views")
	}
	// An emptied .views goes too, and the tree is frozen again.
	if _, err := os.Lstat(filepath.Join(stale, ".views")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("empty .views remains: %v", err)
	}
	if st, err := os.Stat(stale); err != nil || st.Mode().Perm() != 0555 {
		t.Errorf("not frozen: %v", err)
	}
}

// Real Caddy with the repository routes, asking the real service to authorize.
func TestCaddyServesCommentedCopy(t *testing.T) {
	binary := os.Getenv("FSERVER_TEST_CADDY_BIN")
	if binary == "" {
		t.Skip("set FSERVER_TEST_CADDY_BIN to the pinned Caddy binary")
	}
	protected, _ := testPolicies(t)
	f := testAPI(t)
	s := f.a.s
	gate := httptest.NewServer(http.HandlerFunc(f.a.ServeHTTP))
	defer gate.Close()
	routes := read(t, "deploy/caddy/routes.caddy")
	dir := t.TempDir()
	addr := freeAddr(t)
	cfg := strings.NewReplacer("/srv/public", s.public, "unix//run/agent-fileserver-api/http.sock", strings.TrimPrefix(gate.URL, "http://"),
		"/var/log/agent-fileserver/access.json", filepath.Join(dir, "access.json")).Replace(routes)
	cf := put(t, dir, "Caddyfile", []byte("{\n admin off\n auto_https off\n}\nhttp://"+addr+" {\n"+cfg+"\n}\n"))
	logs := &lockedBuffer{}
	cmd := exec.Command(binary, "run", "--config", cf, "--adapter", "caddyfile")
	cmd.Env = append(os.Environ(), "HOME="+dir, "XDG_DATA_HOME="+dir, "XDG_CONFIG_HOME="+dir)
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Log(logs)
		}
	}()
	waitFor(t, "Caddy to start", func() bool {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			_ = conn.Close()
		}
		return err == nil
	})
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableCompression: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(path string, header ...string) (int, http.Header, string) {
		r, _ := http.NewRequest("GET", "http://"+addr+path, nil)
		r.SetBasicAuth("viewer", "test-password")
		for i := 0; i+1 < len(header); i += 2 {
			r.Header.Set(header[i], header[i+1])
		}
		res, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var body io.Reader = res.Body
		if res.Header.Get("Content-Encoding") == "gzip" {
			if body, err = gzip.NewReader(res.Body); err != nil {
				t.Fatal(err)
			}
		}
		b, err := io.ReadAll(body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, res.Header, string(b)
	}
	files := map[string]string{"index.html": longPage, "a.js": longAsset, "sub/index.html": "<p>sub</p>"}
	for _, revised := range []bool{false, true} {
		t.Run(fmt.Sprintf("revision=%t", revised), func(t *testing.T) {
			m := publishSite(t, s, releaseOptions{Policy: &protected, SPA: true}, files)
			if revised {
				m = publishSite(t, s, releaseOptions{Replace: m.Token, SPA: true, KeepExpiry: true}, files)
			}
			base := "/" + m.Token + "/"
			etags := map[string]string{}
			for _, encoding := range []string{"identity", "gzip", "br"} {
				_, h, body := get(base, "Accept-Encoding", encoding)
				etags[encoding] = h.Get("Etag")
				if encoding != "br" && body != longPage || h.Get("Etag") == "" {
					t.Fatalf("original %s: %q", encoding, body)
				}
			}
			on, err := s.setComments(context.Background(), m.Token, "", true)
			if err != nil {
				t.Fatal(err)
			}
			for path, want := range map[string]string{
				base:                    longPage + commentTag,
				base + "index.html":     longPage + commentTag,
				base + "sub/":           "<p>sub</p>" + commentTag,
				base + "client/route":   longPage + commentTag,
				base + "a.js":           longAsset,
				base + "sub/index.html": "<p>sub</p>" + commentTag,
			} {
				// Caddy redirects an explicit index.html to its directory.
				status, h, body := get(path)
				if status == 308 {
					continue
				}
				if status != 200 || body != want {
					t.Errorf("%s: %d %q", path, status, body)
				}
				if h.Get("Cache-Control") != "private, no-store" {
					t.Errorf("%s: cache %q", path, h.Get("Cache-Control"))
				}
			}
			_, h, body := get(base, "Accept-Encoding", "gzip")
			if h.Get("Content-Encoding") != "gzip" || body != longPage+commentTag {
				t.Errorf("gzip page: %q %q", h.Get("Content-Encoding"), body)
			}
			_, h, _ = get(base, "Accept-Encoding", "br")
			if h.Get("Content-Encoding") != "br" || h.Get("Etag") == etags["br"] {
				t.Errorf("br page: %v", h)
			}
			if _, h, body = get(base+"a.js", "Accept-Encoding", "gzip"); h.Get("Content-Encoding") != "gzip" || body != longAsset {
				t.Errorf("gzip asset: %v", h)
			}
			// A cached original must not validate against the changed page.
			for encoding, etag := range etags {
				status, h, _ := get(base, "Accept-Encoding", encoding, "If-None-Match", etag)
				if status != 200 || h.Get("Etag") == etag {
					t.Errorf("%s: old validator answered %d", encoding, status)
				}
			}
			for _, hidden := range []string{".views/", ".views/" + on.View + "/" + m.Token + "/index.html", ".fserver-spa"} {
				if status, _, _ := get(base + hidden); status != 404 {
					t.Errorf("%s: %d", hidden, status)
				}
			}
			if _, err = s.setComments(context.Background(), m.Token, "", false); err != nil {
				t.Fatal(err)
			}
			if status, _, body := get(base); status != 200 || body != longPage {
				t.Errorf("after off: %d %q", status, body)
			}
		})
	}
	t.Run("single file", func(t *testing.T) {
		m, _, err := s.publishRelease(context.Background(), put(t, sourceDir(t), "page.html", []byte("<p>one</p>")),
			releaseOptions{Policy: &protected, Comments: boolPtr(true)})
		if err != nil {
			t.Fatal(err)
		}
		if status, _, body := get("/" + m.Token + "/page.html"); status != 200 || body != "<p>one</p>"+commentTag {
			t.Errorf("%d %q", status, body)
		}
	})
}

// damageView removes the copy that the release serves, or with link puts a
// link to a directory outside in its place. It returns that directory's file.
func damageView(t *testing.T, s *store, m manifest, link bool) string {
	t.Helper()
	outside := t.TempDir()
	put(t, outside, "a.txt", []byte("outside"))
	view := filepath.Dir(s.viewDir(m))
	views := filepath.Dir(view)
	if err := errors.Join(os.Chmod(views, 0755), os.Chmod(view, 0755)); err != nil {
		t.Fatal(err)
	}
	removeStage(view)
	if link {
		if err := os.Symlink(outside, view); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(outside, "a.txt")
}

// A damaged copy is refused to visitors and stops nothing the owner does.
func TestCommentsDamagedCopyDoesNotBlockTheOwner(t *testing.T) {
	files := map[string]string{"index.html": longPage, "a.txt": "a"}
	for _, link := range []bool{false, true} {
		t.Run(fmt.Sprintf("link=%t", link), func(t *testing.T) {
			f := commentsAPI(t, false)
			s := f.a.s
			damaged := func() (releaseView, manifest, string) {
				v := commented(t, f)
				m := info(t, s, v.Token)
				outside := damageView(t, s, m, link)
				return v, m, outside
			}
			v, m, outside := damaged()

			// Visitors get 404, not the originals.
			r := httptest.NewRequest("GET", "/_internal/authorize", nil)
			r.Header.Set("X-Forwarded-Uri", "/"+v.Token+"/index.html")
			r.Header.Set("X-Fserver-Client-IP", "192.0.2.99")
			r.SetBasicAuth("viewer", visitorPassword)
			w := httptest.NewRecorder()
			f.a.ServeHTTP(w, r)
			if w.Code != 404 || w.Header().Get("X-Fserver-Content-Root") != "" {
				t.Fatalf("authorize: %d %s", w.Code, w.Header())
			}
			if _, _, unlock, ok := f.a.commentState(context.Background(), v.Token); ok {
				unlock()
				t.Fatal("comments served on a damaged copy")
			}
			var got releaseView
			if err := json.Unmarshal(mcpTool(t, f, "release_info", map[string]any{"token": v.Token}, false), &got); err != nil {
				t.Fatal(err)
			}
			if st := got.CommentsStatus; st == nil || !st.Enabled || st.Reason != commentsDamaged {
				t.Fatalf("status %+v", st)
			}
			if raw := mcpTool(t, f, "list_releases", map[string]any{}, false); strings.Contains(string(raw), "incomplete") || !strings.Contains(string(raw), v.Token) {
				t.Fatalf("list_releases %s", raw)
			}
			// It cannot be the front page, which would lead to that 404.
			if _, _, err := s.frontRelease(v.Token, time.Now()); !errors.Is(err, errFrontGone) {
				t.Fatalf("front page: %v", err)
			}

			// set_comments true builds a new copy.
			if _, err := s.setComments(context.Background(), v.Token, defaultAccount, true); err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.frontRelease(v.Token, time.Now()); err != nil {
				t.Fatalf("front page after the rebuild: %v", err)
			}
			if rebuilt := consistent(t, s, v.Token); rebuilt.View == m.View || !s.copyIntact(rebuilt) {
				t.Fatalf("not rebuilt: %+v", rebuilt)
			}
			requireEmpty(t, s.staging)
			keep := func(path string) {
				if read(t, path) != "outside" {
					t.Fatal("changed through a link")
				}
			}
			keep(outside)

			// Off, update and delete work.
			v, _, outside = damaged()
			if _, err := s.setComments(context.Background(), v.Token, defaultAccount, false); err != nil {
				t.Fatal(err)
			}
			consistent(t, s, v.Token)
			keep(outside)
			v, _, outside = damaged()
			publishSite(t, s, releaseOptions{Replace: v.Token, KeepExpiry: true}, files)
			consistent(t, s, v.Token)
			keep(outside)
			v, _, outside = damaged()
			if _, err := s.deleteRelease(v.Token); err != nil {
				t.Fatal(err)
			}
			keep(outside)

			// The expiry sweep deletes it.
			v, _, outside = damaged()
			past, choice := time.Now().Add(-time.Second), afterExpiryDelete
			if _, err := s.setExpiryConfirmed(v.Token, &past, &choice, nil); err != nil {
				t.Fatal(err)
			}
			if expired, unreadable, err := s.expiredReleases(time.Now()); err != nil || len(unreadable) != 0 || !slices.Contains(expired, v.Token) {
				t.Fatal(expired, unreadable, err)
			}
			if deleted, err := s.deleteExpired(v.Token, time.Now()); !deleted || err != nil {
				t.Fatal(deleted, err)
			}
			keep(outside)
			requireEmpty(t, s.staging)
		})
	}
}

// Turning comments off clears damage away, so that they can be turned on again.
func TestCommentsOffThenOnRepairsDamage(t *testing.T) {
	protected, _ := testPolicies(t)
	for _, place := range []string{"views", "view"} {
		for _, link := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s link=%t", place, link), func(t *testing.T) {
				s := testStore(t)
				m := publishSite(t, s, releaseOptions{Policy: &protected, Comments: boolPtr(true)}, map[string]string{"index.html": longPage})
				outside := damageView(t, s, m, false)
				root := s.releaseDir(m)
				views := filepath.Join(root, ".views")
				at, frozen := filepath.Join(views, m.View), views
				if place == "views" {
					at, frozen = views, root
					if err := errors.Join(os.Chmod(root, 0755), os.Remove(views)); err != nil {
						t.Fatal(err)
					}
				}
				var err error
				if link {
					err = os.Symlink(filepath.Dir(outside), at)
				} else {
					err = os.WriteFile(at, nil, 0444)
				}
				if err = errors.Join(err, os.Chmod(frozen, 0555)); err != nil {
					t.Fatal(err)
				}
				for _, on := range []bool{false, true} {
					if _, err := s.setComments(context.Background(), m.Token, defaultAccount, on); err != nil {
						t.Fatalf("on=%t: %v", on, err)
					}
					got := consistent(t, s, m.Token)
					if _, err := os.Lstat(views); on != (err == nil) || on && !s.copyIntact(got) {
						t.Fatalf("on=%t: %v %+v", on, err, got)
					}
				}
				if read(t, outside) != "outside" {
					t.Fatal("changed through a link")
				}
				requireEmpty(t, s.staging)
			})
		}
	}
}

// The start-up log names no release.
func TestCommentsDamagedCopyIsLoggedAtStart(t *testing.T) {
	protected, _ := testPolicies(t)
	s := testStore(t)
	m := publishSite(t, s, releaseOptions{Policy: &protected, Comments: boolPtr(true)}, map[string]string{"a.txt": "a"})
	publishSite(t, s, releaseOptions{Policy: &protected, Comments: boolPtr(true)}, map[string]string{"a.txt": "a"})
	damageView(t, s, m, false)
	lines := auditLines(t, func() { removeLeftovers(s, t.TempDir()) })
	if len(lines) != 1 || lines[0]["error"] != "damaged commented copy" || lines[0]["release"] != "" || lines[0]["operation"] != "recover" {
		t.Fatalf("log %v", lines)
	}
}

// Turning comments off moves the copy away under the lock and deletes it later.
func TestCommentsCopyIsDeletedAfterTheUnlock(t *testing.T) {
	protected, _ := testPolicies(t)
	s := testStore(t)
	m := publishSite(t, s, releaseOptions{Policy: &protected, Comments: boolPtr(true)}, map[string]string{"sub/a.txt": "a"})
	unlock, err := s.lock()
	if err != nil {
		t.Fatal(err)
	}
	off, drop, err := s.removeViewLocked(m)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	moved, err := filepath.Glob(filepath.Join(s.staging, "release-*", m.View, m.Token, "sub", "a.txt"))
	if err != nil || len(moved) != 1 || len(views(t, s)) != 0 || !stagingLeftover(filepath.Base(strings.Split(moved[0], "/"+m.View+"/")[0]), fs.ModeDir) {
		t.Fatalf("moved %v, views %v (%v)", moved, views(t, s), err)
	}
	drop()
	requireEmpty(t, s.staging)
	consistent(t, s, off.Token)
}

// Builds that run at once do not count the same free space twice.
func TestCommentsRunningBuildsShareTheReserve(t *testing.T) {
	s := testStore(t)
	s.minFree = 0
	var st syscall.Statfs_t
	if err := syscall.Statfs(s.staging, &st); err != nil {
		t.Fatal(err)
	}
	most := uint64(st.Bavail) * uint64(st.Bsize) / 4 * 3
	release, err := s.roomForView(most, 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.roomForView(most, 1); !errors.Is(err, errCommentsSpace) {
		t.Fatalf("second build: %v", err)
	}
	release()
	if release, err = s.roomForView(most, 1); err != nil {
		t.Fatal(err)
	}
	release()
	if st.Files > 0 {
		inodes := uint64(st.Ffree) / 4 * 3
		if release, err = s.roomForView(0, inodes); err != nil {
			t.Fatal(err)
		}
		if _, err := s.roomForView(0, inodes); !errors.Is(err, errCommentsSpace) {
			t.Fatalf("second build, inodes: %v", err)
		}
		release()
	}
}

// Every build gives its claim back, and the plan counts the copy's own
// directory, .views and its entries.
func TestCommentsBuildClaims(t *testing.T) {
	protected, _ := testPolicies(t)
	s := testStore(t)
	src := siteDir(t, map[string]string{"a.txt": "a"})
	_, size, inodes, err := viewPlan(context.Background(), src)
	if err != nil || size <= 2*4096 || inodes != 2 {
		t.Fatalf("plan: %d bytes, %d inodes, %v", size, inodes, err)
	}
	publishSite(t, s, releaseOptions{Policy: &protected, Comments: boolPtr(true)}, map[string]string{"index.html": "x"})
	// A destination that exists fails the build after the claim.
	if err := s.buildView(context.Background(), src, t.TempDir()); err == nil {
		t.Fatal("built over a directory")
	}
	if s.viewBytes != 0 || s.viewInodes != 0 {
		t.Fatalf("claims left: %d %d", s.viewBytes, s.viewInodes)
	}
}

func TestCommentsPageListStopsWhenCancelled(t *testing.T) {
	protected, _ := testPolicies(t)
	s := testStore(t)
	m := publishSite(t, s, releaseOptions{Policy: &protected, Comments: boolPtr(true)}, map[string]string{"a.html": "<frameset >"})
	ctx, cancel := context.WithCancel(context.Background())
	if len(s.uncommentable(ctx, m)) != 1 {
		t.Fatal("not listed")
	}
	cancel()
	if got := s.uncommentable(ctx, m); got != nil {
		t.Fatalf("listed after cancelling: %v", got)
	}
}
