package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// Caddy serves files straight from disk and nothing may rewrite a page on the
// way out. So while a release has comments on, visitors are served a second
// tree, the view, at <releaseDir>/.views/VIEW/TOKEN: HTML pages are copies with
// one script tag appended, everything else is a hard link to the original.
// releaseDir keeps meaning the originals, which downloads and updates use. A
// view lives inside its content tree and goes away with it.
//
// A link shares the original's inode, so nothing here may write to or change
// the mode of a linked file. Only directories and the files created here get
// their modes set.

const (
	viewsDir = ".views"
	// reservedCommentsName is the path the comment API is served under.
	reservedCommentsName = "_fserver-comments"
	reservedNameReason   = "the name " + reservedCommentsName + " is reserved for visitor comments"
	// pendingView stands for the token of a release that has none yet.
	pendingView = "pending"

	// A browser moves a script that follows </html> into the body, so the tag
	// can simply follow the last byte and no HTML parser is needed.
	commentTag = `<script src="/_fserver-comments.js" defer></script>`
	// A <base> element redirects a root-relative address, so such a page gets
	// a loader that names the origin itself.
	commentLoader = `<script>(function(){var s=document.createElement("script");s.src=location.origin+"/_fserver-comments.js";(document.head||document.documentElement).appendChild(s)})()</script>`

	maxUncommentable = 20
)

var (
	errCommentsNeedPassword = errors.New("comments need a visitor password")
	errCommentsPassword     = errors.New("cannot remove the password while comments are on")
	errCommentsName         = errors.New("release content uses the reserved name " + reservedCommentsName)
	errCommentsBusy         = errors.New("release changed while comments were being prepared")
	errCommentsSpace        = errors.New("insufficient free disk space")
)

var (
	basePattern     = regexp.MustCompile(`(?i)<base[\s/>]`)
	framesetPattern = regexp.MustCompile(`(?i)<frameset[\s/>]`)
	cspPattern      = regexp.MustCompile(`(?i)<meta\s[^>]*http-equiv\s*=\s*["']?\s*content-security-policy["'\s/>]`)
)

// servedRoot is what Caddy serves visitors from, relative to public. The
// request path stays /TOKEN/... in both trees.
func (m manifest) servedRoot() string {
	if !m.Comments || m.View == "" {
		return m.contentRoot()
	}
	return path.Join(m.contentRoot(), m.Token, viewsDir, m.View)
}

func (s *store) viewDir(m manifest) string {
	return filepath.Join(s.releaseDir(m), viewsDir, m.View, m.Token)
}

// copyIntact reports whether a release with comments has the copy to serve.
// A missing or damaged copy is not served and set_comments builds a new one; it
// stops nothing that the owner does with the release.
func (s *store) copyIntact(m manifest) bool { return m.View != "" && s.checkView(m) == nil }

// checkView looks at the copy that a manifest selects, before it is served.
func (s *store) checkView(m manifest) error {
	if m.View == "" {
		return nil
	}
	if !validToken(m.View) {
		return fmt.Errorf("invalid commented copy")
	}
	if err := noSymlinkAncestors(s.viewDir(m), false); err != nil {
		return err
	}
	if st, err := os.Lstat(s.viewDir(m)); err != nil || !st.IsDir() {
		return fmt.Errorf("commented copy is not a real directory")
	}
	return nil
}

func isHTML(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	return ext == ".html" || ext == ".htm"
}

type pageTraits struct {
	// wide is a UTF-16 or UTF-32 byte order mark: ASCII appended to such a
	// page would not be read as a tag.
	wide, base, frameset, csp bool
}

// uncommentable reports whether the script cannot be expected to run.
func (t pageTraits) uncommentable() bool { return t.wide || t.frameset || t.csp }

func wideBOM(head []byte) bool {
	return bytes.HasPrefix(head, []byte{0xff, 0xfe}) || bytes.HasPrefix(head, []byte{0xfe, 0xff}) ||
		bytes.HasPrefix(head, []byte{0, 0, 0xfe, 0xff})
}

// scanPage copies a page to w and notes what matters about it. Matches longer
// than the overlap kept between two reads are not looked for.
func scanPage(ctx context.Context, w io.Writer, r io.Reader) (t pageTraits, n int64, err error) {
	const overlap = 4096
	buf := make([]byte, overlap+64<<10)
	kept := 0
	for first := true; ; first = false {
		if err = ctx.Err(); err != nil {
			return t, n, err
		}
		read, e := io.ReadFull(r, buf[kept:])
		if read > 0 {
			if _, err = w.Write(buf[kept : kept+read]); err != nil {
				return t, n, err
			}
			n += int64(read)
		}
		data := buf[:kept+read]
		if first {
			t.wide = wideBOM(data)
		}
		t.base = t.base || basePattern.Match(data)
		t.frameset = t.frameset || framesetPattern.Match(data)
		t.csp = t.csp || cspPattern.Match(data)
		if e == io.EOF || e == io.ErrUnexpectedEOF {
			return t, n, nil
		}
		if e != nil {
			return t, n, e
		}
		kept = copy(buf, data[max(0, len(data)-overlap):])
	}
}

