package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

const minFreeInodes uint64 = 20000

type apiConfig struct {
	Namespace       string `json:"-"`
	MaxUploadBytes  int64  `json:"max_upload_bytes"`
	MaxExtractBytes int64  `json:"max_extract_bytes"`
	MaxEntries      int    `json:"max_entries"`
	MinFreeBytes    uint64 `json:"min_free_bytes"`
	PublishLimit    int    `json:"publish_limit"`
	// DefaultExpiryDays applies to new releases published without
	// expires_in_days; 0 means they never expire. The serve command defaults
	// it to 90 (FSERVER_DEFAULT_EXPIRY_DAYS).
	DefaultExpiryDays int `json:"default_expiry_days"`
	// DefaultAfterExpiry is stored on new releases published without
	// after_expiry: keep (also when empty) or delete (FSERVER_AFTER_EXPIRY).
	DefaultAfterExpiry string `json:"default_after_expiry"`
	// DefaultComments turns comments on for new releases that have a visitor
	// password and do not say (FSERVER_COMMENTS; the serve command defaults to
	// on).
	DefaultComments bool `json:"default_comments"`
	// DisableVisits stops recording new visits (FSERVER_RECORD_VISITS=false).
	DisableVisits bool `json:"-"`
	// CountryFile is the local country database; empty takes the country from
	// the CF-IPCountry header (FSERVER_COUNTRY_SOURCE).
	CountryFile string `json:"-"`
}

// maxExpiryDays bounds expires_in_days and FSERVER_DEFAULT_EXPIRY_DAYS (about ten years).
const maxExpiryDays = 3650

type releaseView struct {
	manifest
	Protected bool   `json:"protected"`
	Username  string `json:"username,omitempty"`
	// AfterExpiry ("keep" or "delete") and Expired are worked out for each
	// response and never stored: older versions refuse a replay record with
	// fields they do not know. AfterExpiry also hides the manifest's field.
	AfterExpiry string `json:"after_expiry,omitempty"`
	Expired     bool   `json:"expired,omitempty"`
	// Notice is set on publish, update and set_expiry results: when the link
	// stops working and how to change that. A publish whose link answers 404
	// says so first.
	Notice string `json:"notice,omitempty"`
	// CommentsStatus is set on publish, set_comments and release_info results,
	// worked out for each response and never stored.
	CommentsStatus *commentsStatus `json:"comments_status,omitempty"`
}

// releaseViewOf builds every release view a response or record carries. now is
// the server's time for the whole response.
func releaseViewOf(m manifest, p accessPolicy, now time.Time) releaseView {
	after, expired := m.afterExpiry(), m.expired(now)
	// Every release a key sees is its own account's: the owner is not shown.
	m.Owner, m.Revision, m.View, m.AfterExpiry = "", "", "", ""
	v := releaseView{manifest: m, Protected: p.Protected, AfterExpiry: after, Expired: expired}
	if p.Protected {
		v.Username = "viewer"
	}
	return v
}

// stored is the view as an idempotency record holds it.
func (v releaseView) stored() releaseView {
	// A repeated call reads the release again, so a record needs no choice of
	// comments, and an older version would refuse the field.
	v.AfterExpiry, v.Expired, v.Comments, v.CommentsStatus = "", false, false, nil
	return v
}

// listedRelease is a release in list_releases only. It is never stored: an
// idempotency record holds a releaseView.
type listedRelease struct {
	releaseView
	// Protected shadows the embedded field: absent when access is unknown.
	Protected *bool `json:"protected,omitempty"`
	// Access is "unknown" when the access policy cannot be read.
	Access string `json:"access,omitempty"`
	// Comments shadows the embedded field, so that a release with open comments
	// that are turned off says false. Both are absent when there is nothing.
	Comments     *bool `json:"comments,omitempty"`
	OpenComments *int  `json:"open_comments,omitempty"`
}
type apiRate struct {
	count           int
	since, timeUsed time.Time
}
type apiServer struct {
	s                 *store
	tokens            *tokenStore
	cfg               apiConfig
	incoming, state   string
	job               chan struct{}
	mu                sync.Mutex
	rates             map[string]apiRate
	bcryptJobs        chan struct{}
	viewerCache       map[[32]byte]time.Time
	cacheSecret       [32]byte
	confirmSecret     [32]byte // signs confirmation requestState (confirm.go)
	mcpHandler        http.Handler
	mcpAdmission      chan struct{}
	mcpSmallAdmission chan struct{}
	visits            *visitLog
	comments          *commentStore
	country           *countryReader // nil: the header is the source
	ownHost           string         // the base URL hostname, never a referrer
	tickets           map[[32]byte]uploadTicket
	uploadSlot        chan struct{}
	// persistReplay is writeReplay; tests replace it to fail one write.
	persistReplay func(string, apiReplay) (bool, error)
	// keyActive is tokens.Active; tests replace it to revoke between checks.
	keyActive func(id string, now time.Time) bool
	// domainWrites counts attempted writes of the domain settings, so that an
	// approval is spent by any change, even one that is later undone.
	domainWrites atomic.Uint64
	// reported holds the damaged records a listing has already logged.
	reported sync.Map
}
type apiReplay struct {
	Created      time.Time   `json:"created"`
	PasswordHash string      `json:"original_password_hash,omitempty"`
	Digest       string      `json:"digest"`
	State        string      `json:"state"`
	Release      releaseView `json:"release"`
}
type uploadMetadata struct {
	Label    string `json:"label"`
	SPA      bool   `json:"spa"`
	Password string `json:"password,omitempty"`
	// Token replaces the content of that existing release in place.
	Token string `json:"token,omitempty"`
	// ExpiresInDays: nil is the server default for a new release and keeps
	// the current expiry on an update; 0 never expires.
	ExpiresInDays *int `json:"expires_in_days,omitempty"`
	// AfterExpiry: nil is likewise the server default or the current choice.
	// It is resolved only after hashing, so the digest is what the client sent.
	AfterExpiry *string `json:"after_expiry,omitempty"`
	// Comments: nil is the server default for a new release with a password,
	// and keeps the choice on an update.
	Comments *bool `json:"comments,omitempty"`
}

func newAPIServer(s *store, tokens *tokenStore, cfg apiConfig) (*apiServer, error) {
	if s == nil || tokens == nil {
		return nil, fmt.Errorf("store and token registry are required")
	}
	if cfg.Namespace == "" {
		cfg.Namespace = "default"
	}
	if !apiValidLabel(cfg.Namespace) || strings.ContainsAny(cfg.Namespace, " /\\") {
		return nil, fmt.Errorf("invalid namespace")
	}
	// Defaults for ticket uploads; MCP inline publishing is capped lower (mcpLimits).
	if cfg.MaxUploadBytes == 0 {
		cfg.MaxUploadBytes = 1 << 30
	}
	if cfg.MaxExtractBytes == 0 {
		cfg.MaxExtractBytes = 1 << 30
	}
	if cfg.MaxEntries == 0 {
		cfg.MaxEntries = 50000
	}
	if cfg.MinFreeBytes == 0 {
		cfg.MinFreeBytes = 2 << 30
	}
	if cfg.PublishLimit == 0 {
		cfg.PublishLimit = 30
	}
	if cfg.DefaultAfterExpiry == "" {
		cfg.DefaultAfterExpiry = defaultAfterExpiry
	}
	if !validAfterExpiry(cfg.DefaultAfterExpiry) {
		return nil, fmt.Errorf("invalid default after_expiry")
	}
	if cfg.MaxUploadBytes < 1 || cfg.MaxExtractBytes < 1 || cfg.MaxEntries < 1 || cfg.MaxEntries > 1000000 || cfg.PublishLimit < 1 || cfg.MaxUploadBytes > 1<<40 || cfg.MaxExtractBytes > 1<<40 || cfg.DefaultExpiryDays < 0 || cfg.DefaultExpiryDays > maxExpiryDays {
		return nil, fmt.Errorf("invalid API limits")
	}
	a := &apiServer{s: s, tokens: tokens, cfg: cfg, incoming: filepath.Join(s.root, "incoming"), state: filepath.Join(s.root, "api-state"), job: make(chan struct{}, 1), rates: map[string]apiRate{}}
	a.persistReplay = a.writeReplay
	a.keyActive = tokens.Active
	a.bcryptJobs = make(chan struct{}, 4)
	a.tickets = make(map[[32]byte]uploadTicket)
	a.uploadSlot = make(chan struct{}, 1)
	a.viewerCache = make(map[[32]byte]time.Time)
	if _, err := rand.Read(a.cacheSecret[:]); err != nil {
		return nil, err
	}
	if _, err := rand.Read(a.confirmSecret[:]); err != nil {
		return nil, err
	}
	for _, p := range []string{a.incoming, a.state} {
		if err := mkdirPrivateTree(p, 0700); err != nil {
			return nil, err
		}
	}
	if err := a.cleanup(time.Now()); err != nil {
		return nil, err
	}
	base, err := url.Parse(s.baseURL)
	if err != nil {
		return nil, err
	}
	a.ownHost = base.Hostname()
	// serve starts it, once it holds the data directory lock.
	if a.visits, err = newVisitLog(filepath.Join(s.root, "visits"), s.public, !cfg.DisableVisits, cfg.MinFreeBytes); err != nil {
		return nil, err
	}
	// The commented copies are built by the store, against the same reserve.
	s.minFree = cfg.MinFreeBytes
	if a.comments, err = newCommentStore(filepath.Join(s.root, "comments"), s.public); err != nil {
		return nil, err
	}
	// serve starts it too.
	if cfg.CountryFile != "" {
		a.country = newCountryReader(cfg.CountryFile)
	}
	a.mcpAdmission = make(chan struct{}, 1)
	a.mcpSmallAdmission = make(chan struct{}, mcpSmallSlots)
	handler, err := a.newMCPHandler()
	if err != nil {
		return nil, err
	}
	a.mcpHandler = handler
	return a, nil
}
func (a *apiServer) cleanup(now time.Time) error {
	return errors.Join(a.cleanupIncoming(now), a.cleanupReplays(now))
}

