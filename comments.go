package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// Comments that visitors leave on a release. One file per release holds its
// comments, and a directory beside it the screenshots. Which screenshot is
// claimed is read from the comments, so no separate state can go stale.

const (
	commentMaxStored      = 1000
	commentMaxScreenshots = 200
	commentFileLimit      = 4 << 20
	commentFileVersion    = 1
	commentImageInput     = 2 << 20
	commentImageStored    = 1 << 20
	commentImageSide      = 4096
	commentUnclaimedAge   = time.Hour

	commentNameRunes    = 80
	commentTextRunes    = 4000
	commentPageBytes    = 1024
	commentSelector     = 512
	commentQuoteRunes   = 200
	commentViewportSide = 20000

	commentResolvedJSON = `,"resolved":true`
)

var (
	errCommentInvalid  = errors.New("invalid comment")
	errCommentNotFound = errors.New("comment not found")
	errCommentConflict = errors.New("comment id is already in use")
	errCommentLimit    = errors.New("comment limit reached")
	errCommentImage    = errors.New("not a usable image")
	errCommentBusy     = errors.New("another image is being processed")
	errCommentChanged  = errors.New("comment changed")

	errCommentsUnreadable = errors.New("could not read comments")

	errCommentImageLarge = errors.New("encoded image is too large")
)

var commentExtensions = []struct{ ext, contentType string }{{".png", "image/png"}, {".jpg", "image/jpeg"}}

type commentAnchor struct {
	Selector string  `json:"selector,omitempty"`
	Quote    string  `json:"quote,omitempty"`
	X        float64 `json:"x"`
	Y        float64 `json:"y"`
}

type commentViewport struct {
	W int `json:"w"`
	H int `json:"h"`
}

type commentInput struct {
	ID         string           `json:"id"`
	Parent     string           `json:"parent,omitempty"`
	Name       string           `json:"name"`
	Text       string           `json:"text"`
	Page       string           `json:"page"`
	Anchor     *commentAnchor   `json:"anchor,omitempty"`
	Viewport   *commentViewport `json:"viewport,omitempty"`
	Screenshot string           `json:"screenshot,omitempty"`
}

type comment struct {
	commentInput
	Author    string    `json:"author"`
	CreatedAt time.Time `json:"created_at"`
	Version   time.Time `json:"version"`
	Resolved  bool      `json:"resolved,omitempty"`
}

// storedComment is comment without the embedded struct, which strictJSON cannot
// look into. The conversions below stop compiling if the two drift apart in type.
type storedComment struct {
	ID         string           `json:"id"`
	Parent     string           `json:"parent,omitempty"`
	Name       string           `json:"name"`
	Text       string           `json:"text"`
	Page       string           `json:"page"`
	Anchor     *commentAnchor   `json:"anchor,omitempty"`
	Viewport   *commentViewport `json:"viewport,omitempty"`
	Screenshot string           `json:"screenshot,omitempty"`
	Author     string           `json:"author"`
	CreatedAt  time.Time        `json:"created_at"`
	Version    time.Time        `json:"version"`
	Resolved   bool             `json:"resolved,omitempty"`
}

// commentFile is the file of one release. The list is omitted when empty,
// because strictJSON refuses null.
type commentFile struct {
	Version  int             `json:"version"`
	Comments []storedComment `json:"comments,omitempty"`
}

func newCommentFile(comments []comment) commentFile {
	f := commentFile{Version: commentFileVersion}
	for _, m := range comments {
		in := m.commentInput
		f.Comments = append(f.Comments, storedComment{in.ID, in.Parent, in.Name, in.Text, in.Page, in.Anchor, in.Viewport,
			in.Screenshot, m.Author, m.CreatedAt, m.Version, m.Resolved})
	}
	return f
}