func openStored(name string) (*os.File, error) {
	return os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

func readTraits(ctx context.Context, name string) (pageTraits, error) {
	f, err := openStored(name)
	if err != nil {
		return pageTraits{}, err
	}
	defer f.Close()
	t, _, err := scanPage(ctx, io.Discard, f)
	return t, err
}

type viewEntry struct {
	rel  string
	dir  bool
	page bool // copied and tagged, not linked
}

// viewPlan lists what the copy of the originals at src consists of, and the
// bytes and inodes it can take at most.
func viewPlan(ctx context.Context, src string) (plan []viewEntry, size, inodes uint64, err error) {
	const block, dirEntry = 4096, 264 // the longest name's entry
	pages := map[string]bool{}
	size, inodes = 2*block, 2 // the copy's own directory and .views
	err = filepath.WalkDir(src, func(p string, d fs.DirEntry, e error) error {
		if e = errors.Join(e, ctx.Err()); e != nil || p == src {
			return e
		}
		rel, e := filepath.Rel(src, p)
		if e != nil {
			return e
		}
		// Publishing refuses dot names, so these are the server's own. Only the
		// SPA marker belongs to the content.
		if strings.HasPrefix(d.Name(), ".") && rel != ".fserver-spa" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		entry := viewEntry{rel: rel, dir: d.IsDir()}
		size += dirEntry
		switch {
		case d.IsDir():
			size, inodes = size+block, inodes+1
		case !d.Type().IsRegular():
			return fmt.Errorf("invalid stored content")
		case isHTML(rel):
			f, e := openStored(p)
			if e != nil {
				return e
			}
			head := make([]byte, 4)
			n, e := io.ReadFull(f, head)
			st, statErr := f.Stat()
			f.Close()
			if e != nil && e != io.EOF && e != io.ErrUnexpectedEOF || statErr != nil {
				return errors.Join(e, statErr)
			}
			if entry.page = !wideBOM(head[:n]); entry.page {
				pages[rel] = true
				// The page and its two sidecars, none larger than the page.
				size += 3*(uint64(st.Size())+uint64(len(commentLoader))+block) + 2*dirEntry
				inodes += 3
			}
		}
		plan = append(plan, entry)
		return nil
	})
	if err != nil {
		return nil, 0, 0, err
	}
	// The sidecars of a tagged page are made anew, never linked.
	kept := plan[:0]
	for _, entry := range plan {
		if ext := filepath.Ext(entry.rel); !entry.dir && (ext == ".gz" || ext == ".br") && pages[strings.TrimSuffix(entry.rel, ext)] {
			continue
		}
		kept = append(kept, entry)
	}
	return kept, size, inodes, nil
}

// roomForView keeps the second copy of the pages out of the publishing reserve,
// counting the copies that are being built now: each would otherwise see the
// same free space. The caller releases its claim when its build ends.
func (s *store) roomForView(size, inodes uint64) (release func(), _ error) {
	s.viewMu.Lock()
	defer s.viewMu.Unlock()
	var st syscall.Statfs_t
	if err := syscall.Statfs(s.staging, &st); err != nil {
		return nil, err
	}
	free, reserve := uint64(st.Bavail)*uint64(st.Bsize), s.minFree
	if free < reserve || free-reserve < s.viewBytes+size ||
		st.Files > 0 && uint64(st.Ffree) < uint64(minFreeInodes)+s.viewInodes+inodes {
		return nil, errCommentsSpace
	}
	s.viewBytes, s.viewInodes = s.viewBytes+size, s.viewInodes+inodes
	return func() {
		s.viewMu.Lock()
		defer s.viewMu.Unlock()
		s.viewBytes, s.viewInodes = s.viewBytes-size, s.viewInodes-inodes
	}, nil
}

// buildView writes the frozen, durable commented copy of the originals at src
// to dst, which must not exist and lies in private staging.
func (s *store) buildView(ctx context.Context, src, dst string) error {
	plan, size, inodes, err := viewPlan(ctx, src)
	if err != nil {
		return err
	}
	release, err := s.roomForView(size, inodes)
	if err != nil {
		return err
	}
	defer release()
	if err = os.Mkdir(dst, 0700); err != nil {
		return err
	}
	dirs := []string{dst}
	for _, entry := range plan {
		if err = ctx.Err(); err != nil {
			return err
		}
		from, to := filepath.Join(src, entry.rel), filepath.Join(dst, entry.rel)
		switch {
		case entry.dir:
			if err = os.Mkdir(to, 0700); err == nil {
				dirs = append(dirs, to)
			}
		case entry.page:
			err = s.writePage(ctx, from, to)
		default:
			err = os.Link(from, to)
		}
		if err != nil {
			return err
		}
	}
	// Deepest first, so that a directory is durable before it is named.
	for i := len(dirs) - 1; i >= 0; i-- {
		if err = errors.Join(os.Chmod(dirs[i], 0555), s.syncDir(dirs[i])); err != nil {
			return err
		}
	}
	return nil
}

// writePage copies one page and appends the script. The copy is a new file, so
// its size, modification time and with them Caddy's ETag (made of the two)
// differ from the original's: a cached original never validates against it.
func (s *store) writePage(ctx context.Context, from, to string) (err error) {
	in, err := openStored(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	size, err := func() (int64, error) {
		traits, n, err := scanPage(ctx, out, in)
		if err != nil {
			return 0, err
		}
		tag := commentTag
		if traits.base {
			tag = commentLoader
		}
		if _, err = io.WriteString(out, tag); err != nil {
			return 0, err
		}
		return n + int64(len(tag)), syncFrozen(out)
	}()
	if err = errors.Join(err, out.Close()); err != nil {
		return err
	}
	if size >= 1024 && compressible(to) {
		return s.compressContext(ctx, to)
	}
	return nil
}

// stageView builds a fresh view inside a staged release, under the token the
// release has or, for a new one, under pendingView.
func (s *store) stageView(ctx context.Context, r *stagedRelease, name string) error {
	view, err := newToken()
	if err != nil {
		return err
	}
	views := filepath.Join(r.dir, viewsDir)
	if err = os.Mkdir(views, 0700); err != nil {
		return err
	}
	if err = os.Mkdir(filepath.Join(views, view), 0755); err != nil {
		return err
	}
	if err = s.buildView(ctx, r.dir, filepath.Join(views, view, name)); err != nil {
		return err
	}
	r.view = view
	return errors.Join(os.Chmod(views, 0555), s.syncDir(views), s.syncDir(r.dir))
}

// sealView gives the staged view its token's name and freezes it.
func (s *store) sealView(r *stagedRelease, token string) error {
	if r.view == "" {
		return nil
	}
	dir := filepath.Join(r.dir, viewsDir, r.view)
	if _, err := os.Lstat(filepath.Join(dir, pendingView)); err == nil {
		if err = os.Rename(filepath.Join(dir, pendingView), filepath.Join(dir, token)); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return errors.Join(os.Chmod(dir, 0555), s.syncDir(dir))
}

// updateNeedsView is the choice of an update as it looks before the lock, so
// that the view can be built without holding it. replaceLocked decides again.
func (s *store) updateNeedsView(ctx context.Context, o releaseOptions) (bool, error) {
	if o.Comments != nil && !*o.Comments {
		return false, nil
	}
	unlock, err := s.lockContext(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	m, err := s.activeManifest(o.Replace)
	if err != nil || m.account() != accountOf(o.Owner) || o.Comments == nil && !m.Comments {
		return false, nil // replaceLocked reports what is wrong
	}
	if o.Policy != nil {
		return o.Policy.Protected, nil
	}
	p, err := s.policy(m.Token)
	return err == nil && p.Protected, nil
}

// commentsAllowed checks, under the lock, that an update may keep or turn on
// comments with the policy that will be in effect.
func (s *store) commentsAllowed(token string, next *accessPolicy) error {
	if next == nil {
		current, err := s.policy(token)
		if err != nil {
			return errors.Join(errPolicyUnreadable, err)
		}
		next = &current
	}
	if !next.Protected {
		return errCommentsNeedPassword
	}
	return nil
}

// uncommentable lists pages of a release with comments that cannot be expected
// to show them. It reads the originals, so it also answers for a repeated call.
// It stops when ctx is cancelled.
func (s *store) uncommentable(ctx context.Context, m manifest) []string {
	if !m.Comments {
		return nil
	}
	var names []string
	root := s.releaseDir(m)
	// The list is advice: content that goes away meanwhile only shortens it.
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, e error) error {
		if e = errors.Join(e, ctx.Err()); e != nil {
			return e
		}
		if p != root && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !isHTML(p) {
			return nil
		}
		t, err := readTraits(ctx, p)
		if err != nil || !t.uncommentable() {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if names = append(names, filepath.ToSlash(rel)); len(names) == maxUncommentable {
			return filepath.SkipAll
		}
		return nil
	})
	return names
}

// commentTarget reads a release that account may change comments on. The
// caller holds the store lock.
func (s *store) commentTarget(token, account string) (manifest, error) {
	m, err := s.activeManifest(token)
	if err != nil {
		return manifest{}, err
	}
	if m.account() != accountOf(account) {
		return manifest{}, errNotOwner
	}
	if m.expired(time.Now()) {
		return manifest{}, fmt.Errorf("release %s %w", token, errNotActive)
	}
	return m, nil
}

// setComments turns comments on or off. Asking for the state a release already
// has succeeds, after making sure that state is on disk. Turning on also
// replaces a damaged copy.
func (s *store) setComments(ctx context.Context, token, account string, on bool) (manifest, error) {
	m, drop, done, err := s.beginComments(ctx, token, account, on)
	defer drop()
	if done || err != nil {
		return m, err
	}
	// Built without the lock, in a directory startup removes after a crash.
	stage, err := os.MkdirTemp(s.staging, "release-")
	if err != nil {
		return m, err
	}
	defer removeStage(stage)
	view, err := newToken()
	if err != nil {
		return m, err
	}
	built := filepath.Join(stage, view)
	if err = os.Mkdir(built, 0755); err == nil {
		err = s.buildView(ctx, s.releaseDir(m), filepath.Join(built, token))
	}
	buildErr := err
	// Registered before the unlock, so that it runs after it.
	retired := func() {}
	defer func() { retired() }()
	unlock, err := s.lockContext(ctx)
	if err != nil {
		return m, errors.Join(buildErr, err)
	}
	defer unlock()
	now, err := s.commentTarget(token, account)
	if err != nil {
		return manifest{}, err
	}
	p, err := s.policy(token)
	sameExpiry := now.ExpiresAt == nil && m.ExpiresAt == nil || now.ExpiresAt != nil && m.ExpiresAt != nil && now.ExpiresAt.Equal(*m.ExpiresAt)
	if err != nil || !p.Protected || now.Revision != m.Revision || !sameExpiry {
		return now, errCommentsBusy
	}
	if now.Comments && s.copyIntact(now) {
		return now, s.syncDir(s.manifests) // another call got there first
	}
	// A failed build of content that did not change is its own failure.
	if buildErr != nil {
		return now, buildErr
	}
	result, err := s.installViewLocked(now, view, built)
	if err == nil && now.View != "" { // the damaged copy that was replaced
		retired = s.retireViewLocked(result, now.View)
	}
	return result, err
}

// beginComments does everything setComments can under one lock: all refusals,
// and the whole of turning off. done means there is nothing to build. drop
// deletes what was taken out of the release, and runs without the lock.
func (s *store) beginComments(ctx context.Context, token, account string, on bool) (m manifest, drop func(), done bool, err error) {
	drop = func() {}
	unlock, err := s.lockContext(ctx)
	if err != nil {
		return manifest{}, drop, false, err
	}
	defer unlock()
	m, err = s.commentTarget(token, account)
	if err != nil {
		return manifest{}, drop, false, err
	}
	if m.Comments == on && (!on || s.copyIntact(m)) {
		return m, drop, true, s.syncDir(s.manifests)
	}
	if !on {
		m, drop, err = s.removeViewLocked(m)
		return m, drop, true, err
	}
	p, err := s.policy(token)
	if err != nil {
		return m, drop, false, errors.Join(errPolicyUnreadable, err)
	}
	if !p.Protected {
		return m, drop, false, errCommentsNeedPassword
	}
	entries, err := os.ReadDir(s.releaseDir(m))
	if err != nil {
		return m, drop, false, err
	}
	for _, e := range entries {
		if strings.EqualFold(e.Name(), reservedCommentsName) {
			return m, drop, false, errCommentsName
		}
	}
	return m, drop, false, nil
}

// removeViewLocked selects the originals, then removes the view. The view stays
// until that is durable, because a power loss could bring the old manifest back.
// The returned drop deletes it and runs after the unlock.
func (s *store) removeViewLocked(old manifest) (m manifest, drop func(), _ error) {
	m, drop = old, func() {}
	m.Comments, m.View = false, ""
	if err := s.writeManifest(m); err != nil {
		return old, drop, err
	}
	if err := s.syncManifests(false); err != nil {
		return m, drop, err
	}
	if old.View != "" {
		drop = s.retireViewLocked(old, old.View)
	}
	return m, drop, nil
}

// retireViewLocked moves a copy that no manifest selects out of the content
// tree into staging, and returns how to delete it: a large tree takes long to
// delete, which the caller does after unlocking. Links are not followed. A
// failure leaves only unreachable data, which startup removes.
func (s *store) retireViewLocked(m manifest, view string) (drop func()) {
	failed := func() { auditLine("comments", 500, "", m.Token, "could not remove the commented copy") }
	stage := ""
	drop = func() {
		if stage != "" && removePrivateTree(stage) != nil {
			failed()
		}
	}
	tree := s.releaseDir(m)
	views := filepath.Join(tree, viewsDir)
	dir := filepath.Join(views, view)
	err := func() (err error) {
		st, err := os.Lstat(views)
		if errors.Is(err, fs.ErrNotExist) {
			return nil // already gone
		}
		if err != nil {
			return err
		}
		if err = os.Chmod(tree, 0755); err != nil {
			return err
		}
		defer func() { err = errors.Join(err, os.Chmod(tree, 0555)) }()
		// Damage can leave a file or a link here or below. It would be in the way
		// of the next copy; removing it follows nothing.
		if !st.IsDir() {
			return os.Remove(views)
		}
		if err = os.Chmod(views, 0755); err != nil {
			return err
		}
		defer func() {
			// Gone once empty; otherwise frozen again.
			if os.Remove(views) != nil {
				err = errors.Join(err, os.Chmod(views, 0555))
			}
		}()
		if st, err = os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		if !st.IsDir() {
			return os.Remove(dir)
		}
		if stage, err = os.MkdirTemp(s.staging, "release-"); err != nil {
			return err
		}
		// A directory needs write permission to get another parent.
		if err = os.Chmod(dir, 0700); err != nil {
			return err
		}
		if err = os.Rename(dir, filepath.Join(stage, view)); err != nil {
			return errors.Join(err, os.Chmod(dir, 0555))
		}
		return nil
	}()
	if err != nil {
		failed()
	}
	return drop
}

// installViewLocked moves a built view into the content tree, then selects it
// with the manifest. Everything is durable before the manifest names it.
func (s *store) installViewLocked(old manifest, view, built string) (result manifest, err error) {
	m := old
	m.Comments, m.View = true, view
	root := s.releaseDir(m)
	if err = os.Chmod(root, 0755); err != nil {
		return old, err
	}
	defer func() { err = errors.Join(err, os.Chmod(root, 0555)) }()
	views := filepath.Join(root, viewsDir)
	// A damaged copy can be a file or a link here; removing it follows nothing.
	if st, e := os.Lstat(views); old.View != "" && e == nil && !st.IsDir() {
		if err = os.Remove(views); err != nil {
			return old, err
		}
	}
	if err = mkdirPrivateTree(views, 0755); err != nil {
		return old, err
	}
	defer func() { err = errors.Join(err, os.Chmod(views, 0555)) }()
	dir := filepath.Join(views, view)
	if err = os.Rename(built, dir); err != nil {
		return old, err
	}
	committed := false
	defer func() {
		if !committed {
			removeStage(dir)
		}
	}()
	if err = errors.Join(os.Chmod(dir, 0555), s.syncDir(dir), s.syncDir(views), s.syncDir(root)); err != nil {
		return old, err
	}
	if err = s.writeManifest(m); err != nil {
		return old, err
	}
	committed = true
	return m, s.syncManifests(false)
}

// removeViews deletes the view directories of one content tree that match,
// recognised by exact name and type, and leaves the tree frozen.
func removeViews(tree string, match func(string) bool) (err error) {
	views := filepath.Join(tree, viewsDir)
	if st, e := os.Lstat(views); errors.Is(e, fs.ErrNotExist) || e == nil && !st.IsDir() {
		return nil
	} else if e != nil {
		return e
	}
	entries, err := os.ReadDir(views)
	if err != nil {
		return err
	}
	var found []string
	for _, e := range entries {
		if e.IsDir() && validToken(e.Name()) && match(e.Name()) {
			found = append(found, filepath.Join(views, e.Name()))
		}
	}
	if len(found) == 0 && len(entries) > 0 {
		return nil
	}
	if err = os.Chmod(tree, 0755); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.Chmod(tree, 0555)) }()
	if err = os.Chmod(views, 0755); err != nil {
		return err
	}
	for _, dir := range found {
		err = errors.Join(err, removePrivateTree(dir))
	}
	// Gone once empty; otherwise frozen again.
	if os.Remove(views) != nil {
		err = errors.Join(err, os.Chmod(views, 0555))
	}
	return err
}