// cleanupIncoming removes abandoned spools and extractions. Publishes and
// uploads remove their own files meanwhile, so a missing one is not an error.
func (a *apiServer) cleanupIncoming(now time.Time) error {
	es, err := os.ReadDir(a.incoming)
	if err != nil {
		return err
	}
	for _, e := range es {
		name := e.Name()
		if !incomingLeftover(name, e.Type()) {
			continue
		}
		st, err := e.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if now.Sub(st.ModTime()) > 24*time.Hour {
			p := filepath.Join(a.incoming, name)
			if e.IsDir() {
				removeStage(p)
			} else if err = os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				auditLine("recover", 500, "", "", "could not remove a crash leftover")
			}
		}
	}
	return nil
}

// cleanupReplays removes expired idempotency records. The caller holds the
// publisher slot (or is starting up), so no record is replaced meanwhile.
func (a *apiServer) cleanupReplays(now time.Time) error {
	es, err := os.ReadDir(a.state)
	if err != nil {
		return err
	}
	for _, e := range es {
		p := filepath.Join(a.state, e.Name())
		var when time.Time
		if strings.HasPrefix(e.Name(), ".api-replay-") {
			st, err := e.Info()
			if err != nil {
				return err
			}
			when = st.ModTime()
		} else if isReplayFilename(e.Name()) {
			r, err := readReplay(p)
			if err != nil {
				continue
			}
			when = r.Created
		} else {
			continue
		}
		if now.Sub(when) > replayLifetime {
			if err = os.Remove(p); err != nil {
				return err
			}
		}
	}
	return nil
}

var errKeyInactive = errors.New("agent key is no longer active")

// replayLifetime is how long an idempotency record answers retries.
const replayLifetime = 24 * time.Hour

// replayPath is the record of one key ID's idempotency key.
func (a *apiServer) replayPath(keyID, key string) string {
	kh := sha256.Sum256([]byte(keyID + "\x00" + key))
	return filepath.Join(a.state, hex.EncodeToString(kh[:])+".json")
}
func isReplayFilename(n string) bool {
	if len(n) != 69 || !strings.HasSuffix(n, ".json") {
		return false
	}
	_, e := hex.DecodeString(n[:64])
	return e == nil
}
func readReplay(p string) (apiReplay, error) {
	var r apiReplay
	f, e := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if e != nil {
		return r, e
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return r, err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || st.Size() > 32768 {
		return r, errors.New("invalid private replay record")
	}
	d := json.NewDecoder(io.LimitReader(f, 32769))
	d.DisallowUnknownFields()
	e = d.Decode(&r)
	if e == nil {
		var extra any
		if next := d.Decode(&extra); next != io.EOF {
			e = errors.New("trailing replay state")
		}
	}
	if e == nil && (r.Created.IsZero() || r.Digest == "" || (r.State != "pending" && r.State != "complete")) {
		e = errors.New("invalid replay state")
	}
	return r, e
}

// writeReplay replaces the record at p. written reports that the new record
// may be on disk, which is so from the rename on, even if a later step fails.
func (a *apiServer) writeReplay(p string, r apiReplay) (written bool, _ error) {
	f, e := os.CreateTemp(a.state, ".api-replay-")
	if e != nil {
		return false, e
	}
	defer os.Remove(f.Name())
	e = json.NewEncoder(f).Encode(r)
	if e == nil {
		e = f.Sync()
	}
	e = errors.Join(e, f.Close())
	if e != nil {
		return false, e
	}
	if e = os.Rename(f.Name(), p); e != nil {
		return false, e
	}
	d, e := os.Open(a.state)
	if e != nil {
		return true, e
	}
	defer d.Close()
	return true, d.Sync()
}
func (a *apiServer) rate(key string, limit int, window time.Duration, increment bool) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	r, ok := a.rates[key]
	if ok && now.Sub(r.since) >= window {
		delete(a.rates, key)
		r = apiRate{}
		ok = false
	}
	if !ok && len(a.rates) >= 4096 {
		oldest := ""
		var when time.Time
		for k, v := range a.rates {
			if now.Sub(v.timeUsed) > time.Hour {
				delete(a.rates, k)
				continue
			}
			if oldest == "" || v.timeUsed.Before(when) {
				oldest = k
				when = v.timeUsed
			}
		}
		if len(a.rates) >= 4096 {
			delete(a.rates, oldest)
		}
	}
	if r.count >= limit {
		return false
	}
	if increment {
		if !ok {
			r.since = now
		}
		r.count++
		r.timeUsed = now
		a.rates[key] = r
	}
	return true
}
func clientIP(r *http.Request) string {
	ip, e := netip.ParseAddr(r.Header.Get("X-Fserver-Client-IP"))
	if e != nil {
		return "unknown"
	}
	return ip.Unmap().String()
}

// rateIP is what the per-client rate limits count. One IPv6 client normally
// controls a whole /64 network, so that is its unit; IPv4 stays per address.
func rateIP(r *http.Request) string {
	ip, e := netip.ParseAddr(clientIP(r))
	if e != nil || !ip.Is6() {
		return clientIP(r)
	}
	network, _ := ip.Prefix(64) // drops any zone
	return network.String()
}

type apiResponse struct {
	http.ResponseWriter
	status    int
	release   string
	ambiguous bool
	// revalidate is the cache policy of a 200 or 304 that caches may keep if they
	// ask again every time: the favicon and what visitor comments serve.
	revalidate string
}

func (w *apiResponse) WriteHeader(s int) {
	if w.status == 0 {
		w.status = s
		// Every service response is no-store, whatever a handler set: the MCP SDK
		// writes "no-cache, no-transform" on event streams, which permits storing.
		cc := "no-store"
		if strings.Contains(w.Header().Get("Cache-Control"), "no-transform") {
			cc = "no-store, no-transform"
		}
		if w.revalidate != "" && (s == 200 || s == 304) {
			cc = w.revalidate
		}
		w.Header().Set("Cache-Control", cc)
		w.ResponseWriter.WriteHeader(s)
	}
}

// Unwrap lets http.ResponseController reach the connection (upload deadlines).
func (w *apiResponse) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *apiResponse) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(200)
	}
	return w.ResponseWriter.Write(p)
}
func apiJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}
func requestID() string {
	var b [16]byte
	if _, e := rand.Read(b[:]); e != nil {
		return "unavailable"
	}
	return hex.EncodeToString(b[:])
}

// managementKey returns the agent key from "Authorization: Bearer KEY" or,
// only when no Authorization header is present, from "X-Auth-Token: KEY".
// Some MCP hosts reserve Authorization for OAuth and send static keys in a
// custom header. Never both: an Authorization header is always authoritative.
func managementKey(r *http.Request) string {
	if raw := r.Header.Get("Authorization"); raw != "" {
		if strings.HasPrefix(raw, "Bearer ") && len(raw) <= 512 && !strings.ContainsAny(raw[7:], " \t\r\n") {
			return raw[7:]
		}
		return ""
	}
	raw := r.Header.Get("X-Auth-Token")
	if raw != "" && len(raw) <= 505 && !strings.ContainsAny(raw, " \t\r\n") {
		return raw
	}
	return ""
}

// mcpListMax bounds list_releases output (newest first).
const mcpListMax = 1000

// internalCallKey marks requests dispatched in-process by the MCP adapter.
type internalCallKey struct{}

