package main

// The two domain settings: where `/` sends visitors and the icon served at
// `/favicon.ico`. Only admin keys change them, through set_front_page and
// set_favicon, each change after a person's confirmation. Both live in one
// private file, replaced atomically under the store lock, so there is one
// state to read, confirm and recover.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image/png"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"
)

const (
	faviconMaxBytes = 64 << 10
	faviconMaxSide  = 512
	frontURLMax     = 2048
	// domainMaxBytes bounds the settings file and a write request: the icon
	// in base64 and the address, with room to spare.
	domainMaxBytes = 128 << 10
)

type domainSettings struct {
	Version    int    `json:"version"`
	FrontURL   string `json:"front_page_url,omitempty"`
	FrontToken string `json:"front_page_token,omitempty"`
	Favicon    []byte `json:"favicon,omitempty"`
}

// The arguments of set_front_page and set_favicon, also the bodies of the
// in-process routes. Pointers keep an omitted argument apart from an empty one.
type frontPageArgs struct {
	URL   *string `json:"url,omitempty"`
	Token *string `json:"token,omitempty"`
	Off   *bool   `json:"off,omitempty"`
}

type faviconArgs struct {
	ContentBase64 *string `json:"content_base64,omitempty"`
	Off           *bool   `json:"off,omitempty"`
}

// domainChange is one checked change to one of the two settings. With no
// value it turns that setting off.
type domainChange struct {
	favicon       bool
	url, token    string
	png           []byte
	width, height int
}

// domainApproval is what a person confirmed: the settings they were shown and,
// for a release, its content and access policy. The write requires it.
type domainApproval struct {
	settings [sha256.Size]byte
	release  *releaseConfirmation
}

type domainApprovalKey struct{}

var (
	errDomainDamaged   = errors.New("damaged domain settings")
	errDomainChanged   = errors.New("domain settings changed")
	errDomainUnsaved   = errors.New("domain settings not saved")
	errDomainAmbiguous = errors.New("domain settings may not be saved")
	errDomainApproval  = errors.New("domain change was not approved")
	errFrontGone       = errors.New("front page release is not active")
	errFrontPolicy     = errors.New("front page release policy is unreadable")
	errFrontRootless   = errors.New("front page release has no root page")
)

// domainProblem is the stable refusal of a domain error. Its strings are not
// literals at the call sites, so TestDomainErrorsHaveHints lists them.
func domainProblem(err error) (int, string) {
	switch {
	case errors.Is(err, errDomainDamaged):
		return 500, "domain settings are damaged"
	case errors.Is(err, errDomainChanged):
		return 409, "domain settings changed since confirmation"
	case errors.Is(err, errConfirmationChanged):
		return 409, "release changed since confirmation"
	case errors.Is(err, errDomainAmbiguous):
		return 500, "domain change outcome is unknown"
	case errors.Is(err, errDomainApproval):
		return 403, "confirmation required"
	case errors.Is(err, errFrontGone):
		return 404, "release not found"
	case errors.Is(err, errFrontPolicy):
		return 500, "could not read release policy"
	case errors.Is(err, errFrontRootless):
		return 400, "release has no page at its root"
	}
	return 500, "could not save domain settings"
}

// domainRoot is the address of `/` and the start of that of the favicon.
func (s *store) domainRoot() string {
	u, err := url.Parse(s.baseURL)
	if err != nil {
		return s.baseURL + "/"
	}
	return u.Scheme + "://" + u.Host + "/"
}

// bareHost is a host name as two spellings of it compare.
func bareHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// parseFrontURL accepts an external front page address as it is stored, shown
// and sent in Location: printable ASCII, https, a DNS name with a dot, no
// credentials and no IP literal. It returns the host name. Whether that is the
// server's own host is checked apart, as the base URL can change later.
func parseFrontURL(raw string) (string, bool) {
	if len(raw) > frontURLMax || !strings.HasPrefix(raw, "https://") {
		return "", false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= ' ' || raw[i] >= 0x7f || raw[i] == '\\' {
			return "", false
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Opaque != "" {
		return "", false
	}
	if _, err = url.QueryUnescape(u.RawQuery); err != nil {
		return "", false
	}
	// The authority as written must be the parsed host: nothing decoded.
	authority := raw[len("https://"):]
	if i := strings.IndexAny(authority, "/?#"); i >= 0 {
		authority = authority[:i]
	}
	if authority != u.Host {
		return "", false
	}
	host, port, hasPort := strings.Cut(authority, ":")
	if hasPort {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return "", false
		}
	}
	name := strings.TrimSuffix(host, ".")
	labels := strings.Split(name, ".")
	if len(name) > 253 || len(labels) < 2 {
		return "", false
	}
	for _, label := range labels {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", false
		}
		for _, c := range []byte(label) {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return "", false
			}
		}
	}
	// No top-level name starts with a digit; browsers read such hosts as IPv4.
	if first := labels[len(labels)-1][0]; first >= '0' && first <= '9' {
		return "", false
	}
	return host, true
}

