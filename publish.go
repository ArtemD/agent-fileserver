package main

import (
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Manifests count original files and bytes, not generated compression sidecars
// or the SPA marker. They intentionally contain no absolute source paths.
type manifest struct {
	Token            string    `json:"token"`
	URL              string    `json:"url"`
	Label            string    `json:"label"`
	CreatedAt        time.Time `json:"created_at"`
	SourceBasename   string    `json:"source_basename"`
	Files            int64     `json:"files"`
	Bytes            int64     `json:"bytes"`
	SPA              bool      `json:"spa"`
	OriginalFilename string    `json:"original_filename,omitempty"`
	// UpdatedAt is set when the content was replaced in place (same token).
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
	// ExpiresAt is when the link stops working; null never. Releases from
	// before expiry existed have no field and never expire.
	ExpiresAt *time.Time `json:"expires_at"`
	// AfterExpiry is "delete" when someone chose to have the files deleted at
	// expiry. Keep is stored as no value, and every other value means keep too.
	AfterExpiry string `json:"after_expiry,omitempty"`
	// Owner is the account that published the release, empty for the default
	// account (and every release from before accounts existed). Only keys of
	// that account can see or manage it. Never part of a release view.
	Owner string `json:"owner,omitempty"`
	// Revision selects immutable replacement content. Empty is the legacy tree.
	// This private storage field is never included in a release view.
	Revision string `json:"revision,omitempty"`
	// Comments is the release's choice to take visitor comments.
	Comments bool `json:"comments,omitempty"`
	// View names the commented copy that visitors are served. Private, like
	// Revision: never included in a release view.
	View string `json:"view,omitempty"`
}

// account is the account that owns the release.
func (m manifest) account() string { return accountOf(m.Owner) }

// errNotActive marks a token without an active release.
var errNotActive = errors.New("is not active")

// errPolicyUnreadable refuses to revive a release whose access is unknown.
var errPolicyUnreadable = errors.New("access policy cannot be read")

// errNotOwner refuses an in-place update of another account's release.
var errNotOwner = errors.New("release belongs to another account")

// The choices of after_expiry: what happens to the files once a release has
// expired. Keep is the default wherever nothing says otherwise.
const (
	afterExpiryKeep    = "keep"
	afterExpiryDelete  = "delete"
	defaultAfterExpiry = afterExpiryKeep
)

func validAfterExpiry(choice string) bool {
	return choice == afterExpiryKeep || choice == afterExpiryDelete
}

// storedAfterExpiry is the manifest form of a choice. Only the exact value
// "delete" deletes, so damage or a value from another version keeps.
func storedAfterExpiry(choice string) string {
	if choice == afterExpiryDelete {
		return afterExpiryDelete
	}
	return ""
}

// afterExpiry is the choice as views and prompts name it.
func (m manifest) afterExpiry() string {
	if m.AfterExpiry == afterExpiryDelete {
		return afterExpiryDelete
	}
	return afterExpiryKeep
}

// sweepable reports whether the sweeper may delete the release: it has expired
// and someone chose deletion.
func (m manifest) sweepable(now time.Time) bool {
	return m.expired(now) && m.afterExpiry() == afterExpiryDelete
}

// expired reports whether the release is past its expiry at now. Visitors are
// refused from that instant, whether or not its files are kept.
func (m manifest) expired(now time.Time) bool {
	return m.ExpiresAt != nil && !now.Before(*m.ExpiresAt)
}

type store struct {
	root, public, staging, manifests, trash, policies, baseURL string
	syncDir                                                    func(string) error // replaced in tests
	// expiryUnsynced: see syncManifests. The store lock orders its writers, but
	// that is a file lock, which Go does not count as synchronisation.
	expiryUnsynced atomic.Bool
	// minFree is the disk reserve a commented copy must leave, set once by the
	// API server.
	minFree uint64
	// The bytes and inodes of the commented copies being built, see roomForView.
	viewMu                sync.Mutex
	viewBytes, viewInodes uint64
}

func newStore(root, base string) (*store, error) {
	if root == "" {
		root = "/var/lib/agent-fileserver"
	}
	if base == "" {
		return nil, fmt.Errorf("FSERVER_BASE_URL is required (for example https://files.example.com)")
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" || strings.ContainsAny(base, "\r\n\t ") {
		return nil, fmt.Errorf("FSERVER_BASE_URL must be an absolute HTTPS URL without credentials, query, or fragment")
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	s := &store{root: root, public: filepath.Join(root, "public"), staging: filepath.Join(root, "staging"), manifests: filepath.Join(root, "manifests"), trash: filepath.Join(root, "trash"), policies: filepath.Join(root, "policies"), baseURL: strings.TrimRight(u.String(), "/"), syncDir: syncDir}
	if err = mkdirPrivateTree(root, 0755); err != nil {
		return nil, err
	}
	for _, d := range []struct {
		path string
		mode fs.FileMode
	}{{s.public, 0755}, {s.staging, 0700}, {s.manifests, 0700}, {s.trash, 0700}, {s.policies, 0700}} {
		if err = mkdirPrivateTree(d.path, d.mode); err != nil {
			return nil, err
		}
	}
	var dev uint64
	for i, p := range []string{s.public, s.staging, s.manifests, s.trash, s.policies} {
		st, e := os.Stat(p)
		if e != nil {
			return nil, e
		}
		d := uint64(st.Sys().(*syscall.Stat_t).Dev)
		if i == 0 {
			dev = d
		} else if dev != d {
			return nil, fmt.Errorf("public, staging, manifests, and trash must be on the same filesystem")
		}
	}
	return s, nil
}

func mkdirPrivateTree(path string, mode fs.FileMode) error {
	// Refuse symlinked configuration paths, including ancestors.
	if err := noSymlinkAncestors(path, true); err != nil {
		return err
	}
	if err := os.MkdirAll(path, mode); err != nil {
		return err
	}
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return fmt.Errorf("%q must be a real directory", path)
	}
	return os.Chmod(path, mode)
}

func noSymlinkAncestors(path string, allowMissing bool) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	for p := path; ; p = filepath.Dir(p) {
		st, e := os.Lstat(p)
		if e != nil && !(allowMissing && errors.Is(e, fs.ErrNotExist)) {
			return e
		}
		if e == nil && st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink %q is not allowed", p)
		}
		if filepath.Dir(p) == p {
			break
		}
	}
	return nil
}