func (a *apiServer) ServeHTTP(out http.ResponseWriter, r *http.Request) {
	w := &apiResponse{ResponseWriter: out}
	start := time.Now()
	id := requestID()
	operation := "unknown"
	agent := ""
	token := ""
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Request-ID", id)
	defer func() {
		if token == "" {
			token = w.release
		}
		b, _ := json.Marshal(map[string]any{"ambiguous": w.ambiguous, "operation": operation, "status": w.status, "duration_ms": time.Since(start).Milliseconds(), "agent": agent, "release": token, "request_id": id})
		_ = json.NewEncoder(os.Stderr).Encode(json.RawMessage(b))
	}()
	// Service is Unix-only. These endpoints must never be routed by public Caddy.
	if r.URL.Path == "/_internal/health" && canonicalAPIPath(r) {
		operation = "health"
		if r.Method != "GET" {
			methodError(w, id, "GET")
			return
		}
		apiJSON(w, 200, map[string]string{"status": "ok"})
		return
	}
	// forward_auth keeps the visitor's query on this rewritten URI: Caddy's
	// rewrite replaces a query only when `uri` sets one, and never clears a bare
	// "?". The visitor URI is read only from X-Forwarded-Uri, so ignore it here.
	if r.URL.Path == "/_internal/authorize" && canonicalPath(r) {
		operation = "authorize"
		a.authorize(w, r, id)
		return
	}
	// The public domain settings, rewritten here by Caddy with the visitor's
	// query kept, which is ignored.
	if r.URL.Path == "/_internal/front-page" && canonicalPath(r) {
		operation = "front_page"
		a.serveFrontPage(w, r, id)
		return
	}
	if r.URL.Path == "/_internal/favicon" && canonicalPath(r) {
		operation = "favicon"
		a.serveFavicon(w, r, id)
		return
	}
	// One-time upload tickets: their own credential, never a management key.
	if r.URL.Path == "/_upload" && r.Context().Value(internalCallKey{}) == nil {
		operation = "upload"
		a.serveUpload(w, r, id, &agent)
		return
	}
	// Visitor comments on a release with a password: the script and the only
	// public writes besides uploads. They never manage a release.
	if commentsPath(r.URL.Path) && r.Context().Value(internalCallKey{}) == nil {
		operation = "comments"
		a.serveComments(w, r, id)
		return
	}
	// MCP is the only public management interface. The release core under
	// /_api/v1 answers only in-process calls from the MCP adapter.
	if r.URL.Path != "/mcp" && r.Context().Value(internalCallKey{}) == nil {
		apiError(w, 404, id, "not found")
		return
	}
	// Authenticate before inspecting paths or reading any request body.
	key := "auth:" + rateIP(r)
	raw := managementKey(r)
	var identity agentIdentity
	var err error
	if raw != "" {
		identity, err = a.tokens.Authenticate(raw, time.Now())
	} else {
		err = errors.New("invalid authentication")
	}
	if err != nil {
		if !a.rate(key, 10, time.Minute, true) {
			apiError(w, 429, id, "too many authentication failures")
			return
		}
		w.Header().Set("WWW-Authenticate", "Bearer")
		apiError(w, 401, id, "authentication required")
		return
	}
	agent = identity.Label
	if !canonicalAPIPath(r) {
		apiError(w, 404, id, "not found")
		return
	}
	if r.URL.Path == "/mcp" {
		operation = "mcp"
		a.serveMCP(w, r, id, identity)
		return
	}
	if r.URL.Path == "/_api/v1/me" {
		operation = "me"
		if r.Method != "GET" {
			methodError(w, id, "GET")
			return
		}
		// "limits" applies to publish_archive/publish_files; "upload" to begin_upload.
		mcpLimits := a.mcpLimits()
		// disk is null if the filesystem cannot be read; the rest still helps.
		var disk *diskReport
		var st syscall.Statfs_t
		if syscall.Statfs(a.incoming, &st) == nil {
			r := diskReportFor(st, a.cfg, mcpLimits)
			disk = &r
		}
		apiJSON(w, 200, map[string]any{"version": buildVersion, "namespace": a.cfg.Namespace, "agent": identity.Label, "account": identity.Account,
			"level": identity.Level, "domain": a.domainInfo(identity.Account),
			"default_expiry_days": a.cfg.DefaultExpiryDays, "default_after_expiry": a.cfg.DefaultAfterExpiry, "disk": disk,
			"default_comments": a.cfg.DefaultComments,
			"comments": map[string]any{"max_comments": commentMaxStored, "max_screenshots": commentMaxScreenshots,
				"max_name_characters": commentNameRunes, "max_text_characters": commentTextRunes,
				"max_screenshot_bytes": commentImageInput, "max_screenshot_side_pixels": commentImageSide},
			"visits": map[string]any{"recording": !a.cfg.DisableVisits, "max_visits": visitMaxStored, "max_days": visitMaxDays, "country": a.country.status()},
			"limits": map[string]any{"max_upload_bytes": mcpLimits.MaxUploadBytes, "max_extract_bytes": mcpLimits.MaxExtractBytes, "max_entries": mcpLimits.MaxEntries, "min_free_bytes": a.cfg.MinFreeBytes, "min_free_inodes": minFreeInodes, "publish_limit": a.cfg.PublishLimit, "publish_window_seconds": 3600, "request_timeout_seconds": 170},
			"upload": map[string]any{"max_bytes": a.cfg.MaxUploadBytes, "max_extract_bytes": a.cfg.MaxExtractBytes, "max_entries": a.cfg.MaxEntries, "ticket_seconds": int(uploadTicketTTL / time.Second), "max_pending_tickets": uploadMaxPending}})
		return
	}
	if r.URL.Path == "/_api/v1/domain/front-page" {
		operation = "set_front_page"
		a.setDomain(w, r, id, identity, false)
		return
	}
	if r.URL.Path == "/_api/v1/domain/favicon" {
		operation = "set_favicon"
		a.setDomain(w, r, id, identity, true)
		return
	}
	if r.URL.Path == "/_api/v1/uploads" {
		operation = "begin_upload"
		if r.Method != "POST" {
			methodError(w, id, "POST")
			return
		}
		a.beginUpload(w, r, id, identity)
		return
	}
	if r.URL.Path == "/_api/v1/releases" {
		switch r.Method {
		case "GET":
			operation = "list"
			a.list(w, id, identity.Account)
		case "POST":
			operation = "publish"
			a.upload(w, r, id, identity)
		default:
			methodError(w, id, "GET, POST")
		}
		return
	}
	prefix := "/_api/v1/releases/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		apiError(w, 404, id, "not found")
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, prefix), "/")
	if len(parts) == 0 || !validToken(parts[0]) {
		apiError(w, 404, id, "not found")
		return
	}
	token = parts[0]
	suffix := strings.Join(parts[1:], "/")
	allow := ""
	switch suffix {
	case "":
		allow = "GET, DELETE"
	case "download", "visits":
		allow = "GET"
	case "password":
		allow = "PUT, DELETE"
	case "password/reset":
		allow = "POST"
	case "expiry":
		allow = "PUT"
	case "comments":
		allow = "GET, PUT"
	case "comments/reply":
		allow = "POST"
	case "comments/resolve":
		allow = "PUT"
	case "comments/delete":
		allow = "DELETE"
	case "comments/screenshot":
		allow = "GET"
	default:
		apiError(w, 404, id, "not found")
		return
	}
	found := false
	for _, m := range strings.Split(allow, ", ") {
		if r.Method == m {
			found = true
		}
	}
	if !found {
		methodError(w, id, allow)
		return
	}
	m, e := a.s.info(token)
	// Another account's release is answered exactly like an unknown token, so a
	// key cannot learn that it exists.
	if e != nil || m.account() != identity.Account {
		apiError(w, 404, id, "release not found")
		return
	}
	confirmation, _ := r.Context().Value(releaseConfirmationKey{}).(*releaseConfirmation)
	switch suffix {
	case "":
		if r.Method == "GET" {
			operation = "info"
			v, e := a.view(m, time.Now())
			if e != nil {
				apiError(w, 500, id, "could not read release policy")
				return
			}
			v.CommentsStatus = a.commentsStatus(r.Context(), m, v.Protected, false)
			apiJSON(w, 200, v)
		} else {
			operation = "delete"
			_, e = a.s.deleteReleaseConfirmed(token, confirmation)
			// The store lock is free again. A failed deletion may have gone far
			// enough; the worker keeps the records of a release still there.
			a.forget(token)
			if errors.Is(e, errConfirmationChanged) {
				apiError(w, 409, id, "release changed since confirmation")
				return
			} else if e != nil {
				apiError(w, 500, id, "could not delete release")
				return
			}
			w.WriteHeader(204)
		}
	case "download":
		operation = "download"
		a.download(w, r, id, m)
	case "visits":
		operation = "visits"
		limit, _ := r.Context().Value(visitLimitKey{}).(int)
		report, e := a.visits.read(r.Context(), m, limit)
		switch {
		case errors.Is(e, context.Canceled) || errors.Is(e, context.DeadlineExceeded):
			apiError(w, 408, id, "request cancelled or timed out")
		case e != nil:
			apiError(w, 500, id, "could not read visit records")
		default:
			apiJSON(w, 200, report)
		}
	case "password", "password/reset":
		operation = "password"
		a.password(w, r, id, m, suffix == "password/reset")
	case "expiry":
		operation = "expiry"
		a.expiry(w, r, id, m, confirmation)
	case "comments", "comments/reply", "comments/resolve", "comments/delete", "comments/screenshot":
		operation = a.commentCore(w, r, id, m, identity, suffix)
	}
}