// checkFrontPage and checkFavicon validate arguments without touching the
// store. An empty message means the change is well formed.
func (a *apiServer) checkFrontPage(args frontPageArgs) (domainChange, int, string) {
	given := 0
	for _, set := range []bool{args.URL != nil, args.Token != nil, args.Off != nil} {
		if set {
			given++
		}
	}
	if given != 1 || args.Off != nil && !*args.Off || args.Token != nil && !validToken(*args.Token) {
		return domainChange{}, 400, "invalid set_front_page arguments"
	}
	var c domainChange
	if args.Token != nil {
		c.token = *args.Token
	}
	if args.URL != nil {
		host, ok := parseFrontURL(*args.URL)
		if !ok {
			return c, 400, "invalid front page url"
		}
		if bareHost(host) == bareHost(a.ownHost) {
			return c, 400, "front page url must not be this server"
		}
		c.url = *args.URL
	}
	return c, 0, ""
}

func (a *apiServer) checkFavicon(args faviconArgs) (domainChange, int, string) {
	c := domainChange{favicon: true}
	if (args.ContentBase64 == nil) == (args.Off == nil) || args.Off != nil && !*args.Off {
		return c, 400, "invalid set_favicon arguments"
	}
	if args.Off != nil {
		return c, 0, ""
	}
	// Bounded before decoding, and the dimensions before the pixels.
	encoded := *args.ContentBase64
	if len(encoded) <= base64.StdEncoding.EncodedLen(faviconMaxBytes) {
		data, err := base64.StdEncoding.Strict().DecodeString(encoded)
		if err == nil && len(data) <= faviconMaxBytes {
			if w, h, ok := faviconSize(data); ok {
				if _, err = png.Decode(bytes.NewReader(data)); err == nil {
					c.png, c.width, c.height = data, w, h
					return c, 0, ""
				}
			}
		}
	}
	return c, 400, "invalid favicon image"
}

// faviconSize reads the PNG header only.
func faviconSize(data []byte) (width, height int, ok bool) {
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > faviconMaxSide || cfg.Height > faviconMaxSide {
		return 0, 0, false
	}
	return cfg.Width, cfg.Height, true
}

func (s *store) domainDir() string  { return filepath.Join(s.root, "domain") }
func (s *store) domainPath() string { return filepath.Join(s.domainDir(), "settings.json") }

// readDomain returns the settings and the digest of the file they came from.
// No file means both are off. The cause of a damaged one is not returned, so
// that nothing echoes a path or content.
func (s *store) readDomain() (domainSettings, [sha256.Size]byte, error) {
	d := domainSettings{Version: 1}
	data, err := readPrivateFile(s.domainPath(), domainMaxBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return d, sha256.Sum256(nil), nil
	}
	if err == nil {
		d = domainSettings{}
		err = strictJSON(data, &d)
	}
	if err != nil || d.Version != 1 || d.FrontURL != "" && d.FrontToken != "" {
		return domainSettings{}, [sha256.Size]byte{}, errDomainDamaged
	}
	if _, ok := parseFrontURL(d.FrontURL); d.FrontURL != "" && !ok || d.FrontToken != "" && !validToken(d.FrontToken) {
		return domainSettings{}, [sha256.Size]byte{}, errDomainDamaged
	}
	if _, _, ok := faviconSize(d.Favicon); d.Favicon != nil && (!ok || len(d.Favicon) > faviconMaxBytes) {
		return domainSettings{}, [sha256.Size]byte{}, errDomainDamaged
	}
	return d, sha256.Sum256(data), nil
}