// All cooperating CLI processes serialize only their metadata/rename operations;
// validation, copying and compression may proceed concurrently.
func (s *store) lock() (func(), error) {
	return s.lockContext(context.Background())
}
func (s *store) lockContext(ctx context.Context) (func(), error) {
	p := filepath.Join(s.manifests, ".publish.lock")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("invalid publisher lock file")
	}
	for {
		if err = ctx.Err(); err != nil {
			f.Close()
			return nil, err
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EAGAIN {
			f.Close()
			return nil, err
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			f.Close()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); _ = f.Close() }, nil
}

func newToken() (string, error) {
	b := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
func validToken(t string) bool {
	// The second test is implied by the loop; it is spelled out because code
	// scanning recognises it, and tokens name files.
	if len(t) != 22 || strings.Contains(t, "..") {
		return false
	}
	for _, c := range t {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func validateName(name string, isDir bool) error {
	lower := strings.ToLower(name)
	reason := ""
	switch {
	case strings.HasPrefix(name, "."):
		reason = "dotfiles and dotdirectories (including .env files) are forbidden"
	case isDir && lower == "node_modules":
		reason = "node_modules must not be published"
	case strings.SplitN(lower, ".", 2)[0] == "credentials" || strings.SplitN(lower, ".", 2)[0] == "secrets":
		reason = "credential and secret files/directories are forbidden"
	case lower == "id_rsa" || lower == "id_dsa" || lower == "id_ecdsa" || lower == "id_ed25519":
		reason = "private keys are forbidden"
	}
	if reason == "" {
		switch strings.ToLower(filepath.Ext(name)) {
		case ".map":
			reason = "source maps are forbidden"
		case ".env", ".pem", ".key", ".p12", ".pfx", ".kdbx", ".keystore":
			reason = "key and secret containers are forbidden"
		case ".php", ".php3", ".php4", ".php5", ".php7", ".php8", ".phtml", ".pht", ".phar", ".cgi", ".fcgi", ".pl", ".pm", ".py", ".pyc", ".pyo", ".rb", ".sh", ".bash", ".zsh", ".ps1":
			reason = "server-side source/scripts are forbidden to prevent accidental source disclosure"
		}
	}
	if reason != "" {
		return &sourceRefusal{entry: name, reason: reason}
	}
	return nil
}

// sourceRefusal is a publisher policy refusal of one path relative to the
// source, safe to report back to the uploader with the reason.
type sourceRefusal struct{ entry, reason string }

func (e *sourceRefusal) Error() string {
	return fmt.Sprintf("refusing %q: %s; prepare a clean static output directory", e.entry, e.reason)
}

type sourceFile struct {
	rel  string
	info fs.FileInfo
}
type sourcePlan struct {
	root     *os.Root
	files    []sourceFile
	dirs     []string
	name     string
	single   bool
	hasIndex bool
}

func inspectSource(source string) (*sourcePlan, error) {
	return inspectSourceContext(context.Background(), source)
}
func inspectSourceContext(ctx context.Context, source string) (_ *sourcePlan, err error) {
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(source)
	if err != nil {
		return nil, err
	}
	if err = noSymlinkAncestors(abs, false); err != nil {
		return nil, err
	}
	st, err := os.Lstat(abs)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() && !st.Mode().IsRegular() {
		return nil, fmt.Errorf("source must be a regular file or directory, not %s", st.Mode())
	}
	p := &sourcePlan{name: filepath.Base(abs), single: !st.IsDir()}
	if err = validateName(p.name, st.IsDir()); err != nil {
		return nil, err
	}
	rootPath := abs
	if p.single {
		rootPath = filepath.Dir(abs)
	}
	p.root, err = os.OpenRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			p.root.Close()
		}
	}()
	if p.single {
		ext := strings.ToLower(filepath.Ext(p.name))
		if ext == ".gz" || ext == ".br" {
			original := p.name[:len(p.name)-len(ext)]
			if _, e := p.root.Lstat(original); e == nil {
				return nil, &sourceRefusal{entry: p.name, reason: "precompressed sidecar next to its original; publish only the original, the server compresses it"}
			} else if !errors.Is(e, fs.ErrNotExist) {
				return nil, e
			}
		}
		if strings.EqualFold(p.name, reservedCommentsName) {
			return nil, &sourceRefusal{entry: p.name, reason: reservedNameReason}
		}
		p.files = []sourceFile{{p.name, st}}
		return p, nil
	}
	opened, err := p.root.Stat(".")
	if err != nil {
		return nil, err
	}
	if !os.SameFile(st, opened) {
		return nil, fmt.Errorf("source changed during validation")
	}
	var walk func(string) error
	walk = func(dir string) error {
		if e := ctx.Err(); e != nil {
			return e
		}
		// Open each validated directory as its own confined root. SameFile detects
		// directory substitutions before opening; descendants cannot escape it.
		before, e := p.root.Lstat(dir)
		if e != nil {
			return e
		}
		if !before.IsDir() {
			return fmt.Errorf("source directory %q changed during validation", dir)
		}
		dr, e := p.root.OpenRoot(dir)
		if e != nil {
			return e
		}
		defer dr.Close()
		after, e := dr.Stat(".")
		if e != nil {
			return e
		}
		if !os.SameFile(before, after) {
			return fmt.Errorf("source directory %q changed during validation", dir)
		}
		f, e := dr.Open(".")
		if e != nil {
			return e
		}
		entries, e := f.ReadDir(-1)
		f.Close()
		if e != nil {
			return e
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		names := map[string]bool{}
		for _, entry := range entries {
			names[entry.Name()] = true
		}
		for _, entry := range entries {
			if e := ctx.Err(); e != nil {
				return e
			}
			rel := filepath.Join(dir, entry.Name())
			if dir == "." && strings.EqualFold(entry.Name(), reservedCommentsName) {
				return &sourceRefusal{entry: rel, reason: reservedNameReason}
			}
			info, e := dr.Lstat(entry.Name())
			if e != nil {
				return e
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return &sourceRefusal{entry: filepath.ToSlash(rel), reason: "symbolic links are not allowed"}
			}
			if !info.IsDir() && !info.Mode().IsRegular() {
				return &sourceRefusal{entry: filepath.ToSlash(rel), reason: "special files (devices, sockets, FIFOs) are not allowed"}
			}
			if e = validateName(entry.Name(), info.IsDir()); e != nil {
				var refusal *sourceRefusal
				if errors.As(e, &refusal) {
					refusal.entry = filepath.ToSlash(rel)
				}
				return e
			}
			ext := strings.ToLower(filepath.Ext(entry.Name()))
			if !info.IsDir() && (ext == ".gz" || ext == ".br") && names[entry.Name()[:len(entry.Name())-len(ext)]] {
				return &sourceRefusal{entry: filepath.ToSlash(rel), reason: "precompressed sidecar next to its original; publish only the original, the server compresses it"}
			}
			if info.IsDir() {
				p.dirs = append(p.dirs, rel)
				if e = walk(rel); e != nil {
					return e
				}
			} else {
				p.files = append(p.files, sourceFile{rel, info})
				if rel == "index.html" {
					p.hasIndex = true
				}
			}
		}
		return nil
	}
	if err = walk("."); err != nil {
		return nil, err
	}
	return p, nil
}

func (s *store) publish(source, label string, spa bool) (manifest, string, error) {
	policy, err := makeAccessPolicy("")
	if err != nil {
		return manifest{}, "", err
	}
	return s.publishWithPolicy(source, label, spa, policy)
}
func (s *store) publishWithPolicyContext(ctx context.Context, source, label string, spa bool, policy accessPolicy) (manifest, string, error) {
	return s.publishRelease(ctx, source, releaseOptions{Label: label, SPA: spa, Policy: &policy})
}

// releaseOptions describe one publish. With Replace set, the content of that
// existing release is replaced: its token and root URL stay the same,
// a nil Policy keeps its access policy, an empty Label keeps its label,
// KeepExpiry keeps its expires_at and a nil AfterExpiry keeps its choice.
type releaseOptions struct {
	Label      string
	SPA        bool
	Policy     *accessPolicy
	ExpiresAt  *time.Time
	KeepExpiry bool
	// AfterExpiry is the choice to store; nil on a new release means keep.
	AfterExpiry *string
	Replace     string
	// Confirmation is checked while holding the release lock before an
	// in-place replacement changes the active release.
	Confirmation *releaseConfirmation
	// BeforeActivate records durable publish intent after the guarded target
	// check, immediately before a release becomes active or is changed.
	BeforeActivate func() error
	// Owner is the publishing account; empty means the default account.
	Owner string
	// Comments turns visitor comments on or off. nil means off on a new
	// release and keeps the choice on an update.
	Comments *bool
}

// stagedRelease is a validated, frozen private copy of a source, ready for the
// activation rename into a new release or immutable content revision.
type stagedRelease struct {
	dir, name        string
	single, hasIndex bool
	files, bytes     int64
	// view names the commented copy built inside dir, if any.
	view string
}

// releaseURL is where m is served, built from the current base URL at
// response time. The url stored in a manifest is never read: after the
// domain changes it would hand out the old host. A single file is served at
// /TOKEN/NAME; a website, and a lone index.html (the static server already
// serves it at the release root), at /TOKEN/.
func (s *store) releaseURL(m manifest) string {
	u := s.baseURL + "/" + m.Token + "/"
	if m.OriginalFilename != "" && m.OriginalFilename != "index.html" {
		u += url.PathEscape(m.OriginalFilename)
	}
	return u
}

func (s *store) stageRelease(ctx context.Context, source string, spa bool) (_ *stagedRelease, err error) {
	p, err := inspectSourceContext(ctx, source)
	if err != nil {
		return nil, err
	}
	defer p.root.Close()
	if spa && (p.single || !p.hasIndex) {
		return nil, fmt.Errorf("--spa requires a directory with a root index.html")
	}
	stage, err := os.MkdirTemp(s.staging, "release-")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			removeStage(stage)
		}
	}()
	r := &stagedRelease{dir: stage, name: p.name, single: p.single, hasIndex: p.hasIndex}
	for _, dir := range p.dirs {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		if err = os.Mkdir(filepath.Join(stage, dir), 0700); err != nil {
			return nil, err
		}
	}
	for _, file := range p.files {
		if err = copySourceContext(ctx, p.root, file, filepath.Join(stage, file.rel)); err != nil {
			return nil, err
		}
		r.files++
		r.bytes += file.info.Size()
		if file.info.Size() >= 1024 && compressible(file.rel) {
			if err = s.compressContext(ctx, filepath.Join(stage, file.rel)); err != nil {
				return nil, fmt.Errorf("compress %q: %w", file.rel, err)
			}
		}
	}
	if spa {
		if err = os.WriteFile(filepath.Join(stage, ".fserver-spa"), nil, 0600); err != nil {
			return nil, err
		}
	}
	if err = s.freeze(ctx, stage); err != nil {
		return nil, err
	}
	return r, nil
}