// expiresAt turns expires_in_days into an expiry. nil days means the server
// default for a new release and "keep the current expiry" for an update.
func (a *apiServer) expiresAt(days *int, update bool, now time.Time) (at *time.Time, keep, ok bool) {
	n := a.cfg.DefaultExpiryDays
	if days != nil {
		n = *days
	} else if update {
		return nil, true, true
	}
	if n < 0 || n > maxExpiryDays {
		return nil, false, false
	}
	if n == 0 {
		return nil, false, true
	}
	t := now.UTC().Add(time.Duration(n) * 24 * time.Hour).Truncate(time.Second)
	return &t, false, true
}

// expiryNotice tells the agent, in the result it reads anyway, when the link
// stops working, what happens to the files then and how to change that.
func expiryNotice(m manifest, now time.Time) string {
	deletes := m.afterExpiry() == afterExpiryDelete
	if m.ExpiresAt == nil {
		notice := "This release does not expire: it stays online until delete_release. Call set_expiry with expires_in_days to give it an expiry date."
		if deletes {
			notice += " It is set to be deleted after expiry, so it would then be deleted on that date."
		}
		return notice
	}
	at := m.ExpiresAt.UTC().Format(time.RFC3339)
	if m.expired(now) {
		if deletes {
			return fmt.Sprintf("This release expired at %s and is about to be deleted. "+
				"If the user still needs it, call set_expiry with expires_in_days at once.", at)
		}
		return fmt.Sprintf("This link stopped working at %s; the release is kept on the server. "+
			"Call set_expiry with expires_in_days to make it work again (0 = forever).", at)
	}
	days := int((m.ExpiresAt.Sub(now) + 24*time.Hour - time.Second) / (24 * time.Hour))
	outcome := "This link stops working at %s (in %d days); the release is then kept on the server, not deleted. "
	if deletes {
		outcome = "This release will be deleted automatically at %s (in %d days). "
	}
	return fmt.Sprintf(outcome+
		"If it must stay online longer, call set_expiry with a larger expires_in_days, or 0 to keep it online forever; "+
		"tell the user when the link stops working.", at, max(days, 0))
}

// publishNotice is the notice of a publish result: a warning, if any, first.
// It shares the notice field because older versions refuse a replay record
// with a field they do not know.
func publishNotice(warning string, m manifest, now time.Time) string {
	if warning == "" {
		return expiryNotice(m, now)
	}
	return warning + " " + expiryNotice(m, now)
}

