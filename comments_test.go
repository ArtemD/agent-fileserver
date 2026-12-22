package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io/fs"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type commentFixture struct {
	t              *testing.T
	c              *commentStore
	dir, public    string
	token, another string
	version, now   time.Time
}

// commentID is a valid token that is easy to tell apart in a failure.
func commentID(n int) string { return fmt.Sprintf("id%020d", n) }

func newCommentFixture(t *testing.T) *commentFixture {
	t.Helper()
	root := t.TempDir()
	f := &commentFixture{
		t: t, dir: filepath.Join(root, "comments"), public: filepath.Join(root, "public"),
		token: "releaseAAAAAAAAAAAAAAA", another: "releaseBBBBBBBBBBBBBBB",
		version: time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC), now: time.Now(),
	}
	for _, token := range []string{f.token, f.another} {
		if err := os.MkdirAll(filepath.Join(f.public, token), 0700); err != nil {
			t.Fatal(err)
		}
	}
	f.reopen()
	return f
}

func (f *commentFixture) reopen() {
	f.t.Helper()
	c, err := newCommentStore(f.dir, f.public)
	if err != nil {
		f.t.Fatal(err)
	}
	f.c = c
}

func commentText(n int) commentInput {
	return commentInput{ID: commentID(n), Name: "Ada", Text: fmt.Sprintf("comment %d", n)}
}

func (f *commentFixture) add(in commentInput) comment {
	f.t.Helper()
	m, created, err := f.c.add(f.token, in, "visitor", f.version, f.now)
	if err != nil || !created {
		f.t.Fatalf("add %s: created=%v err=%v", in.ID, created, err)
	}
	return m
}

func (f *commentFixture) refused(in commentInput, want error) {
	f.t.Helper()
	if _, created, err := f.c.add(f.token, in, "visitor", f.version, f.now); !errors.Is(err, want) || created {
		f.t.Fatalf("add %s: created=%v err=%v, want %v", in.ID, created, err, want)
	}
}

func (f *commentFixture) list() ([]comment, string) {
	f.t.Helper()
	comments, etag, err := f.c.list(f.token)
	if err != nil {
		f.t.Fatal(err)
	}
	return comments, etag
}

func (f *commentFixture) shot(now time.Time) string {
	f.t.Helper()
	id, err := f.c.addScreenshot(f.token, testPNG(f.t, 4, 4), now)
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

// hasShot looks at the file: only a claimed screenshot is served.
func (f *commentFixture) hasShot(id string) bool {
	_, _, err := f.c.image(f.token, id)
	if err != nil && !errors.Is(err, errCommentNotFound) {
		f.t.Fatal(err)
	}
	return err == nil
}

// claim stores a comment that names a screenshot, without the store's checks.
func (f *commentFixture) claim(id string) {
	f.t.Helper()
	in := commentText(90)
	in.Screenshot = id
	if err := f.c.save(f.token, []comment{{commentInput: in, Author: "visitor", CreatedAt: f.now.UTC(), Version: f.version}}); err != nil {
		f.t.Fatal(err)
	}
}

func testImage(w, h int, noise bool) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	r := rand.NewChaCha8([32]byte{1})
	if noise {
		r.Read(img.Pix)
		for i := 3; i < len(img.Pix); i += 4 {
			img.Pix[i] = 255
		}
	}
	return img
}

func testPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, testImage(w, h, false)); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func testJPEG(t *testing.T, img image.Image, quality int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: quality}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func pngChunk(kind string, data []byte) []byte {
	out := binary.BigEndian.AppendUint32(nil, uint32(len(data)))
	body := append([]byte(kind), data...)
	return binary.BigEndian.AppendUint32(append(out, body...), crc32.ChecksumIEEE(body))
}

func jpegSegment(marker byte, data string) []byte {
	out := binary.BigEndian.AppendUint16([]byte{0xff, marker}, uint16(len(data)+2))
	return append(out, data...)
}