func (s *store) publishRelease(ctx context.Context, source string, o releaseOptions) (manifest, string, error) {
	m := manifest{}
	if err := ctx.Err(); err != nil {
		return m, "", err
	}
	if o.Policy == nil && o.Replace == "" {
		return m, "", fmt.Errorf("a new release needs an access policy")
	}
	if o.Policy != nil {
		if err := o.Policy.validate(); err != nil {
			return m, "", err
		}
	}
	if o.Replace != "" && !validToken(o.Replace) {
		return m, "", fmt.Errorf("invalid token: expected exactly 22 base64url characters")
	}
	comments := o.Comments != nil && *o.Comments
	if comments && o.Policy != nil && !o.Policy.Protected {
		return m, "", errCommentsNeedPassword
	}
	r, err := s.stageRelease(ctx, source, o.SPA)
	if err != nil {
		return m, "", err
	}
	// After activation the stage path is gone. A failed activation leaves
	// only private staging to remove here.
	defer removeStage(r.dir)
	name := pendingView
	if validToken(o.Replace) { // it names the copy's directory
		name = o.Replace
		if comments, err = s.updateNeedsView(ctx, o); err != nil {
			return m, "", err
		}
	} else if o.Replace != "" {
		comments = false // replaceLocked refuses it
	}
	if comments {
		if err = s.stageView(ctx, r, name); err != nil {
			return m, "", err
		}
	}
	unlock, err := s.lockContext(ctx)
	if err != nil {
		return m, "", err
	}
	defer unlock()
	if o.Replace != "" {
		m, err = s.replaceLocked(ctx, r, o)
	} else {
		m, err = s.activateLocked(ctx, r, o)
	}
	if err != nil {
		return m, "", err
	}
	warning := ""
	if !r.single && !r.hasIndex {
		warning = noRootWarning
	}
	return m, warning, nil
}