// frontRelease returns a release that can be the front page at now: active,
// of the default account, readable policy, not expired and with something to
// serve at its link. The caller holds the store lock.
func (s *store) frontRelease(token string, now time.Time) (manifest, accessPolicy, error) {
	// The token names files below. The second test is implied by the first; it
	// is spelled out because code scanning recognises it.
	if !validToken(token) || strings.Contains(token, "..") {
		return manifest{}, accessPolicy{}, errFrontGone
	}
	m, err := s.activeManifest(token)
	if err != nil || m.account() != defaultAccount || m.expired(now) || m.Comments && !s.copyIntact(m) {
		return manifest{}, accessPolicy{}, errFrontGone
	}
	p, err := s.readPolicy(token)
	if err != nil {
		return m, p, errFrontPolicy
	}
	if !s.hasRoot(m) {
		return m, p, errFrontRootless
	}
	return m, p, nil
}

// hasRoot reports whether the release link itself has something to serve: a
// single file under its name, a website by its index.html. The caller holds
// the store lock.
func (s *store) hasRoot(m manifest) bool {
	name := m.OriginalFilename
	if name == "" {
		name = "index.html"
	}
	st, err := os.Lstat(filepath.Join(s.releaseDir(m), name))
	return err == nil && st.Mode().IsRegular()
}

// noRootWarning goes into the notice of a publish whose link answers 404.
const noRootWarning = "This site has no index.html at its top level, so the release link itself answers 404; only links to its files work. " +
	"Publish an update with a top-level index.html, or give the user the link of a file."

// rootWarning is noRootWarning if it applies to the release as it is now, for
// a retry that is answered from the record. An expired release has no working
// links at all, which its notice says.
func (s *store) rootWarning(ctx context.Context, token string, now time.Time) string {
	unlock, err := s.lockContext(ctx)
	if err != nil {
		return ""
	}
	defer unlock()
	if m, err := s.activeManifest(token); err != nil || m.OriginalFilename != "" || m.expired(now) || s.hasRoot(m) {
		return ""
	}
	return noRootWarning
}

type frontPageReport struct {
	Kind   string `json:"kind"`
	URL    string `json:"url,omitempty"`
	Token  string `json:"token,omitempty"`
	Status string `json:"status"`
}