func (a *apiServer) expiry(w http.ResponseWriter, r *http.Request, id string, m manifest, confirmation *releaseConfirmation) {
	var body struct {
		ExpiresInDays *int    `json:"expires_in_days"`
		AfterExpiry   *string `json:"after_expiry"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16384)
	if e := decodeJSON(r.Body, &body); e != nil || body.ExpiresInDays == nil {
		apiError(w, 400, id, "expires_in_days must be an integer from 0 to 3650")
		return
	}
	at, _, ok := a.expiresAt(body.ExpiresInDays, false, time.Now())
	if !ok {
		apiError(w, 400, id, "expires_in_days must be an integer from 0 to 3650")
		return
	}
	if body.AfterExpiry != nil && !validAfterExpiry(*body.AfterExpiry) {
		apiError(w, 400, id, "after_expiry must be keep or delete")
		return
	}
	m, e := a.s.setExpiryConfirmed(m.Token, at, body.AfterExpiry, confirmation)
	switch {
	case errors.Is(e, errConfirmationChanged):
		apiError(w, 409, id, "release changed since confirmation")
		return
	case errors.Is(e, errPolicyUnreadable):
		apiError(w, 500, id, "could not read release policy")
		return
	case e != nil:
		apiError(w, 500, id, "could not update release expiry")
		return
	}
	now := time.Now()
	v, e := a.view(m, now)
	if e != nil {
		apiError(w, 500, id, "could not read release policy")
		return
	}
	v.Notice = expiryNotice(m, now)
	apiJSON(w, 200, v)
}

// checkLifecycle validates the update target and expiry of a publish before
// any bytes are processed.
// An update target of another account is "release not found", like an unknown one.
func (a *apiServer) checkLifecycle(meta uploadMetadata, account string, retry bool) (int, string) {
	if meta.Token != "" {
		if !validToken(meta.Token) {
			return 400, "invalid release token"
		}
		// An update reaches an expired release only with a new expiry, so that
		// it never publishes to a dead link. A retry may only be answered from
		// its record, so it passes.
		if m, e := a.s.info(meta.Token); e != nil || m.account() != account ||
			!retry && meta.ExpiresInDays == nil && m.expired(time.Now()) {
			return 404, "release not found"
		}
	}
	if _, _, ok := a.expiresAt(meta.ExpiresInDays, meta.Token != "", time.Now()); !ok {
		return 400, "expires_in_days must be an integer from 0 to 3650"
	}
	if meta.AfterExpiry != nil && !validAfterExpiry(*meta.AfterExpiry) {
		return 400, "after_expiry must be keep or delete"
	}
	if !retry && a.commentsNeedPassword(meta.Comments, meta.Password != "", meta.Token) {
		return 400, errCommentsNeedPassword.Error()
	}
	return 0, ""
}

// diskReport is the data filesystem as the publish paths see it, so an agent
// can tell whether an upload fits before sending it.
type diskReport struct {
	FreeBytes                 uint64  `json:"free_bytes"`
	TotalBytes                uint64  `json:"total_bytes"`
	FreeInodes                *uint64 `json:"free_inodes"`
	ReserveBytes              uint64  `json:"reserve_bytes"`
	AvailableBytes            uint64  `json:"available_bytes"`
	LargestFileUploadBytes    int64   `json:"largest_file_upload_bytes"`
	LargestArchiveUploadBytes int64   `json:"largest_archive_upload_bytes"`
	InlinePublishOK           bool    `json:"inline_publish_ok"`
}

// diskReportFor applies the same rules as diskOK: a single-file upload needs
// five times its size above the reserve (uploadReserve), an archive upload
// its size plus four times max_extract_bytes, an inline MCP publish its fixed
// worst case. Too few free inodes make every publish impossible.
func diskReportFor(st syscall.Statfs_t, cfg, inline apiConfig) diskReport {
	r := diskReport{ReserveBytes: cfg.MinFreeBytes}
	if st.Bsize <= 0 {
		return r
	}
	b := uint64(st.Bsize)
	mul := func(n uint64) uint64 {
		if n > ^uint64(0)/b {
			return ^uint64(0)
		}
		return n * b
	}
	r.FreeBytes, r.TotalBytes = mul(st.Bavail), mul(st.Blocks)
	if st.Files > 0 {
		free := st.Ffree
		r.FreeInodes = &free
	}
	if r.FreeBytes > cfg.MinFreeBytes {
		r.AvailableBytes = r.FreeBytes - cfg.MinFreeBytes
	}
	// Single-file uploads and archives use the configured entry budget for the inode check.
	if !apiDiskAvailable(st, cfg, 0) {
		return r
	}
	limit := uint64(cfg.MaxUploadBytes)
	r.LargestFileUploadBytes = int64(min(limit, r.AvailableBytes/5))
	if extract := 4 * uint64(cfg.MaxExtractBytes); r.AvailableBytes > extract {
		r.LargestArchiveUploadBytes = int64(min(limit, r.AvailableBytes-extract))
	}
	r.InlinePublishOK = apiDiskAvailable(st, inline, uint64(inline.MaxUploadBytes)+uint64(inline.MaxExtractBytes)*4)
	return r
}
func canonicalAPIPath(r *http.Request) bool {
	return r.URL.RawQuery == "" && !r.URL.ForceQuery && canonicalPath(r)
}
func canonicalPath(r *http.Request) bool {
	return r.URL.RawPath == "" && r.URL.EscapedPath() == r.URL.Path && path.Clean(r.URL.Path) == r.URL.Path && !strings.Contains(r.URL.Path, "\\")
}
func methodError(w http.ResponseWriter, id, allow string) {
	w.Header().Set("Allow", allow)
	apiError(w, 405, id, "method not allowed")
}

// list answers with the account's releases that can be read. The policies are
// read under the same lock as the manifests, so a release deleted meanwhile is
// not taken for a damaged one.
func (a *apiServer) list(w http.ResponseWriter, id, account string) {
	unlock, err := a.s.lock()
	if err != nil {
		apiError(w, 500, id, "could not list releases")
		return
	}
	defer unlock()
	all, unreadable, err := a.s.scanLocked()
	if err != nil {
		apiError(w, 500, id, "could not list releases")
		return
	}
	// A key lists, counts and totals only its own account's releases.
	ms := make([]manifest, 0, len(all))
	for _, m := range all {
		if m.account() == account {
			ms = append(ms, m)
		}
	}
	// Totals cover every active release of the account; the views are bounded for JSON
	// serialization and MCP capture size: newest first, so the newest.
	var total, expiredBytes int64
	expiring, expired := 0, 0
	now := time.Now()
	soon := now.Add(7 * 24 * time.Hour)
	for _, m := range ms {
		total += m.Bytes
		switch {
		case m.expired(now):
			// Kept releases stay here, so they are not "expiring" for ever.
			expired++
			expiredBytes += m.Bytes
		case m.ExpiresAt != nil && m.ExpiresAt.Before(soon):
			expiring++
		}
	}
	count := len(ms)
	if len(ms) > mcpListMax {
		ms = ms[:mcpListMax]
	}
	views := make([]listedRelease, 0, len(ms))
	for _, m := range ms {
		v, e := a.view(m, now)
		item := listedRelease{releaseView: v}
		if e != nil {
			item.Access = "unknown"
			a.reportOnce(m.Token, "unreadable access policy")
		} else {
			item.Protected = &v.Protected
		}
		if open := a.comments.open(m.Token); m.Comments || open > 0 {
			on := m.Comments
			item.Comments, item.OpenComments = &on, &open
		}
		views = append(views, item)
	}
	out := map[string]any{"releases": views, "count": count, "total_bytes": total,
		"truncated": count > len(views), "expiring_within_7_days": expiring,
		"expired_count": expired, "expired_bytes": expiredBytes}
	// Nobody knows whose a damaged manifest is, so every account is told that
	// its list may lack a release, and nothing else.
	if len(unreadable) > 0 {
		out["incomplete"] = true
		for _, token := range unreadable {
			a.reportOnce(token, "unreadable manifest")
		}
	}
	apiJSON(w, 200, out)
}

// reportOnce logs a damaged record the first time a listing meets it, so that
// repeated calls (a client can make many) do not flood the log. The sweeper
// still repeats unreadable manifests at its own pace.
func (a *apiServer) reportOnce(token, problem string) {
	if _, seen := a.reported.LoadOrStore(token+problem, true); !seen {
		auditLine("list", 500, "", token, problem)
	}
}
func (a *apiServer) view(m manifest, now time.Time) (releaseView, error) {
	p, e := a.s.policy(m.Token)
	return releaseViewOf(m, p, now), e
}
func decodeJSON(r io.Reader, v any) error {
	data, err := io.ReadAll(io.LimitReader(r, 16385))
	if err != nil {
		return err
	}
	if len(data) > 16384 {
		return errors.New("JSON exceeds limit")
	}
	return strictJSON(data, v)
}
func apiValidLabel(s string) bool {
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > 200 {
		return false
	}
	for _, c := range s {
		if unicode.IsControl(c) {
			return false
		}
	}
	return true
}
func (a *apiServer) password(w http.ResponseWriter, r *http.Request, id string, m manifest, reset bool) {
	password := ""
	if reset {
		var b [24]byte
		if _, e := rand.Read(b[:]); e != nil {
			apiError(w, 500, id, "could not generate password")
			return
		}
		password = base64.RawURLEncoding.EncodeToString(b[:])
	} else if r.Method == "PUT" {
		var body struct {
			Password string `json:"password"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 16384)
		if e := decodeJSON(r.Body, &body); e != nil {
			apiError(w, 400, id, "invalid password request")
			return
		}
		if body.Password == "" {
			apiError(w, 400, id, "password removal requires DELETE")
			return
		}
		password = body.Password
	}
	p, e := makeAccessPolicy(password)
	if e != nil {
		apiError(w, 400, id, "password must be 8 to 72 UTF-8 bytes without control characters")
		return
	}
	confirmation, _ := r.Context().Value(releaseConfirmationKey{}).(*releaseConfirmation)
	if e = a.s.setPolicyConfirmed(m.Token, p, confirmation); errors.Is(e, errConfirmationChanged) {
		apiError(w, 409, id, "release changed since confirmation")
		return
	} else if errors.Is(e, errCommentsPassword) {
		apiError(w, 409, id, errCommentsPassword.Error())
		return
	} else if e != nil {
		apiError(w, 500, id, "could not update release policy")
		return
	}
	v := releaseViewOf(m, p, time.Now())
	if reset {
		apiJSON(w, 200, map[string]any{"release": v, "username": "viewer", "password": password})
	} else {
		apiJSON(w, 200, v)
	}
}
func validIdempotency(s string) bool {
	if len(s) < 16 || len(s) > 128 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}
func (a *apiServer) diskOK(needed uint64, limits apiConfig) bool {
	var st syscall.Statfs_t
	if syscall.Statfs(a.incoming, &st) != nil {
		return false
	}
	return apiDiskAvailable(st, limits, needed)
}

// Preserve inode headroom as well as bytes: an archive of empty files must not
// exhaust the filesystem and prevent policy or credential-revocation writes.
// Filesystems with no fixed inode budget report Files==0 and skip this check.
func apiDiskAvailable(st syscall.Statfs_t, cfg apiConfig, needed uint64) bool {
	if st.Bsize <= 0 || cfg.MaxEntries < 1 {
		return false
	}
	blockSize := uint64(st.Bsize)
	free := ^uint64(0)
	if st.Bavail <= free/blockSize {
		free = st.Bavail * blockSize
	}
	if free < cfg.MinFreeBytes || free-cfg.MinFreeBytes < needed {
		return false
	}
	if st.Files > 0 {
		// Config validation caps MaxEntries at one million, so this cannot overflow.
		required := minFreeInodes + 5*uint64(cfg.MaxEntries) + 32
		if st.Ffree < required {
			return false
		}
	}
	return true
}
func (a *apiServer) upload(w http.ResponseWriter, r *http.Request, id string, identity agentIdentity) {
	limits := a.mcpLimits()
	key := r.Header.Get("Idempotency-Key")
	if !validIdempotency(key) {
		apiError(w, 400, id, "a URL-safe Idempotency-Key of 16 to 128 characters is required")
		return
	}
	if !a.rate("publish:"+identity.ID, a.cfg.PublishLimit, time.Hour, true) {
		apiError(w, 429, id, "publish attempt limit reached")
		return
	}
	select {
	case a.job <- struct{}{}:
		defer func() { <-a.job }()
	default:
		apiError(w, 429, id, "publisher busy; retry with the same key and bytes")
		return
	}
	if err := a.cleanup(time.Now()); err != nil {
		apiError(w, 500, id, "could not maintain private API state")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 170*time.Second)
	defer cancel()
	// Reserve for the spool, extracted source, publisher copy, and sidecars.
	needed := uint64(limits.MaxUploadBytes) + uint64(limits.MaxExtractBytes)*4
	if !a.diskOK(needed, limits) {
		apiError(w, 507, id, "insufficient free disk space")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, limits.MaxUploadBytes+65536)
	_, params, contentErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if contentErr != nil || params["boundary"] == "" {
		apiError(w, 400, id, "expected multipart metadata then artifact")
		return
	}
	guard := &multipartEndGuard{ReadCloser: r.Body, marker: []byte("\r\n--" + params["boundary"] + "--")}
	r.Body = guard
	mr, e := r.MultipartReader()
	if e != nil {
		apiError(w, 400, id, "expected multipart metadata then artifact")
		return
	}
	p, e := mr.NextRawPart()
	if e != nil || (p.FormName() != "metadata" || p.Header.Get("Content-Transfer-Encoding") != "") {
		apiError(w, 400, id, "metadata must be the first part")
		return
	}
	metadataBytes, e := io.ReadAll(io.LimitReader(p, 16385))
	if e != nil || len(metadataBytes) > 16384 {
		apiError(w, 400, id, "invalid metadata")
		return
	}
	var meta uploadMetadata
	if e = decodeJSON(strings.NewReader(string(metadataBytes)), &meta); e != nil || !apiValidLabel(meta.Label) {
		apiError(w, 400, id, "invalid metadata or label")
		return
	}
	policy, e := makeAccessPolicy(meta.Password)
	if e != nil {
		apiError(w, 400, id, "invalid viewer password")
		return
	}
	replayOnly, _ := ctx.Value(replayOnlyKey{}).(bool)
	if status, msg := a.checkLifecycle(meta, identity.Account, replayOnly || a.hasReplay(identity.ID, key)); status != 0 {
		apiError(w, status, id, msg)
		return
	}
	p, e = mr.NextRawPart()
	if e != nil || (p.FormName() != "artifact" || p.Header.Get("Content-Transfer-Encoding") != "") {
		apiError(w, 400, id, "artifact must be the second part")
		return
	}
	f, e := os.CreateTemp(a.incoming, "api-upload-")
	if e != nil {
		apiError(w, 500, id, "could not stage upload")
		return
	}
	defer os.Remove(f.Name())
	defer f.Close()
	h := spoolDigest(meta)
	reader := &archiveBudgetReader{r: p, left: limits.MaxUploadBytes, ctx: ctx}
	_, e = io.Copy(io.MultiWriter(f, h), reader)
	if e != nil {
		a.bodyError(w, id, e)
		return
	}
	if _, e = mr.NextRawPart(); e != io.EOF {
		if e == nil {
			e = errUnsafeArchive
		}
		a.bodyError(w, id, e)
		return
	}
	// MultipartReader stops at its closing boundary. Any bytes after it are not
	// part of the agreed request, including otherwise ignored MIME epilogues.
	// The total-body cap remains in force while exhausting the HTTP body.
	extra, e := io.ReadAll(io.LimitReader(r.Body, 65537))
	if e != nil {
		a.bodyError(w, id, e)
		return
	}
	if len(extra) > 0 || !guard.valid() {
		apiError(w, 400, id, "unexpected data after multipart body")
		return
	}
	confirmation, _ := ctx.Value(releaseConfirmationKey{}).(*releaseConfirmation)
	a.publishSpool(ctx, w, id, identity, key, meta, policy, f, hex.EncodeToString(h.Sum(nil)), limits, confirmation, replayOnly)
}