func (s *store) activateLocked(ctx context.Context, r *stagedRelease, o releaseOptions) (manifest, error) {
	m := manifest{Files: r.files, Bytes: r.bytes}
	token, err := s.availableToken()
	if err != nil {
		return m, err
	}
	m.Token = token
	m.Label = o.Label
	m.CreatedAt = time.Now().UTC()
	m.SourceBasename = r.name
	m.SPA = o.SPA
	m.ExpiresAt = o.ExpiresAt
	if o.AfterExpiry != nil {
		m.AfterExpiry = storedAfterExpiry(*o.AfterExpiry)
	}
	m.Owner = storedAccount(accountOf(o.Owner))
	if r.single {
		m.OriginalFilename = r.name
	}
	m.Comments, m.View = r.view != "", r.view
	m.URL = s.releaseURL(m)
	if err = s.sealView(r, token); err != nil {
		return m, err
	}
	if err = s.writeManifest(m); err != nil {
		return m, err
	}
	// Both private records are persisted before the only public activation rename.
	cleanupMetadata := func() error {
		return errors.Join(os.Remove(filepath.Join(s.manifests, token+".json")), os.Remove(filepath.Join(s.policies, token+".json")))
	}
	if err = writePrivateJSON(filepath.Join(s.policies, token+".json"), *o.Policy); err != nil {
		cleanupErr := os.Remove(filepath.Join(s.manifests, token+".json"))
		if removeErr := os.Remove(filepath.Join(s.policies, token+".json")); !errors.Is(removeErr, fs.ErrNotExist) {
			cleanupErr = errors.Join(cleanupErr, removeErr)
		}
		return m, errors.Join(err, cleanupErr)
	}
	if err = ctx.Err(); err != nil {
		return m, errors.Join(err, cleanupMetadata())
	}
	// The records above publish nothing by themselves, so a failure up to here
	// leaves no intent behind.
	if o.BeforeActivate != nil {
		if err = o.BeforeActivate(); err != nil {
			return m, errors.Join(err, cleanupMetadata())
		}
	}
	// Do not observe cancellation after activation begins: finish the bounded
	// rename/freeze transaction and report its known outcome to the caller.
	if err = os.Rename(r.dir, filepath.Join(s.public, token)); err != nil {
		cleanupErr := cleanupMetadata()
		return m, errors.Join(fmt.Errorf("activate release: %w", err), cleanupErr)
	}
	// Durable before anyone is told: after a power loss, startup removes what is
	// still in staging. Freeze last, because a frozen tree cannot be moved back.
	if err = errors.Join(s.syncDir(s.manifests), s.syncDir(s.public)); err == nil {
		err = os.Chmod(filepath.Join(s.public, token), 0555)
	}
	if err != nil {
		rollbackErr := os.Rename(filepath.Join(s.public, token), r.dir)
		if rollbackErr == nil {
			rollbackErr = cleanupMetadata()
		}
		return m, errors.Join(fmt.Errorf("freeze activated release %s: %w", m.URL, err), rollbackErr)
	}
	return m, nil
}