type faviconReport struct {
	Set    bool   `json:"set"`
	Bytes  int    `json:"bytes,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

type domainReport struct {
	FrontPage frontPageReport `json:"front_page"`
	Favicon   faviconReport   `json:"favicon"`
}

// frontPage says what `/` does with these settings: the report, and the
// Location it redirects to, empty when it answers Not Found. The caller holds
// the store lock if the front page is a release.
func (s *store) frontPage(d domainSettings, ownHost string, now time.Time) (frontPageReport, string) {
	r := frontPageReport{Kind: "off", Status: "off"}
	target := ""
	switch {
	case d.FrontURL != "":
		r = frontPageReport{Kind: "url", URL: d.FrontURL}
		if host, ok := parseFrontURL(d.FrontURL); ok && bareHost(host) != bareHost(ownHost) {
			target = d.FrontURL
		}
	case d.FrontToken != "":
		r = frontPageReport{Kind: "release", Token: d.FrontToken}
		m, _, err := s.frontRelease(d.FrontToken, now)
		if m.Token != "" {
			r.URL = s.releaseURL(m)
		}
		if err == nil {
			target = r.URL
		}
	default:
		return r, ""
	}
	r.Status = "unavailable"
	if target != "" {
		r.Status = "active"
	}
	return r, target
}

// report is the domain block of server_info. A release's token and link are
// for keys of the default account only.
func (s *store) report(d domainSettings, account, ownHost string, now time.Time) domainReport {
	front, _ := s.frontPage(d, ownHost, now)
	if front.Kind == "release" && account != defaultAccount {
		front.Token, front.URL = "", ""
	}
	out := domainReport{FrontPage: front}
	if d.Favicon != nil {
		sum := sha256.Sum256(d.Favicon)
		out.Favicon = faviconReport{Set: true, Bytes: len(d.Favicon), SHA256: hex.EncodeToString(sum[:])}
	}
	return out
}

// domainInfo never fails: damaged settings are reported, not an error.
func (a *apiServer) domainInfo(account string) domainReport {
	damaged := domainReport{FrontPage: frontPageReport{Kind: "off", Status: "damaged"}}
	unlock, err := a.s.lock()
	if err != nil {
		return damaged
	}
	defer unlock()
	d, _, err := a.s.readDomain()
	if err != nil {
		return damaged
	}
	return a.s.report(d, account, a.ownHost, time.Now())
}

// domainTarget reads what a confirmation is about: the current settings and,
// when token names the new front page, that release.
type domainTarget struct {
	settings  domainSettings
	digest    [sha256.Size]byte
	now       frontPageReport
	release   manifest
	protected bool
	snapshot  *releaseConfirmation
}

// domainState is what an approval is bound to: the settings file and the number
// of writes since the start. Content alone would let an accepted answer be sent
// again once later changes bring the same settings back. Approvals do not
// outlive the process (confirmSecret), so the count need not either.
func (a *apiServer) domainState(file [sha256.Size]byte) [sha256.Size]byte {
	return sha256.Sum256(binary.BigEndian.AppendUint64(file[:], a.domainWrites.Load()))
}

func (a *apiServer) domainTarget(token string) (t domainTarget, err error) {
	unlock, err := a.s.lock()
	if err != nil {
		return t, err
	}
	defer unlock()
	if t.settings, t.digest, err = a.s.readDomain(); err != nil {
		return t, err
	}
	t.digest = a.domainState(t.digest)
	now := time.Now()
	t.now, _ = a.s.frontPage(t.settings, a.ownHost, now)
	if token == "" {
		return t, nil
	}
	var p accessPolicy
	if t.release, p, err = a.s.frontRelease(token, now); err != nil {
		return t, err
	}
	snapshot, err := a.s.confirmationSnapshot(t.release)
	if err != nil {
		return t, errFrontPolicy
	}
	t.release.URL = a.s.releaseURL(t.release)
	t.protected, t.snapshot = p.Protected, &snapshot
	return t, nil
}

// frontNotice says what a visitor of a protected or expiring release meets.
func frontNotice(m manifest, protected bool) string {
	var notes []string
	if protected {
		notes = append(notes, "The release has a visitor password, which visitors of the front page must enter.")
	}
	if m.ExpiresAt != nil {
		at := m.ExpiresAt.UTC().Format(time.RFC3339)
		if m.afterExpiry() == afterExpiryDelete {
			notes = append(notes, "The release is deleted automatically at "+at+"; / then answers Not Found.")
		} else {
			notes = append(notes, "The release expires at "+at+"; / then answers Not Found until set_expiry makes it work again.")
		}
	}
	return strings.Join(notes, " ")
}

type domainResult struct {
	Domain domainReport `json:"domain"`
	Notice string       `json:"notice,omitempty"`
}

// writeDomain applies one approved change. Everything the person saw is
// compared again under the lock that guards the write.
func (a *apiServer) writeDomain(c domainChange, approval *domainApproval) (out domainResult, _ error) {
	s := a.s
	unlock, err := s.lock()
	if err != nil {
		return out, errDomainUnsaved
	}
	defer unlock()
	d, digest, err := s.readDomain()
	if err != nil {
		return out, err
	}
	if a.domainState(digest) != approval.settings {
		return out, errDomainChanged
	}
	now := time.Now()
	if c.token != "" {
		if approval.release == nil {
			return out, errDomainApproval
		}
		m, p, err := s.frontRelease(c.token, now)
		if err != nil {
			return out, err
		}
		if err = approval.release.check(s, m); err != nil {
			return out, err
		}
		out.Notice = frontNotice(m, p.Protected)
	}
	next := d
	if c.favicon {
		next.Favicon = c.png
	} else {
		next.FrontURL, next.FrontToken = c.url, c.token
	}
	if err = mkdirPrivateTree(s.domainDir(), 0700); err != nil {
		return out, errDomainUnsaved
	}
	if err = s.syncDir(s.root); err != nil {
		return out, errDomainUnsaved
	}
	a.domainWrites.Add(1)
	if err = writePrivateJSON(s.domainPath(), next); err != nil {
		// The failure may have come after the rename.
		if on, _, e := s.readDomain(); e == nil && reflect.DeepEqual(on, next) {
			return out, errDomainAmbiguous
		}
		return out, errDomainUnsaved
	}
	if err = s.syncDir(s.domainDir()); err != nil {
		return out, errDomainAmbiguous
	}
	out.Domain = s.report(next, defaultAccount, a.ownHost, now)
	return out, nil
}

// setDomain serves PUT /_api/v1/domain/{front-page,favicon}, reachable only
// in-process. The level and the approval are required here too.
func (a *apiServer) setDomain(w http.ResponseWriter, r *http.Request, id string, identity agentIdentity, favicon bool) {
	if r.Method != http.MethodPut {
		methodError(w, id, "PUT")
		return
	}
	if identity.Level != levelAdmin {
		apiError(w, 403, id, "admin key required")
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, domainMaxBytes))
	var c domainChange
	status, msg := 0, ""
	if favicon {
		var args faviconArgs
		if err == nil {
			err = strictJSON(data, &args)
		}
		c, status, msg = a.checkFavicon(args)
	} else {
		var args frontPageArgs
		if err == nil {
			err = strictJSON(data, &args)
		}
		c, status, msg = a.checkFrontPage(args)
	}
	if err != nil {
		apiError(w, 400, id, "invalid tool arguments")
		return
	}
	if status != 0 {
		apiError(w, status, id, msg)
		return
	}
	approval, _ := r.Context().Value(domainApprovalKey{}).(*domainApproval)
	if approval == nil {
		apiError(w, 403, id, "confirmation required")
		return
	}
	out, err := a.writeDomain(c, approval)
	if err != nil {
		if rw, ok := w.(*apiResponse); ok && errors.Is(err, errDomainAmbiguous) {
			rw.ambiguous = true
		}
		status, msg = domainProblem(err)
		apiError(w, status, id, msg)
		return
	}
	apiJSON(w, 200, out)
}

// visitorSettings reads the settings for a visitor, without the publisher lock:
// the file is replaced atomically, and browsers ask often. Damaged ones turn both
// settings off and are logged once, until they can be read again.
func (a *apiServer) visitorSettings() (domainSettings, bool) {
	d, _, err := a.s.readDomain()
	if err != nil {
		if _, seen := a.reported.LoadOrStore("domain settings", true); !seen {
			auditLine("domain", 500, "", "", "unreadable domain settings")
		}
		return d, false
	}
	a.reported.Delete("domain settings")
	return d, true
}

// visitorNotFound is the answer Caddy gives for `/` without this feature.
func visitorNotFound(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(404)
	_, _ = io.WriteString(w, "Not Found")
}

// serveFrontPage answers `/`. The visitor's query is ignored, never forwarded.
func (a *apiServer) serveFrontPage(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != "GET" && r.Method != "HEAD" {
		methodError(w, id, "GET, HEAD")
		return
	}
	target := ""
	if d, ok := a.visitorSettings(); ok && d.FrontToken == "" {
		_, target = a.s.frontPage(d, a.ownHost, time.Now())
	} else if ok {
		// Only a release needs the publisher lock, as in authorize.
		if unlock, err := a.s.lockContext(r.Context()); err == nil {
			_, target = a.s.frontPage(d, a.ownHost, time.Now())
			unlock()
		}
	}
	if target == "" {
		visitorNotFound(w)
		return
	}
	w.Header().Set("Location", target)
	w.WriteHeader(http.StatusFound)
}

// serveFavicon answers `/favicon.ico`. Caddy adds nosniff, as on every response.
func (a *apiServer) serveFavicon(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != "GET" && r.Method != "HEAD" {
		methodError(w, id, "GET, HEAD")
		return
	}
	d, ok := a.visitorSettings()
	icon := d.Favicon
	if !ok || icon == nil {
		visitorNotFound(w)
		return
	}
	sum := sha256.Sum256(icon)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	if rw, ok := w.(*apiResponse); ok {
		rw.revalidate = "public, no-cache"
	}
	w.Header().Set("ETag", etag)
	for _, tag := range strings.Split(strings.Join(r.Header.Values("If-None-Match"), ","), ",") {
		if tag = strings.TrimPrefix(strings.TrimSpace(tag), "W/"); tag == etag || tag == "*" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Content-Length", strconv.Itoa(len(icon)))
	_, _ = w.Write(icon)
}

// argumentsDigest is the digest of typed tool arguments.
func argumentsDigest(args any) [sha256.Size]byte {
	b, _ := json.Marshal(args)
	return sha256.Sum256(b)
}