func TestCommentDecodeInput(t *testing.T) {
	in, err := decodeCommentInput([]byte(`{"id":"` + commentID(1) + `","name":"Ada","text":"a\r\nb\tc","page":"docs/a.html#/route",` +
		`"anchor":{"selector":"main > p","quote":"words","x":0,"y":1},"viewport":{"w":1,"h":20000},"screenshot":"` + commentID(2) + `"}`))
	if err != nil || in.Text != "a\nb\tc" || in.Anchor.Y != 1 || in.Viewport.H != 20000 {
		t.Fatalf("decode: %+v %v", in, err)
	}
	valid := func() commentInput {
		return commentInput{ID: commentID(1), Name: "Ada", Text: "hi", Anchor: &commentAnchor{}, Viewport: &commentViewport{W: 1, H: 1}}
	}
	for name, change := range map[string]func(*commentInput){
		"longest name":     func(in *commentInput) { in.Name = strings.Repeat("ä", 80) },
		"longest text":     func(in *commentInput) { in.Text = strings.Repeat("ä", 4000) },
		"longest page":     func(in *commentInput) { in.Page = strings.Repeat("a", 1024) },
		"longest selector": func(in *commentInput) { in.Anchor.Selector = strings.Repeat("a", 512) },
		"longest quote":    func(in *commentInput) { in.Anchor.Quote = strings.Repeat("ä", 200) },
		"dots in a name":   func(in *commentInput) { in.Page = "..a/b../...?q=1#/x" },
	} {
		in := valid()
		change(&in)
		if _, err := normalizeComment(in); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, change := range map[string]func(*commentInput){
		"short id":          func(in *commentInput) { in.ID = "abc" },
		"path id":           func(in *commentInput) { in.ID = "../../aaaaaaaaaaaaaaaa" },
		"bad parent":        func(in *commentInput) { in.Parent, in.Anchor, in.Viewport = "x", nil, nil },
		"own parent":        func(in *commentInput) { in.Parent, in.Anchor, in.Viewport = in.ID, nil, nil },
		"reply anchor":      func(in *commentInput) { in.Parent, in.Viewport = commentID(9), nil },
		"reply viewport":    func(in *commentInput) { in.Parent, in.Anchor = commentID(9), nil },
		"bad screenshot":    func(in *commentInput) { in.Screenshot = "x.png" },
		"no name":           func(in *commentInput) { in.Name = "" },
		"blank name":        func(in *commentInput) { in.Name = "  " },
		"long name":         func(in *commentInput) { in.Name = strings.Repeat("a", 81) },
		"name newline":      func(in *commentInput) { in.Name = "a\nb" },
		"name tab":          func(in *commentInput) { in.Name = "a\tb" },
		"name not UTF-8":    func(in *commentInput) { in.Name = "a\xff" },
		"blank text":        func(in *commentInput) { in.Text = " \n\t " },
		"long text":         func(in *commentInput) { in.Text = strings.Repeat("a", 4001) },
		"text NUL":          func(in *commentInput) { in.Text = "a\x00" },
		"text lone CR":      func(in *commentInput) { in.Text = "a\rb" },
		"text C1":           func(in *commentInput) { in.Text = "a\u0085" },
		"long page":         func(in *commentInput) { in.Page = strings.Repeat("a", 1025) },
		"absolute page":     func(in *commentInput) { in.Page = "/a" },
		"parent page":       func(in *commentInput) { in.Page = "a/../b" },
		"parent only":       func(in *commentInput) { in.Page = ".." },
		"parent with query": func(in *commentInput) { in.Page = "..?a" },
		"parent in route":   func(in *commentInput) { in.Page = "a#/.." },
		"encoded parent":    func(in *commentInput) { in.Page = "%2E./b" },
		"backslash":         func(in *commentInput) { in.Page = `a\b` },
		"page control":      func(in *commentInput) { in.Page = "a\nb" },
		"long selector":     func(in *commentInput) { in.Anchor.Selector = strings.Repeat("ä", 257) },
		"selector control":  func(in *commentInput) { in.Anchor.Selector = "a\n" },
		"long quote":        func(in *commentInput) { in.Anchor.Quote = strings.Repeat("a", 201) },
		"quote control":     func(in *commentInput) { in.Anchor.Quote = "a\t" },
		"x below":           func(in *commentInput) { in.Anchor.X = -0.1 },
		"y above":           func(in *commentInput) { in.Anchor.Y = 1.1 },
		"x not a number":    func(in *commentInput) { in.Anchor.X = math.NaN() },
		"y infinite":        func(in *commentInput) { in.Anchor.Y = math.Inf(1) },
		"no width":          func(in *commentInput) { in.Viewport.W = 0 },
		"tall viewport":     func(in *commentInput) { in.Viewport.H = 20001 },
	} {
		in := valid()
		change(&in)
		if _, err := normalizeComment(in); !errors.Is(err, errCommentInvalid) {
			t.Errorf("%s: accepted", name)
		}
	}
	base := `"id":"` + commentID(1) + `","name":"Ada","text":"hi"`
	for _, body := range []string{
		``, `null`, `[]`, `{`, `{` + base + `}{}`, `{` + base + `,"author":"agent"}`, `{` + base + `,"resolved":true}`,
		`{` + base + `,"Name":"Bob"}`, `{` + base + `,"name":"Bob"}`, `{` + base + `,"parent":null}`,
		`{` + base + `,"viewport":{"w":1.5,"h":1}}`, `{` + base + `,"anchor":{"x":0,"y":0,"z":1}}`, "{" + base + `,"page":"` + "\xff" + `"}`,
	} {
		if _, err := decodeCommentInput([]byte(body)); !errors.Is(err, errCommentInvalid) {
			t.Errorf("%q: %v", body, err)
		}
	}
}

func TestCommentAddListRetryAndRestart(t *testing.T) {
	f := newCommentFixture(t)
	empty, emptyTag := f.list()
	if empty == nil || len(empty) != 0 || !strings.HasPrefix(emptyTag, `"`) || f.c.open(f.token) != 0 {
		t.Fatalf("empty list: %#v %s", empty, emptyTag)
	}
	in := commentText(1)
	in.Text, in.Page = "one\r\ntwo <b>&", "a.html"
	in.Anchor, in.Viewport = &commentAnchor{Selector: "p", X: 0.25, Y: 0.5}, &commentViewport{W: 375, H: 812}
	first := f.add(in)
	in.Anchor.X = 1 // the store must not share the caller's memory
	if first.Text != "one\ntwo <b>&" || first.Anchor.X != 0.25 || first.Author != "visitor" || !first.Version.Equal(f.version) || !first.CreatedAt.Equal(f.now) {
		t.Fatalf("stored: %+v", first)
	}
	in.Anchor.X = 0.25
	reply := commentText(2)
	reply.Parent = first.ID
	f.add(reply)
	second := f.add(commentText(3))
	comments, etag := f.list()
	if len(comments) != 3 || comments[0].ID != first.ID || comments[2].ID != second.ID || etag == emptyTag || f.c.open(f.token) != 2 {
		t.Fatalf("list: %+v %s open=%d", comments, etag, f.c.open(f.token))
	}
	wire, err := json.Marshal(comments[1])
	if err != nil || strings.Contains(string(wire), "resolved") || strings.Contains(string(wire), "anchor") || !strings.Contains(string(wire), `"parent":"`+first.ID) {
		t.Fatalf("wire form: %s %v", wire, err)
	}

	// A retry returns what is stored, also after it was resolved.
	if _, err := f.c.setResolved(f.token, first.ID, true); err != nil {
		t.Fatal(err)
	}
	_, resolvedTag := f.list()
	again, created, err := f.c.add(f.token, in, "visitor", f.version.Add(time.Hour), f.now.Add(time.Hour))
	if err != nil || created || !again.Resolved || !again.CreatedAt.Equal(first.CreatedAt) || !again.Version.Equal(first.Version) {
		t.Fatalf("retry: %+v created=%v %v", again, created, err)
	}
	other := in
	other.Text = "different"
	f.refused(other, errCommentConflict)
	other = in
	other.Anchor = nil
	f.refused(other, errCommentConflict)
	if _, tag := f.list(); tag != resolvedTag || resolvedTag == etag {
		t.Fatalf("etag: %s %s %s", etag, resolvedTag, tag)
	}
	if st, err := os.Stat(filepath.Join(f.dir, f.token+".json")); err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("file mode: %v %v", st, err)
	}
	if st, err := os.Stat(f.dir); err != nil || st.Mode().Perm() != 0700 {
		t.Fatalf("directory mode: %v %v", st, err)
	}

	before, tag := f.list()
	f.reopen()
	after, afterTag := f.list()
	if !reflect.DeepEqual(before, after) || tag != afterTag || f.c.open(f.token) != 1 {
		t.Fatalf("restart: %+v %+v open=%d", before, after, f.c.open(f.token))
	}
	if comments, _, err := f.c.list(f.another); err != nil || len(comments) != 0 {
		t.Fatalf("other release: %v %v", comments, err)
	}
}