// contentRoot is relative to public and retains /TOKEN/ in the request path.
// A previously authorized root is never reused for replacement bytes.
func (m manifest) contentRoot() string {
	if m.Revision == "" {
		return "."
	}
	return m.Token + "/.revisions/" + m.Revision
}

func (s *store) releaseDir(m manifest) string {
	return filepath.Join(s.public, m.contentRoot(), m.Token)
}

// replaceLocked installs a fresh immutable revision, then selects it with the
// manifest. Authorization reads policy and manifest together under this lock.
// Persist the policy first so a crash cannot expose private replacement bytes.
func (s *store) replaceLocked(ctx context.Context, r *stagedRelease, o releaseOptions) (result manifest, err error) {
	old, err := s.activeManifest(o.Replace)
	if err != nil {
		return manifest{}, err
	}
	// The API refuses this earlier; re-checked under the lock as a backstop.
	if old.account() != accountOf(o.Owner) {
		return manifest{}, errNotOwner
	}
	if err = o.Confirmation.check(s, old); err != nil {
		return manifest{}, err
	}
	m := old
	if o.Comments != nil {
		m.Comments = *o.Comments
	}
	m.View = r.view
	m.Files, m.Bytes, m.SPA = r.files, r.bytes, o.SPA
	m.SourceBasename = r.name
	m.OriginalFilename = ""
	if r.single {
		m.OriginalFilename = r.name
	}
	m.URL = s.releaseURL(m)
	if o.Label != "" {
		m.Label = o.Label
	}
	now := time.Now().UTC()
	revived := old.expired(now)
	if revived {
		// Keeping the expiry of an expired release would publish to a dead link.
		if o.KeepExpiry {
			return old, fmt.Errorf("release %s %w", old.Token, errNotActive)
		}
		// Reviving a link needs known access; refuse before anything changes.
		if o.Policy == nil {
			if _, err = s.policy(old.Token); err != nil {
				return old, errors.Join(errPolicyUnreadable, err)
			}
		}
	}
	if m.Comments {
		if err = s.commentsAllowed(old.Token, o.Policy); err != nil {
			return old, err
		}
	}
	// The view was built from the choice before the lock.
	if m.Comments != (r.view != "") {
		return old, errCommentsBusy
	}
	if err = s.sealView(r, old.Token); err != nil {
		return old, err
	}
	if !o.KeepExpiry {
		m.ExpiresAt = o.ExpiresAt
	}
	m.AfterExpiry = storedAfterExpiry(m.AfterExpiry)
	if o.AfterExpiry != nil {
		m.AfterExpiry = storedAfterExpiry(*o.AfterExpiry)
	}
	m.UpdatedAt = &now
	m.Revision, err = newToken()
	if err != nil {
		return old, err
	}
	if err = ctx.Err(); err != nil {
		return old, err
	}
	if o.BeforeActivate != nil {
		if err = o.BeforeActivate(); err != nil {
			return old, err
		}
	}
	container := filepath.Join(s.public, m.Token)
	if err = os.Chmod(container, 0755); err != nil {
		return old, err
	}
	defer func() { err = errors.Join(err, os.Chmod(container, 0555)) }()
	revisions := filepath.Join(container, ".revisions")
	if err = mkdirPrivateTree(revisions, 0755); err != nil {
		return old, err
	}
	defer func() { err = errors.Join(err, os.Chmod(revisions, 0555)) }()
	revision := filepath.Join(revisions, m.Revision)
	// Mkdir, not MkdirAll: a revision name must never be reused.
	if err = os.Mkdir(revision, 0755); err != nil {
		return old, err
	}
	committed := false
	defer func() {
		if !committed {
			removeStage(revision)
		}
	}()
	if err = os.Rename(r.dir, s.releaseDir(m)); err != nil {
		return old, err
	}
	if err = os.Chmod(s.releaseDir(m), 0555); err != nil {
		return old, err
	}
	if err = os.Chmod(revision, 0555); err != nil {
		return old, err
	}
	// The new bytes must be durable before the manifest selects them.
	if err = errors.Join(s.syncDir(revision), s.syncDir(revisions), s.syncDir(container)); err != nil {
		return old, err
	}
	if o.Policy != nil {
		if err = writePrivateJSON(filepath.Join(s.policies, old.Token+".json"), *o.Policy); err != nil {
			return old, err
		}
	}
	if err = s.writeManifest(m); err != nil {
		return old, err
	}
	committed = true
	// Until the selection is durable, a power loss can bring the old manifest
	// back, so keep the bytes it names. They are private and only cost space.
	// If this update reopened an expired link, a power loss would also close it
	// again. If it moved or cancelled a scheduled deletion, the startup sweep would
	// even delete the release. In both cases a failure is reported.
	rescued := revived || old.ExpiresAt != nil && old.afterExpiry() == afterExpiryDelete &&
		(!o.KeepExpiry || m.afterExpiry() != afterExpiryDelete)
	if err = s.syncManifests(rescued); err != nil {
		if s.expiryUnsynced.Load() {
			return m, err
		}
		return m, nil
	}
	// A delayed reader can finish old bytes or get 404, never new bytes under
	// an old authorization. Cleanup failure leaves only unreachable old data.
	if old.Revision != "" {
		removeStage(filepath.Join(revisions, old.Revision))
	} else if entries, e := os.ReadDir(container); e == nil {
		for _, entry := range entries {
			if entry.Name() != ".revisions" {
				removeStage(filepath.Join(container, entry.Name()))
			}
		}
	}
	return m, nil
}