// comments checks everything add guarantees, so a file that was edited or cut
// is refused as a whole.
func (f commentFile) comments() ([]comment, bool) {
	if f.Version != commentFileVersion || len(f.Comments) > commentMaxStored {
		return nil, false
	}
	out := make([]comment, 0, len(f.Comments))
	top, ids, shots := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, s := range f.Comments {
		in := commentInput{s.ID, s.Parent, s.Name, s.Text, s.Page, s.Anchor, s.Viewport, s.Screenshot}
		normal, err := normalizeComment(in)
		if err != nil || !reflect.DeepEqual(normal, in) || !commentAuthor(s.Author) || s.CreatedAt.IsZero() || ids[s.ID] ||
			s.Parent != "" && (!top[s.Parent] || s.Resolved) || shots[s.Screenshot] {
			return nil, false
		}
		ids[s.ID] = true
		top[s.ID] = s.Parent == ""
		if s.Screenshot != "" {
			shots[s.Screenshot] = true
		}
		out = append(out, comment{in, s.Author, s.CreatedAt, s.Version, s.Resolved})
	}
	return out, true
}

func commentAuthor(a string) bool { return a == "visitor" || a == "agent" }

// commentString accepts valid UTF-8 of at most max characters. Control
// characters are refused, except newline and tab where lines are wanted.
func commentString(s string, max int, lines bool) bool {
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > max {
		return false
	}
	return strings.IndexFunc(s, func(r rune) bool { return unicode.IsControl(r) && !(lines && (r == '\n' || r == '\t')) }) < 0
}