func TestCommentRepliesResolveThreadAndRemove(t *testing.T) {
	f := newCommentFixture(t)
	root := commentText(1)
	root.Screenshot = f.shot(f.now)
	f.add(root)
	reply := commentText(2)
	reply.Parent, reply.Screenshot = root.ID, f.shot(f.now)
	f.add(reply)
	keep := commentText(3)
	keep.Screenshot = f.shot(f.now)
	f.add(keep)

	nested := commentText(4)
	nested.Parent = reply.ID
	f.refused(nested, errCommentInvalid)
	nested.Parent = commentID(99)
	f.refused(nested, errCommentInvalid)
	if _, _, err := f.c.add(f.another, reply, "visitor", f.version, f.now); !errors.Is(err, errCommentInvalid) {
		t.Fatalf("parent in another release: %v", err)
	}
	if _, _, err := f.c.add(f.token, commentText(5), "admin", f.version, f.now); !errors.Is(err, errCommentInvalid) {
		t.Fatalf("unknown author: %v", err)
	}
	if _, err := f.c.setResolved(f.token, reply.ID, true); !errors.Is(err, errCommentInvalid) {
		t.Fatalf("resolve a reply: %v", err)
	}
	if _, err := f.c.setResolved(f.token, commentID(99), true); !errors.Is(err, errCommentNotFound) {
		t.Fatalf("resolve unknown: %v", err)
	}
	for _, want := range []bool{true, true, false} {
		m, err := f.c.setResolved(f.token, root.ID, want)
		open := 2
		if want {
			open = 1
		}
		if err != nil || m.Resolved != want || f.c.open(f.token) != open {
			t.Fatalf("resolve %v: %+v %v open=%d", want, m, err, f.c.open(f.token))
		}
	}

	thread, digest, err := f.c.thread(f.token, root.ID)
	if err != nil || len(thread) != 2 || thread[0].ID != root.ID || thread[1].ID != reply.ID {
		t.Fatalf("thread: %+v %v", thread, err)
	}
	if one, _, err := f.c.thread(f.token, reply.ID); err != nil || len(one) != 1 {
		t.Fatalf("thread of a reply: %+v %v", one, err)
	}
	// A change to the comment or to its replies voids the digest.
	late := commentText(6)
	late.Parent = root.ID
	f.add(late)
	if err := f.c.remove(f.token, root.ID, &digest); !errors.Is(err, errCommentChanged) {
		t.Fatalf("remove after a reply: %v", err)
	}
	_, digest, _ = f.c.thread(f.token, root.ID)
	if _, err := f.c.setResolved(f.token, root.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := f.c.remove(f.token, root.ID, &digest); !errors.Is(err, errCommentChanged) {
		t.Fatalf("remove after resolving: %v", err)
	}
	_, digest, _ = f.c.thread(f.token, root.ID)
	f.add(commentText(7)) // another thread does not matter
	f.reopen()
	if err := f.c.remove(f.token, root.ID, &digest); err != nil {
		t.Fatal(err)
	}
	comments, _ := f.list()
	if len(comments) != 2 || comments[0].ID != keep.ID || f.c.open(f.token) != 2 {
		t.Fatalf("after remove: %+v open=%d", comments, f.c.open(f.token))
	}
	if f.hasShot(root.Screenshot) || f.hasShot(reply.Screenshot) || !f.hasShot(keep.Screenshot) {
		t.Fatal("wrong screenshots removed")
	}
	if err := f.c.remove(f.token, root.ID, nil); !errors.Is(err, errCommentNotFound) {
		t.Fatalf("remove twice: %v", err)
	}
	if err := f.c.remove(f.token, keep.ID, nil); err != nil {
		t.Fatal(err)
	}
}

func TestCommentConcurrentAdds(t *testing.T) {
	f := newCommentFixture(t)
	const workers, each = 8, 5
	var wg sync.WaitGroup
	var mu sync.Mutex
	created := 0
	for w := range workers {
		wg.Go(func() {
			for i := range each {
				// Every worker also sends the same comment, as a retry would.
				for _, in := range []commentInput{commentText(100 + w*each + i), commentText(1)} {
					_, fresh, err := f.c.add(f.token, in, "visitor", f.version, f.now)
					if err != nil {
						t.Error(err)
					}
					if fresh {
						mu.Lock()
						created++
						mu.Unlock()
					}
					f.c.open(f.token)
					if _, _, err := f.c.list(f.token); err != nil {
						t.Error(err)
					}
				}
			}
		})
	}
	wg.Wait()
	want := workers*each + 1
	comments, _ := f.list()
	if created != want || len(comments) != want || f.c.open(f.token) != want {
		t.Fatalf("created=%d listed=%d open=%d, want %d", created, len(comments), f.c.open(f.token), want)
	}
	f.reopen()
	if f.c.open(f.token) != want {
		t.Fatalf("after restart: %d", f.c.open(f.token))
	}
}

func TestCommentLimits(t *testing.T) {
	t.Parallel() // slow under -race: large files and images
	f := newCommentFixture(t)
	fill := func(n int, text string) {
		t.Helper()
		var comments []comment
		for i := range n {
			in := commentText(i)
			in.Text = text
			comments = append(comments, comment{commentInput: in, Author: "visitor", CreatedAt: f.now.UTC(), Version: f.version})
		}
		if err := writePrivateJSON(f.c.path(f.token), newCommentFile(comments)); err != nil {
			t.Fatal(err)
		}
	}
	fill(commentMaxStored-1, "x")
	f.add(commentText(5000))
	f.refused(commentText(5001), errCommentLimit)
	if _, created, err := f.c.add(f.token, commentText(5000), "visitor", f.version, f.now); err != nil || created {
		t.Fatalf("retry at the limit: %v %v", created, err)
	}

	// Four byte characters fill the file with the fewest comments to check.
	wide := "\U0001D11E"
	fill(259, strings.Repeat(wide, 4000))
	comments, _ := f.list()
	in := commentText(6000)
	in.Text = "y"
	// The file as add measures it: with room to resolve every open comment.
	data, err := json.Marshal(newCommentFile(append(comments, comment{commentInput: in, Author: "visitor", CreatedAt: f.now.UTC(), Version: f.version})))
	if err != nil {
		t.Fatal(err)
	}
	room := commentFileLimit - len(data) - 1 - (len(comments)+1)*len(commentResolvedJSON)
	if room < 0 || room > 15000 {
		t.Fatalf("room %d", room)
	}
	text := strings.Repeat(wide, room/4) + strings.Repeat("y", room%4+1)
	in.Text = text + "y"
	f.refused(in, errCommentLimit)
	in.Text = text
	f.add(in)
	// Resolving everything stays within what can be read.
	comments, _ = f.list()
	for i := range comments {
		comments[i].Resolved = true
	}
	if data, err = json.Marshal(newCommentFile(comments)); err != nil || len(data)+1 != commentFileLimit {
		t.Fatalf("resolved size %d %v", len(data)+1, err)
	}
	if _, err := f.c.setResolved(f.token, in.ID, true); err != nil {
		t.Fatal(err)
	}
	f.list()

	// The limit on screenshots counts unclaimed ones.
	id := f.shot(f.now)
	for i := range commentMaxScreenshots - 2 {
		if err := os.WriteFile(filepath.Join(f.c.images(f.token), commentID(i)+".jpg"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	f.shot(f.now)
	if _, err := f.c.addScreenshot(f.token, testPNG(t, 1, 1), f.now); !errors.Is(err, errCommentLimit) {
		t.Fatalf("screenshot 201: %v", err)
	}
	if !f.hasShot(id) {
		t.Fatal("screenshot lost")
	}
	if _, err := f.c.addScreenshot(f.another, append(testPNG(t, 1, 1), make([]byte, commentImageStored)...), f.now); !errors.Is(err, errCommentLimit) {
		t.Fatalf("large stored image: %v", err)
	}
	if _, err := f.c.addScreenshot(f.another, []byte("GIF89a"), f.now); !errors.Is(err, errCommentImage) {
		t.Fatalf("stored type: %v", err)
	}
}

func TestCommentDamagedFileAndLinks(t *testing.T) {
	valid := func(f *commentFixture, change func(*commentFile)) []byte {
		in := commentText(1)
		file := newCommentFile([]comment{{commentInput: in, Author: "visitor", CreatedAt: f.now.UTC(), Version: f.version}})
		change(&file)
		data, err := json.Marshal(file)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	write := func(data []byte) func(*commentFixture, string) error {
		return func(_ *commentFixture, path string) error { return os.WriteFile(path, data, 0600) }
	}
	edited := func(change func(*commentFile)) func(*commentFixture, string) error {
		return func(f *commentFixture, path string) error { return os.WriteFile(path, valid(f, change), 0600) }
	}
	for name, damage := range map[string]func(*commentFixture, string) error{
		"garbage":       write([]byte("{")),
		"empty":         write(nil),
		"unknown field": write([]byte(`{"version":1,"extra":1}`)),
		"too large":     write(bytes.Repeat([]byte(" "), commentFileLimit+1)),
		"newer":         edited(func(f *commentFile) { f.Version = 2 }),
		"duplicate id":  edited(func(f *commentFile) { f.Comments = append(f.Comments, f.Comments[0]) }),
		"orphan reply":  edited(func(f *commentFile) { f.Comments[0].Parent = commentID(9) }),
		"bad field":     edited(func(f *commentFile) { f.Comments[0].Name = "" }),
		"bad author":    edited(func(f *commentFile) { f.Comments[0].Author = "root" }),
		"wrong mode": func(f *commentFixture, path string) error {
			return errors.Join(os.WriteFile(path, valid(f, func(*commentFile) {}), 0600), os.Chmod(path, 0644))
		},
		"directory": func(_ *commentFixture, path string) error { return os.Mkdir(path, 0700) },
		"pipe":      func(_ *commentFixture, path string) error { return syscall.Mkfifo(path, 0600) },
		"link": func(f *commentFixture, path string) error {
			target := filepath.Join(f.public, "target")
			return errors.Join(os.WriteFile(target, valid(f, func(*commentFile) {}), 0600), os.Symlink(target, path))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCommentFixture(t)
			if _, _, err := f.c.add(f.another, commentText(2), "visitor", f.version, f.now); err != nil {
				t.Fatal(err)
			}
			orphan := f.shot(f.now.Add(-2 * time.Hour))
			path := f.c.path(f.token)
			if err := damage(f, path); err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(path)
			if err != nil {
				t.Fatal(err)
			}
			f.reopen()
			_, _, listErr := f.c.list(f.token)
			_, _, addErr := f.c.add(f.token, commentText(3), "visitor", f.version, f.now)
			_, resolveErr := f.c.setResolved(f.token, commentID(1), true)
			_, _, threadErr := f.c.thread(f.token, commentID(1))
			removeErr := f.c.remove(f.token, commentID(1), nil)
			_, shotErr := f.c.addScreenshot(f.token, testPNG(t, 1, 1), f.now)
			_, _, getErr := f.c.screenshot(f.token, orphan)
			for i, err := range []error{listErr, addErr, resolveErr, threadErr, removeErr, shotErr, getErr} {
				if !errors.Is(err, errCommentsUnreadable) {
					t.Errorf("operation %d: %v", i, err)
				}
			}
			if err := f.c.sweep(f.now); err != nil {
				t.Fatal(err)
			}
			after, err := os.Lstat(path)
			if err != nil || !os.SameFile(before, after) || before.Size() != after.Size() || f.c.open(f.token) != 0 || f.c.open(f.another) != 1 {
				t.Fatalf("touched: %v open=%d/%d", err, f.c.open(f.token), f.c.open(f.another))
			}
			if _, err := os.Lstat(filepath.Join(f.c.images(f.token), orphan+".png")); err != nil {
				t.Fatalf("screenshot of a damaged release: %v", err)
			}
		})
	}
}

func TestCommentLinkedImagesAndDirectory(t *testing.T) {
	f := newCommentFixture(t)
	outside := t.TempDir()
	secret := filepath.Join(outside, commentID(1)+".png")
	if err := os.WriteFile(secret, testPNG(t, 1, 1), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, f.c.images(f.token)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.addScreenshot(f.token, testPNG(t, 1, 1), f.now); !errors.Is(err, errCommentsUnreadable) {
		t.Fatalf("write through a linked directory: %v", err)
	}
	f.claim(commentID(1))
	if _, _, err := f.c.screenshot(f.token, commentID(1)); !errors.Is(err, errCommentsUnreadable) {
		t.Fatalf("read through a linked directory: %v", err)
	}
	if err := os.Remove(f.c.path(f.token)); err != nil {
		t.Fatal(err)
	}
	claim := commentText(1)
	claim.Screenshot = commentID(1)
	f.refused(claim, errCommentsUnreadable)
	if err := f.c.sweep(f.now.Add(48 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	// Forgetting the release removes the link, not what it points to.
	if err := os.Remove(filepath.Join(f.public, f.token)); err != nil {
		t.Fatal(err)
	}
	if err := f.c.forget(f.token); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(f.c.images(f.token)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("link stayed: %v", err)
	}
	if _, err := os.Stat(secret); err != nil {
		t.Fatal(err)
	}

	// A linked screenshot is refused too.
	f.token = f.another
	id := f.shot(f.now)
	path := filepath.Join(f.c.images(f.token), id+".png")
	if err := errors.Join(os.Remove(path), os.Symlink(secret, path)); err != nil {
		t.Fatal(err)
	}
	f.claim(id)
	if _, _, err := f.c.screenshot(f.token, id); !errors.Is(err, errCommentsUnreadable) {
		t.Fatalf("linked screenshot: %v", err)
	}

	// The store does not start on a linked directory.
	linked := filepath.Join(t.TempDir(), "comments")
	if err := os.Symlink(outside, linked); err != nil {
		t.Fatal(err)
	}
	if _, err := newCommentStore(linked, f.public); err == nil {
		t.Fatal("linked store directory accepted")
	}
}

func TestCommentDeletedRelease(t *testing.T) {
	f := newCommentFixture(t)
	f.add(commentText(1))
	id := f.shot(f.now)

	// Present, or not certainly absent: nothing is removed.
	if err := f.c.forget(f.token); err != nil || f.c.open(f.token) != 1 || !f.hasShot(id) {
		t.Fatalf("forget of a release that exists: %v", err)
	}
	public := f.c.public
	for _, unsure := range []string{filepath.Join(public, "missing"), filepath.Join(f.c.path(f.token))} {
		f.c.public = unsure
		if err := f.c.forget(f.token); err == nil {
			t.Fatalf("forget with public %s: no error", unsure)
		}
		if err := f.c.sweep(f.now); err == nil {
			t.Fatal("sweep reported nothing")
		}
	}
	f.c.public = public
	if f.c.open(f.token) != 1 || !f.hasShot(id) {
		t.Fatal("data removed on an error")
	}

	// A file or a link is not a release either.
	release := filepath.Join(f.public, f.token)
	if err := errors.Join(os.Remove(release), os.WriteFile(release, nil, 0600)); err != nil {
		t.Fatal(err)
	}
	f.refused(commentText(2), errCommentNotFound)
	if err := os.Remove(release); err != nil {
		t.Fatal(err)
	}
	f.refused(commentText(2), errCommentNotFound)
	f.refused(commentText(1), errCommentNotFound) // not even as a retry
	if _, err := f.c.addScreenshot(f.token, testPNG(t, 1, 1), f.now); !errors.Is(err, errCommentNotFound) {
		t.Fatalf("screenshot of a deleted release: %v", err)
	}
	if err := f.c.forget(f.token); err != nil || f.c.open(f.token) != 0 {
		t.Fatalf("forget: %v", err)
	}
	if err := f.c.forget(f.token); err != nil {
		t.Fatalf("forget twice: %v", err)
	}
	if left, err := os.ReadDir(f.dir); err != nil || len(left) != 0 {
		t.Fatalf("left behind: %v %v", left, err)
	}
	if err := f.c.forget("../public"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.c.list("../public"); !errors.Is(err, errCommentNotFound) {
		t.Fatalf("path as token: %v", err)
	}
}

func TestCommentFailedWrite(t *testing.T) {
	f := newCommentFixture(t)
	first := f.add(commentText(1))
	before, tag := f.list()
	failure := errors.New("disk")
	f.c.writeJSON = func(string, any) error { return failure }
	f.refused(commentText(2), failure)
	_, resolveErr := f.c.setResolved(f.token, first.ID, true)
	removeErr := f.c.remove(f.token, first.ID, nil)
	after, afterTag := f.list()
	if !errors.Is(resolveErr, failure) || !errors.Is(removeErr, failure) || !reflect.DeepEqual(before, after) || tag != afterTag || f.c.open(f.token) != 1 {
		t.Fatalf("after failed writes: %v %v %+v open=%d", resolveErr, removeErr, after, f.c.open(f.token))
	}
	// A failure after the rename: the count follows what is on disk.
	f.c.writeJSON = func(path string, value any) error { return errors.Join(writePrivateJSON(path, value), failure) }
	f.refused(commentText(2), failure)
	if after, _ := f.list(); len(after) != 2 || f.c.open(f.token) != 2 {
		t.Fatalf("after a failed sync: %d open=%d", len(after), f.c.open(f.token))
	}
}

func TestCommentScreenshotClaimsAndSweep(t *testing.T) {
	f := newCommentFixture(t)
	old, fresh := f.now.Add(-2*time.Hour), f.now.Add(-59*time.Minute)
	claimed, unclaimed, young := f.shot(old), f.shot(old), f.shot(fresh)
	in := commentText(1)
	in.Screenshot = claimed
	f.add(in)
	if _, created, err := f.c.add(f.token, in, "visitor", f.version, f.now); err != nil || created {
		t.Fatalf("retry with a screenshot: %v %v", created, err)
	}
	other := commentText(2)
	other.Screenshot = claimed
	f.refused(other, errCommentConflict)
	other.Screenshot = commentID(50)
	f.refused(other, errCommentInvalid)
	if _, _, err := f.c.add(f.another, commentInput{ID: commentID(3), Name: "A", Text: "b", Screenshot: unclaimed}, "visitor", f.version, f.now); !errors.Is(err, errCommentInvalid) {
		t.Fatalf("screenshot of another release: %v", err)
	}
	data, contentType, err := f.c.screenshot(f.token, claimed)
	if err != nil || contentType != "image/png" || !bytes.Equal(data, testPNG(t, 4, 4)) {
		t.Fatalf("screenshot: %s %v", contentType, err)
	}
	jpg, err := f.c.addScreenshot(f.token, testJPEG(t, testImage(2, 2, false), 80), old)
	if err != nil {
		t.Fatal(err)
	}
	if _, contentType, err := f.c.image(f.token, jpg); err != nil || contentType != "image/jpeg" {
		t.Fatalf("jpeg: %s %v", contentType, err)
	}
	for _, path := range []string{filepath.Join(f.c.images(f.token), jpg+".jpg"), f.c.images(f.token)} {
		st, err := os.Stat(path)
		if err != nil || st.Mode().Perm()&0077 != 0 {
			t.Fatalf("mode of %s: %v %v", path, st, err)
		}
	}

	leftovers := []string{filepath.Join(f.dir, ".state-123"), filepath.Join(f.c.images(f.token), ".state-456")}
	unknown := []string{
		filepath.Join(f.dir, ".state-abc"), filepath.Join(f.dir, "notes.txt"), filepath.Join(f.dir, commentID(1)),
		filepath.Join(f.c.images(f.token), "notes.png"), filepath.Join(f.c.images(f.token), ".state-x"),
	}
	for _, path := range append(append([]string{}, leftovers...), unknown...) {
		if err := errors.Join(os.WriteFile(path, nil, 0600), os.Chtimes(path, old, old)); err != nil {
			t.Fatal(err)
		}
	}
	// A directory with a leftover's name is not a leftover.
	folder := filepath.Join(f.dir, ".state-789")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	if err := f.c.sweep(f.now); err != nil {
		t.Fatal(err)
	}
	if !f.hasShot(claimed) || !f.hasShot(young) || f.hasShot(unclaimed) || f.hasShot(jpg) {
		t.Fatal("sweep removed the wrong screenshots")
	}
	for _, path := range leftovers {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("leftover stayed: %s", path)
		}
	}
	for _, path := range append(unknown, folder) {
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("removed: %s", path)
		}
	}

	// Sweep removes the data of releases that are gone, also with no comments.
	if _, err := f.c.addScreenshot(f.another, testPNG(t, 1, 1), f.now); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{f.token, f.another} {
		if err := os.Remove(filepath.Join(f.public, token)); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.c.sweep(f.now); err != nil || f.c.open(f.token) != 0 {
		t.Fatalf("sweep of deleted releases: %v", err)
	}
	for _, path := range []string{f.c.path(f.token), f.c.images(f.token), f.c.images(f.another)} {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("stayed: %s", path)
		}
	}
}

func TestCommentImageRemovesMetadata(t *testing.T) {
	f := newCommentFixture(t)
	const secret = "SECRET-location"
	plain := testPNG(t, 8, 6)
	// Signature and IHDR take 33 bytes; a tEXt chunk may follow them.
	tagged := append(append(append([]byte{}, plain[:33]...), pngChunk("tEXt", []byte("Comment\x00"+secret))...), plain[33:]...)
	tagged = append(tagged, secret...)
	photo := testJPEG(t, testImage(8, 6, false), 90)
	exif := append([]byte{0xff, 0xd8}, jpegSegment(0xe1, "Exif\x00\x00"+secret)...)
	exif = append(append(append(exif, jpegSegment(0xfe, secret)...), photo[2:]...), secret...)
	for contentType, data := range map[string][]byte{"image/png": tagged, "image/jpeg": exif} {
		out, err := f.c.prepareImage(contentType, data)
		if err != nil {
			t.Fatalf("%s: %v", contentType, err)
		}
		for _, mark := range []string{secret, "tEXt", "Exif"} {
			if bytes.Contains(out, []byte(mark)) {
				t.Errorf("%s: %s stayed", contentType, mark)
			}
		}
		img, err := png.Decode(bytes.NewReader(out))
		if err != nil || img.Bounds().Dx() != 8 || img.Bounds().Dy() != 6 {
			t.Fatalf("%s: result %v", contentType, err)
		}
	}
}

func TestCommentImageRefused(t *testing.T) {
	f := newCommentFixture(t)
	good, photo := testPNG(t, 8, 8), testJPEG(t, testImage(64, 64, true), 90)
	// Only the header says how large the image is, so no pixels are needed.
	huge := func(w, h uint32) []byte {
		ihdr := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, w), h)
		return append(append([]byte{}, pngMagic...), pngChunk("IHDR", append(ihdr, 8, 2, 0, 0, 0))...)
	}
	for name, c := range map[string]struct {
		contentType string
		data        []byte
		want        error
	}{
		"gif":               {"image/gif", []byte("GIF89a......"), errCommentImage},
		"svg":               {"image/png", []byte("<svg/>"), errCommentImage},
		"empty":             {"image/png", nil, errCommentImage},
		"png as jpeg":       {"image/jpeg", good, errCommentImage},
		"jpeg as png":       {"image/png", photo, errCommentImage},
		"wrong name":        {"image/webp", good, errCommentImage},
		"magic only":        {"image/png", pngMagic, errCommentImage},
		"truncated png":     {"image/png", good[:len(good)-16], errCommentImage},
		"truncated jpeg":    {"image/jpeg", photo[:len(photo)/2], errCommentImage},
		"too wide":          {"image/png", huge(4097, 1), errCommentImage},
		"too tall":          {"image/png", huge(1, 4097), errCommentImage},
		"enormous":          {"image/png", huge(1<<30, 1<<30), errCommentImage},
		"too many bytes":    {"image/png", append(append([]byte{}, good...), make([]byte, commentImageInput)...), errCommentLimit},
		"wide jpeg":         {"image/jpeg", testJPEG(t, testImage(4097, 1, false), 80), errCommentImage},
		"broken after size": {"image/png", huge(10, 10), errCommentImage},
	} {
		if out, err := f.c.prepareImage(c.contentType, c.data); !errors.Is(err, c.want) || out != nil {
			t.Errorf("%s: %d bytes, %v", name, len(out), err)
		}
	}
	if _, err := f.c.prepareImage("image/png", testPNG(t, 4096, 1)); err != nil {
		t.Fatalf("widest image: %v", err)
	}
}

func TestCommentImageFallsBackToJPEG(t *testing.T) {
	t.Parallel() // slow under -race: large files and images
	// Noise does not compress, so its size follows from its dimensions.
	out, err := encodeCommentImage(testImage(600, 600, true))
	if err != nil || commentImageType(out) != "image/jpeg" || len(out) > commentImageStored {
		t.Fatalf("large PNG: %d %v", len(out), err)
	}
	if _, err := encodeCommentImage(testImage(1500, 1500, true)); !errors.Is(err, errCommentLimit) {
		t.Fatalf("large JPEG: %v", err)
	}
	// Transparent pixels become white in a JPEG, not black.
	img := testImage(600, 1000, true)
	clear(img.Pix[:len(img.Pix)/2])
	out, err = encodeCommentImage(img)
	if err != nil || commentImageType(out) != "image/jpeg" {
		t.Fatalf("transparent: %v", err)
	}
	decoded, err := jpeg.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if got := color.GrayModel.Convert(decoded.At(10, 10)).(color.Gray).Y; got < 250 {
		t.Fatalf("transparent pixel: %d", got)
	}
}

func TestCommentImageBusyAndPanic(t *testing.T) {
	f := newCommentFixture(t)
	data := testPNG(t, 2, 2)
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error)
	f.c.decode = func(contentType string, data []byte) (image.Image, error) {
		close(entered)
		<-release
		return decodeCommentImage(contentType, data)
	}
	go func() {
		_, err := f.c.prepareImage("image/png", data)
		done <- err
	}()
	<-entered
	if _, err := f.c.prepareImage("image/png", data); !errors.Is(err, errCommentBusy) {
		t.Errorf("second image: %v", err)
	}
	f.add(commentText(1)) // comments do not wait for an image
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	f.c.decode = func(string, []byte) (image.Image, error) { panic("decoder") }
	for range 2 { // the second call shows that the first released the lock
		if _, err := f.c.prepareImage("image/png", data); !errors.Is(err, errCommentImage) {
			t.Fatalf("panic: %v", err)
		}
	}
}

// A file that no comment names, as a crash can leave, is not served.
func TestCommentUnclaimedScreenshotIsNotServed(t *testing.T) {
	f := newCommentFixture(t)
	id := f.shot(f.now)
	if _, _, err := f.c.screenshot(f.token, id); !errors.Is(err, errCommentNotFound) {
		t.Fatalf("unclaimed: %v", err)
	}
	in := commentText(1)
	in.Screenshot = id
	f.add(in)
	if _, _, err := f.c.screenshot(f.token, id); err != nil {
		t.Fatalf("claimed: %v", err)
	}
}

// The same id and content from another author is not a retry.
func TestCommentRetryNeedsTheSameAuthor(t *testing.T) {
	f := newCommentFixture(t)
	f.add(commentText(1))
	if _, created, err := f.c.add(f.token, commentText(1), "agent", f.version, f.now); !errors.Is(err, errCommentConflict) || created {
		t.Fatalf("another author: %v %v", created, err)
	}
}

func TestCommentRemoveLeavesLinkedImages(t *testing.T) {
	f := newCommentFixture(t)
	id := f.shot(f.now)
	in := commentText(1)
	in.Screenshot = id
	f.add(in)
	outside := filepath.Join(t.TempDir(), "moved")
	if err := errors.Join(os.Rename(f.c.images(f.token), outside), os.Symlink(outside, f.c.images(f.token))); err != nil {
		t.Fatal(err)
	}
	if err := f.c.remove(f.token, in.ID, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(outside, id+".png")); err != nil {
		t.Fatalf("removed through a link: %v", err)
	}
}