// spoolDigest starts the idempotency digest: canonical metadata without the
// password (compared separately against its bcrypt hash), then the spool bytes.
func spoolDigest(meta uploadMetadata) hash.Hash {
	meta.Password = ""
	canonical, _ := json.Marshal(meta)
	h := sha256.New()
	h.Write(canonical)
	h.Write([]byte{0})
	return h
}

// publishSpool turns a fully received private spool into a release: the
// idempotency record, extraction, publisher validation and activation are the
// same for MCP publishes and ticket uploads. The caller holds the publisher slot.
// With replayOnly it only answers from the record and never publishes.
// The key is checked again here and just before activation: a revocation that
// completes before that last registry read starts prevents activation.
func (a *apiServer) publishSpool(ctx context.Context, w http.ResponseWriter, id string, identity agentIdentity, key string, meta uploadMetadata, policy accessPolicy, f *os.File, digest string, limits apiConfig, confirmation *releaseConfirmation, replayOnly bool) {
	refuseKey := func() {
		w.Header().Set("WWW-Authenticate", "Bearer")
		apiError(w, 401, id, "the agent key was revoked or expired before publishing; this call published nothing")
	}
	if !a.keyActive(identity.ID, time.Now()) {
		refuseKey()
		return
	}
	rp := a.replayPath(identity.ID, key)
	old, e := readReplay(rp)
	if e == nil && time.Since(old.Created) <= replayLifetime {
		if rw, ok := w.(*apiResponse); ok && validToken(old.Release.Token) {
			rw.release = old.Release.Token
		}
		passwordMatches := meta.Password == "" && old.PasswordHash == ""
		if old.PasswordHash != "" {
			passwordMatches = (accessPolicy{Protected: true, PasswordHash: old.PasswordHash, UpdatedAt: old.Created}).Check("viewer", meta.Password)
		}
		if old.Digest != digest || !passwordMatches {
			apiError(w, 409, id, "idempotency key was used with a different body")
			return
		}
		if old.State != "complete" {
			if rw, ok := w.(*apiResponse); ok {
				rw.ambiguous = true
			}
			apiError(w, 409, id, "previous publish outcome is ambiguous; list your uploads before retrying")
			return
		}
		current, currentErr := a.s.info(old.Release.Token)
		if currentErr != nil || current.account() != identity.Account {
			apiError(w, 409, id, "original release is no longer active")
			return
		}
		now := time.Now()
		view, viewErr := a.view(current, now)
		if viewErr != nil {
			apiError(w, 500, id, "could not read release policy")
			return
		}
		view.Notice = publishNotice(a.s.rootWarning(ctx, current.Token, now), current, now)
		view.CommentsStatus = a.commentsStatus(ctx, current, view.Protected, true)
		apiJSON(w, 201, view)
		return
	}
	if replayOnly { // Missing, expired or unreadable by now.
		apiError(w, 409, id, "the earlier result of this publish is not available; this retry changed nothing")
		return
	}
	if e != nil && !errors.Is(e, os.ErrNotExist) {
		if rw, ok := w.(*apiResponse); ok {
			rw.ambiguous = true
		}
		apiError(w, 409, id, "previous publish outcome is ambiguous; list your uploads")
		return
	}
	// The target of an update must exist before extraction (it may have been
	// deleted since begin_upload), and the expiry must be valid.
	if status, msg := a.checkLifecycle(meta, identity.Account, false); status != 0 {
		apiError(w, status, id, msg)
		return
	}
	if _, e = f.Seek(0, io.SeekStart); e != nil {
		apiError(w, 500, id, "could not read staged upload")
		return
	}
	dir, e := os.MkdirTemp(a.incoming, "api-extract-")
	if e != nil {
		apiError(w, 500, id, "could not stage archive")
		return
	}
	defer removeStage(dir)
	source, e := extractArtifact(ctx, f, dir, limits)
	if e != nil {
		a.bodyError(w, id, e)
		return
	}
	// Validate before persisting intent so a normal publisher validation refusal
	// is a correctable 422, not a permanently ambiguous idempotency key.
	plan, e := inspectSource(source)
	if e != nil {
		// Only the publisher's own refusals are echoed: they name a path relative
		// to the upload. Other failures could carry server paths.
		var refusal *sourceRefusal
		if errors.As(e, &refusal) {
			apiErrorDetail(w, 422, id, "publisher refused artifact", refusal.entry, refusal.reason)
		} else {
			apiError(w, 422, id, "publisher refused artifact")
		}
		return
	}
	single, hasIndex := plan.single, plan.hasIndex
	plan.root.Close()
	if meta.SPA && (single || !hasIndex) {
		apiError(w, 422, id, "SPA requires a directory with a root index.html")
		return
	}
	if ctx.Err() != nil {
		apiError(w, 408, id, "request cancelled or timed out")
		return
	}
	if !a.diskOK(uint64(limits.MaxExtractBytes)*3, limits) {
		apiError(w, 507, id, "insufficient free disk space")
		return
	}
	record := apiReplay{Created: time.Now().UTC(), Digest: digest, State: "pending", PasswordHash: policy.PasswordHash}
	// The intent is written only just before activation, so an earlier failure
	// leaves the idempotency key usable.
	var intentMayExist bool
	var intentErr error
	opts := releaseOptions{Label: meta.Label, SPA: meta.SPA, Policy: &policy, Replace: meta.Token, Owner: identity.Account,
		Confirmation: confirmation, Comments: meta.Comments, BeforeActivate: func() error {
			// Before the record: a refused attempt leaves the key usable.
			if !a.keyActive(identity.ID, time.Now()) {
				return errKeyInactive
			}
			intentMayExist, intentErr = a.persistReplay(rp, record)
			return intentErr
		}}
	// An update without a password keeps the current access policy; removing
	// a password stays an explicit remove_password call.
	if meta.Token != "" && meta.Password == "" {
		opts.Policy = nil
	}
	// A new release takes the server default only when it has a password.
	if meta.Comments == nil && meta.Token == "" && a.cfg.DefaultComments && policy.Protected {
		opts.Comments = &a.cfg.DefaultComments
	}
	opts.ExpiresAt, opts.KeepExpiry, _ = a.expiresAt(meta.ExpiresInDays, meta.Token != "", time.Now())
	// A new release takes the server default; an update keeps its own choice.
	if opts.AfterExpiry = meta.AfterExpiry; opts.AfterExpiry == nil && meta.Token == "" {
		opts.AfterExpiry = &a.cfg.DefaultAfterExpiry
	}
	m, warning, e := a.s.publishRelease(ctx, source, opts)
	if e != nil && !intentMayExist { // Certainly nothing was published or recorded.
		switch {
		case errors.Is(e, errKeyInactive):
			refuseKey()
		case errors.Is(e, errConfirmationChanged):
			apiError(w, 409, id, "release changed since confirmation")
		case intentErr != nil:
			apiError(w, 500, id, "could not persist publish intent")
		case errors.Is(e, errNotActive) || errors.Is(e, errNotOwner):
			apiError(w, 404, id, "release not found")
		case errors.Is(e, errPolicyUnreadable):
			apiError(w, 500, id, "could not read release policy")
		case errors.Is(e, context.Canceled) || errors.Is(e, context.DeadlineExceeded):
			apiError(w, 408, id, "request cancelled or timed out")
		default:
			if status, msg, ok := commentProblem(e); ok {
				apiError(w, status, id, msg)
				return
			}
			apiError(w, 500, id, "could not prepare confirmed publish")
		}
		return
	}
	if rw, ok := w.(*apiResponse); ok && validToken(m.Token) {
		rw.release = m.Token
	}
	if e != nil { // Intent is deliberately retained: activation may have happened.
		if rw, ok := w.(*apiResponse); ok {
			rw.ambiguous = true
		}
		apiError(w, 500, id, "publish failed; list your uploads before retrying with a new key")
		return
	}
	record.State = "complete"
	now := time.Now()
	view, e := a.view(m, now)
	if e != nil {
		if rw, ok := w.(*apiResponse); ok {
			rw.ambiguous = true
		}
		apiError(w, 500, id, "publish outcome is ambiguous; list your uploads before retrying")
		return
	}
	view.Notice = publishNotice(warning, m, now)
	record.Release = view.stored()
	if _, e = a.persistReplay(rp, record); e != nil {
		if rw, ok := w.(*apiResponse); ok {
			rw.ambiguous = true
		}
		apiError(w, 500, id, "publish outcome is ambiguous; list your uploads before retrying")
		return
	}
	// After the record: reading the pages takes a while, and a retry must find
	// the outcome meanwhile.
	view.CommentsStatus = a.commentsStatus(ctx, m, view.Protected, true)
	apiJSON(w, 201, view)
}
func (a *apiServer) bodyError(w http.ResponseWriter, id string, e error) {
	var max *http.MaxBytesError
	switch {
	case errors.As(e, &max) || errors.Is(e, errArchiveLimit):
		apiError(w, 413, id, "upload or archive limit exceeded")
	case errors.Is(e, context.Canceled) || errors.Is(e, context.DeadlineExceeded):
		apiError(w, 408, id, "request cancelled or timed out")
	default:
		var ae *archiveError
		switch {
		case errors.As(e, &ae) && ae.unsupported:
			apiErrorDetail(w, 400, id, "unsupported archive format", "", ae.reason)
		case errors.As(e, &ae) && ae.unsafe:
			apiErrorDetail(w, 400, id, "unsafe archive entry", ae.entry, ae.reason)
		case errors.As(e, &ae):
			apiErrorDetail(w, 400, id, "malformed archive", ae.entry, ae.reason)
		default:
			apiErrorDetail(w, 400, id, "malformed archive", "", "the request body or archive could not be read")
		}
	}
}
func (a *apiServer) download(w http.ResponseWriter, r *http.Request, id string, m manifest) {
	// Build the entire bounded response while mutations are excluded. Never
	// commit HTTP/MCP success until every file and the compressor have closed.
	data, name, modified, single, status, message := a.downloadSnapshot(r.Context(), m.Token)
	if message != "" {
		apiError(w, status, id, message)
		return
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	if single {
		http.ServeContent(w, r, name, modified, bytes.NewReader(data))
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	_, _ = w.Write(data)
}

func (a *apiServer) downloadSnapshot(ctx context.Context, token string) (data []byte, name string, modified time.Time, single bool, status int, message string) {
	unlock, e := a.s.lockContext(ctx)
	if e != nil {
		if errors.Is(e, context.Canceled) || errors.Is(e, context.DeadlineExceeded) {
			return nil, "", modified, false, 408, "request cancelled or timed out"
		}
		return nil, "", modified, false, 500, "could not download release"
	}
	defer unlock()
	m, e := a.s.activeManifest(token)
	if e != nil {
		return nil, "", modified, false, 404, "release not found"
	}
	if m.Bytes > mcpInlineBytes {
		return nil, "", modified, false, 413, mcpTooLarge
	}
	root := a.s.releaseDir(m)
	var buf bytes.Buffer
	bounded := &archiveBudgetWriter{w: &buf, left: mcpInlineBytes}
	if m.OriginalFilename != "" {
		if filepath.Base(m.OriginalFilename) != m.OriginalFilename || strings.HasPrefix(m.OriginalFilename, ".") {
			return nil, "", modified, false, 500, "invalid stored release"
		}
		var f *os.File
		f, e = os.OpenFile(filepath.Join(root, m.OriginalFilename), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
		if e != nil {
			return nil, "", modified, false, 404, "release file not found"
		}
		var st os.FileInfo
		st, e = f.Stat()
		if e != nil || !st.Mode().IsRegular() {
			_ = f.Close()
			return nil, "", modified, false, 500, "invalid stored release"
		}
		_, e = io.Copy(bounded, &archiveBudgetReader{r: f, left: mcpInlineBytes + 1, ctx: ctx})
		e = errors.Join(e, f.Close())
		name, modified, single = m.OriginalFilename, st.ModTime(), true
	} else {
		if m.SourceBasename == "" || filepath.Base(m.SourceBasename) != m.SourceBasename || strings.HasPrefix(m.SourceBasename, ".") {
			return nil, "", modified, false, 500, "invalid stored release"
		}
		e = writeOriginalArchive(ctx, bounded, root, m.SourceBasename)
		name = m.SourceBasename + ".tar.gz"
	}
	if errors.Is(e, errArchiveLimit) {
		return nil, "", modified, false, 413, mcpTooLarge
	}
	if e != nil {
		return nil, "", modified, false, 500, "could not download release"
	}
	return buf.Bytes(), name, modified, single, 200, ""
}

// Authorize the same canonical URI that the static server will receive. Reject
// rather than clean ambiguous paths: cleaning A/../B after authorizing A could
// otherwise turn a public release into a password bypass for B. url.ParseRequestURI
// unescapes exactly once, matching Go's request URL and Caddy's file server.
// A literal percent (including a literal "%2e") in that decoded path is a real
// filename, not a request to decode twice. A raw "#" is never valid in a request
// target (RFC 9112 3.2): Caddy answers 400 before forwarding, and this rejects one
// that slips through (url.ParseRequestURI would keep it in the path or query).
// An encoded "%23" is an ordinary filename byte. rel is the decoded path below
// the token, without the slash that slash reports.
func authorizedURIToken(raw string) (token, rel string, slash, ok bool) {
	if len(raw) == 0 || len(raw) > 16384 || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.ContainsAny(raw, "\\\r\n\x00#") {
		return "", "", false, false
	}
	u, e := url.ParseRequestURI(raw)
	if e != nil || u.IsAbs() || u.Host != "" {
		return "", "", false, false
	}
	p := u.Path
	if strings.ContainsAny(p, "\\\x00\r\n") || strings.Contains(p, "//") {
		return "", "", false, false
	}
	trimmed := strings.TrimSuffix(p, "/")
	if path.Clean(trimmed) != trimmed {
		return "", "", false, false
	}
	parts := strings.Split(strings.TrimPrefix(trimmed, "/"), "/")
	if len(parts) == 0 || !validToken(parts[0]) {
		return "", "", false, false
	}
	for _, s := range parts {
		if s == "." || s == ".." || s == "" || strings.HasPrefix(s, ".") {
			return "", "", false, false
		}
	}
	return parts[0], strings.Join(parts[1:], "/"), p != trimmed, true
}

// checkViewer checks the visitor password of a request for a protected release.
// Pages and comments share it, so they share the cache and the guess limit too.
// It returns 0, or the status and error of the refusal.
func (a *apiServer) checkViewer(r *http.Request, token string, p accessPolicy) (int, string) {
	username, password, basicOK := "", "", false
	if len(r.Header.Get("Authorization")) <= 1024 {
		username, password, basicOK = r.BasicAuth()
	}
	if !basicOK || username != "viewer" || len(password) < 8 || len(password) > 72 || !utf8.ValidString(password) ||
		strings.ContainsFunc(password, unicode.IsControl) {
		return 401, "viewer authentication required"
	}
	cacheKey := a.viewerCacheKey(token, p.PasswordHash, username, password)
	if a.cachedViewer(cacheKey) {
		return 0, ""
	}
	// Cache hits bypass this budget. New login attempts are bounded before
	// bcrypt; a shared-IP attacker may temporarily delay NEW logins for this
	// release, but cannot knock out cached authenticated asset requests.
	if !a.rate("viewer-guess:"+rateIP(r)+":"+token, 10, time.Minute, true) {
		return 429, "new viewer login attempts temporarily limited"
	}
	valid := false
	select {
	case a.bcryptJobs <- struct{}{}:
		valid = p.Check(username, password)
		<-a.bcryptJobs
	default:
		return 429, "viewer authentication busy; retry shortly"
	}
	if !valid {
		return 401, "viewer authentication required"
	}
	a.rememberViewer(cacheKey)
	return 0, ""
}

func (a *apiServer) authorize(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != "GET" && r.Method != "HEAD" {
		methodError(w, id, "GET, HEAD")
		return
	}
	token, rel, slash, ok := authorizedURIToken(r.Header.Get("X-Forwarded-Uri"))
	if !ok {
		visitorError(w, 404, id, "link not found")
		return
	}
	// Read policy and content version together. The lock can be released
	// before bcrypt and the response: this content root is never overwritten.
	unlock, e := a.s.lockContext(r.Context())
	if e != nil {
		visitorError(w, 404, id, "link not found")
		return
	}
	m, manifestErr := a.s.activeManifest(token)
	p, policyErr := a.s.policy(token)
	// A damaged commented copy is never replaced by the originals.
	damaged := manifestErr == nil && m.Comments && !a.s.copyIntact(m)
	unlock()
	// Comments are only ever behind a password; anything else is damage.
	if manifestErr != nil || policyErr != nil || m.expired(time.Now()) || m.Comments && !p.Protected || damaged {
		visitorError(w, 404, id, "link not found")
		return
	}
	if p.Protected {
		if status, problem := a.checkViewer(r, token, p); status != 0 {
			if status == 401 {
				w.Header().Set("WWW-Authenticate", `Basic realm="fserver-`+token+`", charset="UTF-8"`)
			}
			visitorError(w, status, id, problem)
			return
		}
		w.Header().Set("X-Fserver-Cache-Control", "private, no-store")
	} else {
		// Releases can be updated in place: caches may store public bytes but
		// must revalidate (a cheap 304 with ETag), so an update shows at once.
		w.Header().Set("X-Fserver-Cache-Control", "public, no-cache")
	}
	w.Header().Set("X-Fserver-Content-Root", m.servedRoot())
	// Only an allowed request is a visit; offer never waits.
	if visit, ok := newVisitEvent(r.Header, m, rel, slash, a.ownHost, time.Now()); ok {
		// With a database the header is never used. The address is looked up only
		// for a visit that will be listed, and is not kept.
		if a.country != nil {
			visit.country = ""
			if !a.cfg.DisableVisits && !visit.bot {
				visit.country = a.country.lookup(clientIP(r))
			}
		}
		a.visits.offer(visit)
	}
	w.WriteHeader(204)
}

// multipart.Reader privately buffers past the terminal boundary. Track the raw
// stream as well, so MIME epilogues cannot be silently accepted from that buffer.
type multipartEndGuard struct {
	io.ReadCloser
	marker, tail, suffix []byte
	found, bad           bool
}

func (g *multipartEndGuard) Read(p []byte) (int, error) {
	n, e := g.ReadCloser.Read(p)
	if n > 0 {
		if g.found {
			if len(g.suffix)+n > 2 {
				g.bad = true
			}
			if len(g.suffix) < 3 {
				keep := n
				if keep > 3-len(g.suffix) {
					keep = 3 - len(g.suffix)
				}
				g.suffix = append(g.suffix, p[:keep]...)
			}
		} else {
			data := append(g.tail, p[:n]...)
			if i := bytes.Index(data, g.marker); i >= 0 {
				g.found = true
				g.suffix = append([]byte(nil), data[i+len(g.marker):]...)
				if len(g.suffix) > 2 {
					g.bad = true
					g.suffix = g.suffix[:3]
				}
				g.tail = nil
			} else {
				keep := len(g.marker) - 1
				if keep > len(data) {
					keep = len(data)
				}
				g.tail = append([]byte(nil), data[len(data)-keep:]...)
			}
		}
	}
	return n, e
}
func (g *multipartEndGuard) valid() bool {
	return g.found && !g.bad && (len(g.suffix) == 0 || bytes.Equal(g.suffix, []byte("\r\n")))
}

// A cache hit is bound to the release's CURRENT bcrypt hash, so policy changes
// invalidate it immediately. Credentials and the per-process HMAC key never
// leave memory. Cached authenticated visitors bypass the per-IP/per-release
// guess budget. Uncached new logins may be briefly throttled behind a shared NAT.
func (a *apiServer) viewerCacheKey(token, hash, username, password string) [32]byte {
	h := hmac.New(sha256.New, a.cacheSecret[:])
	for _, s := range []string{token, hash, username, password} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	var key [32]byte
	copy(key[:], h.Sum(nil))
	return key
}
func (a *apiServer) cachedViewer(key [32]byte) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	expiry, ok := a.viewerCache[key]
	if !ok {
		return false
	}
	if time.Now().Before(expiry) {
		return true
	}
	delete(a.viewerCache, key)
	return false
}
func (a *apiServer) rememberViewer(key [32]byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if len(a.viewerCache) >= 512 {
		var oldestKey [32]byte
		var oldest time.Time
		for k, expiry := range a.viewerCache {
			if !expiry.After(now) {
				delete(a.viewerCache, k)
				continue
			}
			if oldest.IsZero() || expiry.Before(oldest) {
				oldest = expiry
				oldestKey = k
			}
		}
		if len(a.viewerCache) >= 512 {
			delete(a.viewerCache, oldestKey)
		}
	}
	a.viewerCache[key] = now.Add(10 * time.Minute)
}

// expirySweepInterval is how often the serve command deletes the expired
// releases that are set to be deleted. Visitors are refused at expiry
// regardless (authorize).
const expirySweepInterval = 10 * time.Minute

// sweepExpired deletes every release whose expires_at has passed and whose
// after_expiry is delete, and writes one audit line per deletion, in the same
// shape as request audit lines. A release with an unreadable manifest is
// reported and left in place.
func (a *apiServer) sweepExpired(now time.Time) (int, error) {
	return a.sweepExpiredUntil(context.Background(), now)
}

// sweepExpiredUntil starts no further deletion once ctx ends, so that a stop
// does not wait for all of them.
func (a *apiServer) sweepExpiredUntil(ctx context.Context, now time.Time) (int, error) {
	expired, unreadable, err := a.s.expiredReleases(now)
	if err != nil {
		auditLine("expire", 500, "", "", "")
		return 0, err
	}
	for _, token := range unreadable {
		auditLine("expire", 500, "", token, "unreadable manifest")
	}
	deleted := 0
	var errs []error
	for _, token := range expired {
		if ctx.Err() != nil {
			break
		}
		ok, e := a.s.deleteExpired(token, now)
		if ok || e != nil {
			a.forget(token)
		}
		switch {
		case e != nil:
			auditLine("expire", 500, "", token, "")
			errs = append(errs, e)
		case ok:
			auditLine("expire", 200, "", token, "")
			deleted++
		}
	}
	return deleted, errors.Join(errs...)
}

// forget drops the visits and comments of a release that was deleted. Both
// keep the records of a release that is still there.
func (a *apiServer) forget(token string) {
	a.visits.forget(token)
	if a.comments.forget(token) != nil {
		auditLine("comments", 500, "", token, "could not remove comments")
	}
}

// sweep is one round of the regular clean-up.
func (a *apiServer) sweep(ctx context.Context, now time.Time) {
	_, _ = a.sweepExpiredUntil(ctx, now)
	if ctx.Err() == nil && a.comments.sweep(now) != nil {
		auditLine("comments", 500, "", "", "could not clean up comments")
	}
}

// runExpirySweeper sweeps at start and then every interval until ctx ends.
func (a *apiServer) runExpirySweeper(ctx context.Context, interval time.Duration) {
	a.sweep(ctx, time.Now())
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.sweep(ctx, time.Now())
		}
	}
}

// auditLine records work the service does on its own. problem is static text.
func auditLine(operation string, status int, agent, release, problem string) {
	line := map[string]any{"ambiguous": false, "operation": operation, "status": status, "duration_ms": 0, "agent": agent, "release": release, "request_id": requestID()}
	if problem != "" {
		line["error"] = problem
	}
	b, _ := json.Marshal(line)
	_ = json.NewEncoder(os.Stderr).Encode(json.RawMessage(b))
}