// commentPage keeps a page inside its release. Browsers also take %2e as a dot
// when they resolve a path.
func commentPage(page string) bool {
	if len(page) > commentPageBytes || !commentString(page, commentPageBytes, false) ||
		strings.HasPrefix(page, "/") || strings.Contains(page, `\`) {
		return false
	}
	for _, part := range strings.FieldsFunc(page, func(r rune) bool { return r == '/' || r == '?' || r == '#' }) {
		if strings.ReplaceAll(strings.ToLower(part), "%2e", ".") == ".." {
			return false
		}
	}
	return true
}

// normalizeComment returns the form that is stored and compared on a retry. It
// shares no memory with its argument.
func normalizeComment(in commentInput) (commentInput, error) {
	in.Text = strings.ReplaceAll(in.Text, "\r\n", "\n")
	ok := validToken(in.ID) &&
		(in.Parent == "" || validToken(in.Parent) && in.Parent != in.ID && in.Anchor == nil && in.Viewport == nil) &&
		(in.Screenshot == "" || validToken(in.Screenshot)) &&
		strings.TrimSpace(in.Name) != "" && commentString(in.Name, commentNameRunes, false) &&
		strings.TrimSpace(in.Text) != "" && commentString(in.Text, commentTextRunes, true) &&
		commentPage(in.Page)
	if a := in.Anchor; a != nil {
		inside := func(v float64) bool { return !math.IsNaN(v) && v >= 0 && v <= 1 }
		ok = ok && len(a.Selector) <= commentSelector && commentString(a.Selector, commentSelector, false) &&
			commentString(a.Quote, commentQuoteRunes, false) && inside(a.X) && inside(a.Y)
		copied := *a
		in.Anchor = &copied
	}
	if v := in.Viewport; v != nil {
		ok = ok && v.W >= 1 && v.W <= commentViewportSide && v.H >= 1 && v.H <= commentViewportSide
		copied := *v
		in.Viewport = &copied
	}
	if !ok {
		return commentInput{}, errCommentInvalid
	}
	return in, nil
}

func decodeCommentInput(data []byte) (commentInput, error) {
	var in commentInput
	if strictJSON(data, &in) != nil {
		return commentInput{}, errCommentInvalid
	}
	return normalizeComment(in)
}

type commentStore struct {
	dir, public string

	writeJSON func(string, any) error                   // replaced in tests
	decode    func(string, []byte) (image.Image, error) // replaced in tests

	imaging sync.Mutex // one image at a time: decoding is what needs the memory

	mu     sync.Mutex     // guards counts and every file
	counts map[string]int // open comments per release
}

// newCommentStore prepares the directory and counts the open comments. A
// damaged file is left alone and does not stop the service.
func newCommentStore(dir, public string) (*commentStore, error) {
	if err := mkdirPrivateTree(dir, 0700); err != nil {
		return nil, err
	}
	c := &commentStore{dir: dir, public: public, writeJSON: writePrivateJSON, decode: decodeCommentImage, counts: map[string]int{}}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if token, ok := strings.CutSuffix(e.Name(), ".json"); ok && validToken(token) {
			if !c.recount(token) {
				auditLine("comments", 500, "", "", "damaged comment file left in place")
			}
		}
	}
	return c, nil
}

func (c *commentStore) path(token string) string   { return filepath.Join(c.dir, token+".json") }
func (c *commentStore) images(token string) string { return filepath.Join(c.dir, token) }

// load returns the comments of a release and the stored bytes, both empty when
// there is no file.
func (c *commentStore) load(token string) ([]comment, []byte, error) {
	data, damaged, err := readVisitFile(c.path(token), commentFileLimit)
	if errors.Is(err, fs.ErrNotExist) {
		return []comment{}, nil, nil
	}
	var f commentFile
	if err != nil || damaged || strictJSON(data, &f) != nil {
		return nil, nil, errCommentsUnreadable
	}
	comments, ok := f.comments()
	if !ok {
		return nil, nil, errCommentsUnreadable
	}
	return comments, data, nil
}

func (c *commentStore) setCount(token string, comments []comment) {
	n := 0
	for _, m := range comments {
		if m.Parent == "" && !m.Resolved {
			n++
		}
	}
	if n == 0 {
		delete(c.counts, token)
	} else {
		c.counts[token] = n
	}
}

// recount takes the count from disk and reports whether the file is readable.
func (c *commentStore) recount(token string) bool {
	comments, _, err := c.load(token)
	c.setCount(token, comments)
	return err == nil
}

// save replaces the file. A failure after the rename leaves the new file in
// place, so the count then follows the disk.
func (c *commentStore) save(token string, comments []comment) error {
	if err := c.writeJSON(c.path(token), newCommentFile(comments)); err != nil {
		c.recount(token)
		return err
	}
	c.setCount(token, comments)
	return nil
}

// exists refuses to store anything for a release that is not there.
func (c *commentStore) exists(token string) error {
	if !validToken(token) {
		return errCommentNotFound
	}
	st, err := os.Lstat(filepath.Join(c.public, token))
	if errors.Is(err, fs.ErrNotExist) || err == nil && !st.IsDir() {
		return errCommentNotFound
	}
	return err
}

func commentIndex(comments []comment, id string) int {
	return slices.IndexFunc(comments, func(m comment) bool { return m.ID == id })
}

func (c *commentStore) list(token string) ([]comment, string, error) {
	if !validToken(token) {
		return nil, "", errCommentNotFound
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	comments, data, err := c.load(token)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(data)
	return comments, `"` + hex.EncodeToString(sum[:]) + `"`, nil
}

func (c *commentStore) add(token string, in commentInput, author string, version, now time.Time) (comment, bool, error) {
	in, err := normalizeComment(in)
	if err != nil || !commentAuthor(author) || now.IsZero() {
		return comment{}, false, errCommentInvalid
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err = c.exists(token); err != nil {
		return comment{}, false, err
	}
	comments, _, err := c.load(token)
	if err != nil {
		return comment{}, false, err
	}
	if i := commentIndex(comments, in.ID); i >= 0 {
		if comments[i].Author != author || !reflect.DeepEqual(comments[i].commentInput, in) {
			return comment{}, false, errCommentConflict
		}
		return comments[i], false, nil
	}
	if in.Parent != "" {
		if i := commentIndex(comments, in.Parent); i < 0 || comments[i].Parent != "" {
			return comment{}, false, errCommentInvalid
		}
	}
	if in.Screenshot != "" {
		if slices.ContainsFunc(comments, func(m comment) bool { return m.Screenshot == in.Screenshot }) {
			return comment{}, false, errCommentConflict
		}
		if _, _, err := c.image(token, in.Screenshot); errors.Is(err, errCommentNotFound) {
			return comment{}, false, errCommentInvalid
		} else if err != nil {
			return comment{}, false, err
		}
	}
	if len(comments) >= commentMaxStored {
		return comment{}, false, errCommentLimit
	}
	stored := comment{commentInput: in, Author: author, CreatedAt: now.UTC(), Version: version.UTC()}
	comments = append(comments, stored)
	data, err := json.Marshal(newCommentFile(comments))
	if err != nil {
		return comment{}, false, errCommentInvalid
	}
	// Leave room to resolve every open comment, or resolving one could make the
	// file too large to read. The one is the newline that ends the file.
	size := len(data) + 1
	for _, m := range comments {
		if m.Parent == "" && !m.Resolved {
			size += len(commentResolvedJSON)
		}
	}
	if size > commentFileLimit {
		return comment{}, false, errCommentLimit
	}
	if err = c.save(token, comments); err != nil {
		return comment{}, false, err
	}
	return stored, true, nil
}

// find loads the comments of a release and looks one up.
func (c *commentStore) find(token, id string) ([]comment, int, error) {
	if !validToken(token) || !validToken(id) {
		return nil, 0, errCommentNotFound
	}
	comments, _, err := c.load(token)
	if err != nil {
		return nil, 0, err
	}
	i := commentIndex(comments, id)
	if i < 0 {
		return nil, 0, errCommentNotFound
	}
	return comments, i, nil
}

func (c *commentStore) setResolved(token, id string, resolved bool) (comment, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	comments, i, err := c.find(token, id)
	if err != nil {
		return comment{}, err
	}
	if comments[i].Parent != "" {
		return comment{}, errCommentInvalid
	}
	if comments[i].Resolved != resolved {
		comments[i].Resolved = resolved
		if err := c.save(token, comments); err != nil {
			return comment{}, err
		}
	}
	return comments[i], nil
}

// commentThread is a comment with its replies, and the digest that a
// confirmation to delete them is bound to.
func commentThread(comments []comment, id string) ([]comment, [sha256.Size]byte, error) {
	var thread []comment
	for _, m := range comments {
		if m.ID == id || m.Parent == id {
			thread = append(thread, m)
		}
	}
	data, err := json.Marshal(thread)
	if err != nil {
		return nil, [sha256.Size]byte{}, errCommentsUnreadable
	}
	return thread, sha256.Sum256(data), nil
}

func (c *commentStore) thread(token, id string) ([]comment, [sha256.Size]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	comments, _, err := c.find(token, id)
	if err != nil {
		return nil, [sha256.Size]byte{}, err
	}
	return commentThread(comments, id)
}

func (c *commentStore) remove(token, id string, want *[sha256.Size]byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	comments, _, err := c.find(token, id)
	if err != nil {
		return err
	}
	thread, digest, err := commentThread(comments, id)
	if err != nil {
		return err
	}
	if want != nil && *want != digest {
		return errCommentChanged
	}
	rest := slices.DeleteFunc(comments, func(m comment) bool { return m.ID == id || m.Parent == id })
	if err := c.save(token, rest); err != nil {
		return err
	}
	// The comments are gone now. An image that stays is unclaimed: it is not
	// served, and the sweep removes it.
	gone := map[string]bool{}
	for _, m := range thread {
		if m.Screenshot != "" {
			gone[m.Screenshot] = true
		}
	}
	if len(gone) == 0 {
		return nil
	}
	failed := func() { auditLine("comments", 500, "", "", "could not remove a screenshot") }
	entries, err := c.imageEntries(token) // never through a link
	if err != nil {
		failed()
	}
	for _, e := range entries {
		if id, ok := screenshotName(e.Name()); ok && gone[id] {
			err := os.Remove(filepath.Join(c.images(token), e.Name()))
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				failed()
			}
		}
	}
	return nil
}

var (
	pngMagic  = []byte("\x89PNG\r\n\x1a\n")
	jpegMagic = []byte("\xff\xd8\xff")
)

func commentImageType(data []byte) string {
	switch {
	case bytes.HasPrefix(data, pngMagic):
		return "image/png"
	case bytes.HasPrefix(data, jpegMagic):
		return "image/jpeg"
	}
	return ""
}

// decodeCommentImage checks the dimensions before it allocates any pixels.
func decodeCommentImage(contentType string, data []byte) (image.Image, error) {
	config, decode := png.DecodeConfig, png.Decode
	if contentType == "image/jpeg" {
		config, decode = jpeg.DecodeConfig, jpeg.Decode
	}
	cfg, err := config(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > commentImageSide || cfg.Height > commentImageSide {
		return nil, errCommentImage
	}
	return decode(bytes.NewReader(data))
}

// cappedBuffer stops an encoder as soon as its result cannot be stored.
type cappedBuffer struct{ bytes.Buffer }

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > commentImageStored {
		return 0, errCommentImageLarge
	}
	return b.Buffer.Write(p)
}

func encodeCommentImage(img image.Image) ([]byte, error) {
	encode := func(f func(io.Writer) error) ([]byte, error) {
		var out cappedBuffer
		if err := f(&out); err != nil {
			return nil, err
		}
		return out.Bytes(), nil
	}
	out, err := encode(func(w io.Writer) error { return png.Encode(w, img) })
	if !errors.Is(err, errCommentImageLarge) {
		return out, err
	}
	// JPEG has no transparency, which would turn black.
	if o, ok := img.(interface{ Opaque() bool }); !ok || !o.Opaque() {
		flat := image.NewRGBA(img.Bounds())
		draw.Draw(flat, flat.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
		draw.Draw(flat, flat.Bounds(), img, img.Bounds().Min, draw.Over)
		img = flat
	}
	for _, quality := range []int{85, 70} {
		out, err = encode(func(w io.Writer) error { return jpeg.Encode(w, img, &jpeg.Options{Quality: quality}) })
		if !errors.Is(err, errCommentImageLarge) {
			return out, err
		}
	}
	return nil, errCommentLimit
}

// prepareImage re-encodes an upload, which leaves only the pixels. The result
// is a PNG, or a JPEG when the PNG is too large.
func (c *commentStore) prepareImage(contentType string, data []byte) (out []byte, err error) {
	if len(data) > commentImageInput {
		return nil, errCommentLimit
	}
	if t := commentImageType(data); t == "" || t != contentType {
		return nil, errCommentImage
	}
	if !c.imaging.TryLock() {
		return nil, errCommentBusy
	}
	defer c.imaging.Unlock()
	defer func() {
		if recover() != nil {
			out, err = nil, errCommentImage
		}
	}()
	img, err := c.decode(contentType, data)
	if err != nil {
		return nil, errCommentImage
	}
	out, err = encodeCommentImage(img)
	if err != nil && !errors.Is(err, errCommentLimit) {
		return nil, errCommentImage
	}
	return out, err
}

// writeImage is writePrivateJSON for bytes, with the same temporary name.
func writeImage(path string, data []byte) (err error) {
	if err = noSymlinkAncestors(path, true); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".state-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// imageEntries lists the directory of a release, never through a link.
func (c *commentStore) imageEntries(token string) ([]os.DirEntry, error) {
	st, err := os.Lstat(c.images(token))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !st.IsDir() {
		return nil, errCommentsUnreadable
	}
	return os.ReadDir(c.images(token))
}

// screenshotName is the id in the name of a stored screenshot.
func screenshotName(name string) (string, bool) {
	for _, x := range commentExtensions {
		if id, ok := strings.CutSuffix(name, x.ext); ok && validToken(id) {
			return id, true
		}
	}
	return "", false
}

func (c *commentStore) addScreenshot(token string, data []byte, now time.Time) (string, error) {
	contentType := commentImageType(data)
	if contentType == "" {
		return "", errCommentImage
	}
	if len(data) > commentImageStored {
		return "", errCommentLimit
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.exists(token); err != nil {
		return "", err
	}
	if _, _, err := c.load(token); err != nil {
		return "", err
	}
	entries, err := c.imageEntries(token)
	if err != nil {
		return "", err
	}
	stored := 0
	for _, e := range entries {
		if _, ok := screenshotName(e.Name()); ok {
			stored++
		}
	}
	if stored >= commentMaxScreenshots {
		return "", errCommentLimit
	}
	id, err := newToken()
	if err != nil {
		return "", err
	}
	if err := os.Mkdir(c.images(token), 0700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	if err := syncDir(c.dir); err != nil {
		return "", err
	}
	path := filepath.Join(c.images(token), id)
	for _, x := range commentExtensions {
		if x.contentType == contentType {
			path += x.ext
		}
	}
	// The sweep ages an unclaimed screenshot by this time.
	if err := writeImage(path, data); err != nil {
		return "", err
	}
	if err := os.Chtimes(path, now, now); err != nil {
		return "", err
	}
	return id, nil
}

func (c *commentStore) image(token, id string) ([]byte, string, error) {
	if !validToken(token) || !validToken(id) { // both name files
		return nil, "", errCommentNotFound
	}
	for _, x := range commentExtensions {
		data, err := readPrivateFile(filepath.Join(c.images(token), id+x.ext), commentImageStored)
		if err == nil {
			return data, x.contentType, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, "", errCommentsUnreadable
		}
	}
	return nil, "", errCommentNotFound
}

func (c *commentStore) screenshot(token, id string) ([]byte, string, error) {
	if !validToken(token) || !validToken(id) {
		return nil, "", errCommentNotFound
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	comments, _, err := c.load(token)
	if err != nil {
		return nil, "", err
	}
	// Only what a comment names: a crash can leave a file behind.
	if !slices.ContainsFunc(comments, func(m comment) bool { return m.Screenshot == id }) {
		return nil, "", errCommentNotFound
	}
	return c.image(token, id)
}

func (c *commentStore) open(token string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.counts[token]
}

// gone is true only when the release is certainly not there. A missing public
// directory says nothing about one release.
func (c *commentStore) gone(token string) (bool, error) {
	if st, err := os.Lstat(c.public); err != nil || !st.IsDir() {
		return false, errCommentsUnreadable
	}
	_, err := os.Lstat(filepath.Join(c.public, token))
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	return false, err
}

func (c *commentStore) forget(token string) error {
	if !validToken(token) {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if gone, err := c.gone(token); !gone {
		return err
	}
	return c.drop(token)
}

// drop deletes all data of a release. removePrivateTree never follows links.
func (c *commentStore) drop(token string) error {
	if err := os.Remove(c.path(token)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		c.recount(token)
		return err
	}
	delete(c.counts, token)
	if _, err := os.Lstat(c.images(token)); err == nil {
		if err := removePrivateTree(c.images(token)); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return syncDir(c.dir)
}

// commentLeftover is the temporary file of an interrupted write.
func commentLeftover(e os.DirEntry) bool {
	n, ok := strings.CutPrefix(e.Name(), ".state-")
	return ok && e.Type().IsRegular() && tempSuffix(n)
}

func (c *commentStore) sweep(now time.Time) error {
	tokens, err := c.sweepRoot()
	errs := []error{err}
	for token := range tokens {
		errs = append(errs, c.sweepRelease(token, now))
	}
	return errors.Join(errs...)
}

// sweepRoot removes leftovers beside the files and names the releases that have
// data. Every write holds the mutex, so no temporary file is in use.
func (c *commentStore) sweepRoot() (map[string]bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return nil, err
	}
	tokens, errs := map[string]bool{}, []error{}
	for _, e := range entries {
		if commentLeftover(e) {
			errs = append(errs, os.Remove(filepath.Join(c.dir, e.Name())))
		} else if t, ok := strings.CutSuffix(e.Name(), ".json"); ok && validToken(t) {
			tokens[t] = true
		} else if e.IsDir() && validToken(e.Name()) {
			tokens[e.Name()] = true
		}
	}
	return tokens, errors.Join(errs...)
}

func (c *commentStore) sweepRelease(token string, now time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	gone, err := c.gone(token)
	if err != nil {
		return err
	}
	if gone {
		return c.drop(token)
	}
	// Without readable comments no screenshot is known to be unclaimed.
	comments, _, damaged := c.load(token)
	claimed := map[string]bool{}
	for _, m := range comments {
		claimed[m.Screenshot] = true
	}
	entries, err := c.imageEntries(token)
	errs := []error{err}
	for _, e := range entries {
		remove := commentLeftover(e)
		if id, ok := screenshotName(e.Name()); ok && damaged == nil && !claimed[id] && e.Type().IsRegular() {
			st, err := e.Info()
			errs = append(errs, err)
			remove = err == nil && now.Sub(st.ModTime()) > commentUnclaimedAge
		}
		if remove {
			errs = append(errs, os.Remove(filepath.Join(c.images(token), e.Name())))
		}
	}
	return errors.Join(errs...)
}