// setExpiry changes when a release expires; nil means never. Its choice of
// what happens then stays as it is.
func (s *store) setExpiry(token string, at *time.Time) (manifest, error) {
	return s.setExpiryConfirmed(token, at, nil, nil)
}

// setExpiryConfirmed also sets that choice unless it is nil, after checking the
// release state the user approved.
func (s *store) setExpiryConfirmed(token string, at *time.Time, choice *string, confirmation *releaseConfirmation) (manifest, error) {
	unlock, err := s.lock()
	if err != nil {
		return manifest{}, err
	}
	defer unlock()
	m, err := s.activeManifest(token)
	if err != nil {
		return m, err
	}
	if err = confirmation.check(s, m); err != nil {
		return m, err
	}
	// Reviving a link needs known access; refuse before the date changes.
	if m.expired(time.Now()) {
		if _, err = s.policy(token); err != nil {
			return m, errors.Join(errPolicyUnreadable, err)
		}
	}
	m.ExpiresAt = at
	m.AfterExpiry = storedAfterExpiry(m.AfterExpiry)
	if choice != nil {
		m.AfterExpiry = storedAfterExpiry(*choice)
	}
	if err = s.writeManifest(m); err != nil {
		return m, err
	}
	// A power loss must not bring back the old date or choice after success:
	// the startup sweep would delete a release that was just restored.
	return m, s.syncManifests(true)
}

// syncManifests makes manifest changes durable. A failure after an expiry change
// is remembered until a later sync succeeds, because a power loss until then can
// bring the old deletion date back. The caller holds the store lock.
func (s *store) syncManifests(expiryChanged bool) error {
	err := s.syncDir(s.manifests)
	s.expiryUnsynced.Store(err != nil && (expiryChanged || s.expiryUnsynced.Load()))
	return err
}

func (s *store) availableToken() (string, error) {
	for i := 0; i < 100; i++ {
		t, e := newToken()
		if e != nil {
			return "", e
		}
		free := true
		for _, path := range []string{filepath.Join(s.public, t), filepath.Join(s.trash, t), filepath.Join(s.manifests, t+".json"), filepath.Join(s.policies, t+".json")} {
			_, e = os.Lstat(path)
			if e == nil {
				free = false
				break
			}
			if !errors.Is(e, fs.ErrNotExist) {
				return "", e
			}
		}
		if free {
			return t, nil
		}
	}
	return "", fmt.Errorf("could not allocate a fresh release token")
}

func copySource(root *os.Root, src sourceFile, dst string) error {
	return copySourceContext(context.Background(), root, src, dst)
}
func copySourceContext(ctx context.Context, root *os.Root, src sourceFile, dst string) (err error) {
	if err = ctx.Err(); err != nil {
		return err
	}
	now, err := root.Lstat(src.rel)
	if err != nil {
		return err
	}
	if !now.Mode().IsRegular() || !os.SameFile(src.info, now) {
		return fmt.Errorf("source %q changed or became a symlink during copying", src.rel)
	}
	// O_NOFOLLOW also prevents a swapped-in symlink or FIFO from being opened.
	in, err := root.OpenFile(src.rel, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	opened, err := in.Stat()
	if err != nil {
		return err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(src.info, opened) {
		return fmt.Errorf("source %q changed during copying", src.rel)
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, out.Close()) }()
	// Copy only the validated size, then check for growth. This avoids a producer
	// appending forever without imposing an arbitrary legitimate-file size limit.
	n, err := io.CopyN(out, contextReader{ctx, in}, src.info.Size())
	if err != nil {
		return fmt.Errorf("copy %q: %w", src.rel, err)
	}
	var extra [1]byte
	count, e := in.Read(extra[:])
	if count != 0 || e != io.EOF {
		return fmt.Errorf("source %q changed size during copying", src.rel)
	}
	end, err := in.Stat()
	if err != nil {
		return err
	}
	if n != src.info.Size() || end.Size() != src.info.Size() || !end.ModTime().Equal(src.info.ModTime()) {
		return fmt.Errorf("source %q changed during copying", src.rel)
	}
	return syncFrozen(out)
}

// syncFrozen makes the bytes and the final read-only mode durable together, so
// that visitors can still read the file after a power loss.
func syncFrozen(f *os.File) error { return errors.Join(f.Chmod(0444), f.Sync()) }

func compressible(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".html", ".css", ".js", ".mjs", ".json", ".svg", ".txt", ".xml", ".csv", ".md", ".wasm":
		return true
	}
	return false
}

func (s *store) compress(src string) error { return s.compressContext(context.Background(), src) }
func (s *store) compressContext(ctx context.Context, src string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	original, err := os.Stat(src)
	if err != nil {
		return err
	}
	for _, kind := range []string{"gz", "br"} {
		tmp, err := os.CreateTemp(s.staging, "compress-")
		if err != nil {
			return err
		}
		name := tmp.Name()
		err = func() error {
			defer os.Remove(name)
			var e error
			if kind == "gz" {
				in, e := os.Open(src)
				if e != nil {
					tmp.Close()
					return e
				}
				z, e := gzip.NewWriterLevel(tmp, 6)
				if e != nil {
					in.Close()
					tmp.Close()
					return e
				}
				_, copyErr := io.Copy(z, contextReader{ctx, in})
				if e = errors.Join(copyErr, z.Close(), in.Close()); e != nil {
					tmp.Close()
					return e
				}
			} else {
				cmd := exec.CommandContext(ctx, "brotli", "-q", "6", "-c", "--", src)
				cmd.WaitDelay = 2 * time.Second
				cmd.Stdout = tmp
				var diagnostic strings.Builder
				cmd.Stderr = &diagnostic
				e = cmd.Run()
				if ctx.Err() != nil {
					e = errors.Join(e, ctx.Err())
				}
				if e != nil {
					e = fmt.Errorf("brotli -q 6 failed (install the brotli executable): %w: %s", e, strings.TrimSpace(diagnostic.String()))
				}
			}
			if e == nil {
				e = syncFrozen(tmp)
			}
			st, statErr := tmp.Stat()
			e = errors.Join(e, statErr, tmp.Close())
			if e != nil {
				return e
			}
			if st.Size() < original.Size() {
				return os.Rename(name, src+"."+kind)
			}
			return nil
		}()
		if err != nil {
			return err
		}
	}
	return nil
}

// freeze sets the final modes and makes them durable. Copied and compressed
// files already have theirs.
func (s *store) freeze(ctx context.Context, root string) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err = errors.Join(err, ctx.Err()); err != nil {
			return err
		}
		mode := fs.FileMode(0444)
		if d.IsDir() {
			mode = 0555
		}
		// Linux requires write permission on a moved directory when changing
		// its parent. Keep only the release root owner-writable until activation;
		// private staging is inaccessible to the HTTP server.
		if path == root {
			mode = 0755
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !d.IsDir() && info.Mode().Perm() == mode {
			return nil
		}
		return errors.Join(os.Chmod(path, mode), s.syncDir(path))
	})
}
func removeStage(path string) {
	// Releases may have been frozen before a later commit failure. Restore only
	// directory write permissions so private staging can always be removed.
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, e error) error {
		if e == nil && d.IsDir() {
			return os.Chmod(p, 0700)
		}
		return e
	})
	_ = os.RemoveAll(path)
}

// syncDir makes the names in a directory, or the mode of any file, survive a
// power loss.
func syncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func (s *store) writeManifest(m manifest) (err error) {
	f, err := os.CreateTemp(s.manifests, ".manifest-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(m); err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(s.manifests, m.Token+".json"))
}

func (s *store) activeManifest(token string) (manifest, error) {
	var m manifest
	if !validToken(token) {
		return m, fmt.Errorf("invalid token: expected exactly 22 base64url characters")
	}
	st, err := os.Lstat(filepath.Join(s.public, token))
	if errors.Is(err, fs.ErrNotExist) {
		return m, fmt.Errorf("release %s %w", token, errNotActive)
	}
	if err != nil {
		return m, err
	}
	if !st.IsDir() {
		return m, fmt.Errorf("release %s is not a real directory", token)
	}
	dir, err := os.OpenRoot(s.manifests)
	if err != nil {
		return m, err
	}
	defer dir.Close()
	// O_NONBLOCK: a FIFO in place of a manifest must not hang while locked.
	f, err := dir.OpenFile(token+".json", os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return m, err
	}
	defer f.Close()
	if st, err = f.Stat(); err != nil || !st.Mode().IsRegular() {
		return m, fmt.Errorf("manifest of %s is not a regular file", token)
	}
	// os.Root follows links that stay in the directory, despite O_NOFOLLOW.
	if named, e := dir.Lstat(token + ".json"); e != nil || !os.SameFile(named, st) {
		return m, fmt.Errorf("manifest of %s is a link or was replaced", token)
	}
	if err = json.NewDecoder(f).Decode(&m); err != nil {
		return m, err
	}
	if m.Token != token {
		return m, fmt.Errorf("manifest token mismatch for %s", token)
	}
	if m.Revision != "" {
		if !validToken(m.Revision) {
			return m, fmt.Errorf("invalid content revision")
		}
		if err = noSymlinkAncestors(s.releaseDir(m), false); err != nil {
			return m, err
		}
		if st, err = os.Lstat(s.releaseDir(m)); err != nil || !st.IsDir() {
			return m, fmt.Errorf("content revision is not a real directory")
		}
	}
	// Only the name: a damaged copy is refused where it is served, and must not
	// keep the owner from updating, repairing or deleting the release.
	if m.View != "" && !validToken(m.View) {
		return m, fmt.Errorf("invalid commented copy")
	}
	m.URL = s.releaseURL(m)
	return m, nil
}
func (s *store) info(token string) (manifest, error) {
	unlock, err := s.lock()
	if err != nil {
		return manifest{}, err
	}
	defer unlock()
	return s.activeManifest(token)
}

// scanLocked reads every active release, newest first. It goes past a release
// whose manifest cannot be read and returns its token, so one damaged manifest
// hides only its own release. The caller holds the publisher lock.
func (s *store) scanLocked() (releases []manifest, unreadable []string, _ error) {
	entries, err := os.ReadDir(s.public)
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range entries {
		if !validToken(entry.Name()) || !entry.IsDir() {
			continue
		}
		if m, e := s.activeManifest(entry.Name()); e != nil {
			unreadable = append(unreadable, entry.Name())
		} else {
			releases = append(releases, m)
		}
	}
	sort.Slice(releases, func(i, j int) bool {
		if releases[i].CreatedAt.Equal(releases[j].CreatedAt) {
			return releases[i].Token < releases[j].Token
		}
		return releases[i].CreatedAt.After(releases[j].CreatedAt)
	})
	return releases, unreadable, nil
}

// expiredReleases is the sweeper's enumeration, under one lock: expired
// releases that are to be deleted. Kept ones are not listed.
func (s *store) expiredReleases(now time.Time) (expired, unreadable []string, _ error) {
	unlock, err := s.lock()
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	releases, unreadable, err := s.scanLocked()
	if err != nil {
		return nil, nil, err
	}
	for _, m := range releases {
		if m.sweepable(now) {
			expired = append(expired, m.Token)
		}
	}
	return expired, unreadable, nil
}

func (s *store) unpublish(token string) (manifest, error) {
	unlock, err := s.lock()
	if err != nil {
		return manifest{}, err
	}
	defer unlock()
	m, err := s.activeManifest(token)
	if err != nil {
		return m, err
	}
	target := filepath.Join(s.trash, token)
	if _, err = os.Lstat(target); err == nil {
		return m, fmt.Errorf("trash destination already exists; refusing to overwrite")
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return m, err
	}
	source := filepath.Join(s.public, token)
	if err = os.Chmod(source, 0755); err != nil {
		return m, err
	}
	if err = os.Rename(source, target); err != nil {
		return m, errors.Join(err, os.Chmod(source, 0555))
	}
	if err = os.Chmod(target, 0555); err != nil {
		rollbackErr := os.Rename(target, source)
		if rollbackErr == nil {
			rollbackErr = os.Chmod(source, 0555)
		}
		return m, errors.Join(err, rollbackErr)
	}
	return m, nil
}
