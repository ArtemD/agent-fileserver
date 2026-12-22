package main

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The HTTP side of visitor comments: the script, and behind the release
// password the list, new comments and screenshots. Nothing here manages a
// release, no answer carries CORS headers, no visit is recorded and nothing a
// visitor sends is logged.

//go:embed ui/comments.js
var commentScript []byte

const (
	commentScriptPath = "/_fserver-comments.js"

	commentBodyLimit     = 32 << 10
	commentReceiveWindow = time.Minute

	// Writes and reads of one client (rateIP) on one release.
	commentPostLimit   = 30
	commentShotLimit   = 30
	commentWriteWindow = 10 * time.Minute
	commentReadLimit   = 120
	commentReadWindow  = time.Minute

	// The counters share the bounded rate table with the authentication
	// counters, and take at most this much of it.
	commentRatePrefix  = "comment-"
	commentRateEntries = 1024
)

// commentUploads bounds the screenshot bodies held in memory at once.
var commentUploads = make(chan struct{}, 4)

// commentRoute splits /TOKEN/_fserver-comments[/rest]; rest keeps its slash.
func commentRoute(p string) (token, rest string, ok bool) {
	p, ok = strings.CutPrefix(p, "/")
	if !ok {
		return "", "", false
	}
	token, p, ok = strings.Cut(p, "/")
	if !ok || !validToken(token) {
		return "", "", false
	}
	rest, ok = strings.CutPrefix(p, reservedCommentsName)
	if !ok || rest != "" && rest[0] != '/' {
		return "", "", false
	}
	return token, rest, true
}

func commentsPath(p string) bool {
	_, _, ok := commentRoute(p)
	return ok || p == commentScriptPath
}

func commentsGone(w http.ResponseWriter, id string) {
	apiError(w, 404, id, "comments are not available")
}

// commentCached answers GET and HEAD of bytes that a cache may keep, as long
// as it asks again every time.
func commentCached(w http.ResponseWriter, r *http.Request, cache, etag, contentType string, body []byte) {
	if rw, ok := w.(*apiResponse); ok {
		rw.revalidate = cache
	}
	h := w.Header()
	h.Set("ETag", etag)
	for _, tag := range strings.Split(strings.Join(r.Header.Values("If-None-Match"), ","), ",") {
		if tag = strings.TrimPrefix(strings.TrimSpace(tag), "W/"); tag == etag || tag == "*" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	h.Set("Content-Type", contentType)
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

func commentETag(parts ...[]byte) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write(p)
		h.Write([]byte{0})
	}
	return `"` + hex.EncodeToString(h.Sum(nil)) + `"`
}

// sameOriginWrite refuses a write that a page of another site could cause. A
// browser attaches the visitor's password by itself, but it cannot send the
// custom header across origins without a preflight, which is never allowed.
func (a *apiServer) sameOriginWrite(r *http.Request) bool {
	u, err := url.Parse(a.s.baseURL)
	if err != nil {
		return false
	}
	absentOr := func(name, want string) bool {
		v := r.Header.Values(name)
		return len(v) == 0 || len(v) == 1 && v[0] == want
	}
	return slices.Equal(r.Header.Values("X-Fserver-Comment"), []string{"1"}) &&
		absentOr("Sec-Fetch-Site", "same-origin") && absentOr("Origin", u.Scheme+"://"+u.Host)
}

// commentState reads the release under the publisher lock. When the release
// takes comments the lock stays held and the caller unlocks. Everything else
// is answered alike.
func (a *apiServer) commentState(ctx context.Context, token string) (manifest, accessPolicy, func(), bool) {
	unlock, err := a.s.lockContext(ctx)
	if err != nil {
		return manifest{}, accessPolicy{}, nil, false
	}
	m, manifestErr := a.s.activeManifest(token)
	p, policyErr := a.s.policy(token)
	if manifestErr != nil || policyErr != nil || m.expired(time.Now()) || !m.Comments || !a.s.copyIntact(m) || !p.Protected {
		unlock()
		return manifest{}, accessPolicy{}, nil, false
	}
	return m, p, unlock, true
}

// commentRecheck runs after the password check and the body, which hold no
// lock. When it succeeds the publisher lock is held, so nothing about the
// release changes until the caller has written. A read is checked before and
// after it, see commentRead.
func (a *apiServer) commentRecheck(w http.ResponseWriter, r *http.Request, id, token, hash string) (manifest, func(), bool) {
	m, p, unlock, ok := a.commentState(r.Context(), token)
	if !ok {
		commentsGone(w, id)
		return manifest{}, nil, false
	}
	if p.PasswordHash != hash {
		unlock()
		apiError(w, 401, id, "viewer authentication required")
		return manifest{}, nil, false
	}
	return m, unlock, true
}

// commentRead runs read between two checks. It needs only the store's own lock,
// so a large file does not hold up visitors of other releases. The check after
// it decides: a password changed meanwhile must not show what was written since.
func (a *apiServer) commentRead(w http.ResponseWriter, r *http.Request, id, token, hash string, read func() error) (manifest, bool) {
	_, unlock, ok := a.commentRecheck(w, r, id, token, hash)
	if !ok {
		return manifest{}, false
	}
	unlock()
	err := read()
	m, unlock, ok := a.commentRecheck(w, r, id, token, hash)
	if !ok {
		return manifest{}, false
	}
	unlock()
	if err != nil {
		commentStoreError(w, id, err, "could not read comments")
		return manifest{}, false
	}
	return m, true
}

// contentVersion is when the content that visitors see now was published. Only
// an update in place moves UpdatedAt.
func contentVersion(m manifest) time.Time {
	if m.UpdatedAt != nil {
		return m.UpdatedAt.UTC()
	}
	return m.CreatedAt.UTC()
}

// commentRate counts like rate, but a new comment counter only ever pushes out
// another comment counter, so visitors cannot clear anyone's authentication
// counters.
func (a *apiServer) commentRate(key string, limit int, window time.Duration) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	r, ok := a.rates[key]
	if ok && now.Sub(r.since) >= window {
		delete(a.rates, key)
		r, ok = apiRate{}, false
	}
	if !ok {
		own, oldest := 0, ""
		var when time.Time
		for k, v := range a.rates {
			if now.Sub(v.timeUsed) > time.Hour {
				delete(a.rates, k)
			} else if strings.HasPrefix(k, commentRatePrefix) {
				own++
				if oldest == "" || v.timeUsed.Before(when) {
					oldest, when = k, v.timeUsed
				}
			}
		}
		if own >= commentRateEntries || len(a.rates) >= 4096 {
			if own == 0 {
				return false
			}
			delete(a.rates, oldest)
		}
		r.since = now
	}
	if r.count >= limit {
		return false
	}
	r.count++
	r.timeUsed = now
	a.rates[key] = r
	return true
}

// commentFailure is the answer to a refusal of the comment store. fallback
// covers what has no error of its own: a disk or file failure.
func commentFailure(err error, fallback string) (int, string) {
	switch {
	case errors.Is(err, errCommentInvalid):
		return 400, "invalid comment"
	case errors.Is(err, errCommentNotFound):
		return 404, "comments are not available"
	case errors.Is(err, errCommentConflict):
		return 409, "comment id is already in use"
	case errors.Is(err, errCommentImage):
		return 422, "not a usable image"
	case errors.Is(err, errCommentBusy):
		return 429, "another image is being processed"
	case errors.Is(err, errCommentLimit):
		return 507, "comment limit reached"
	case errors.Is(err, errCommentsUnreadable):
		return 500, "could not read comments"
	}
	return 500, fallback
}

func commentStoreError(w http.ResponseWriter, id string, err error, fallback string) {
	status, problem := commentFailure(err, fallback)
	apiError(w, status, id, problem)
}

// commentBody reads a request body of at most limit bytes within the receive
// window, and answers a refusal itself.
func commentBody(w http.ResponseWriter, r *http.Request, id string, limit int64, tooLarge string) ([]byte, bool) {
	if r.ContentLength > limit {
		apiError(w, 413, id, tooLarge)
		return nil, false
	}
	// Unsupported writers (tests) keep their own behaviour.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(commentReceiveWindow))
	data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded):
		apiError(w, 408, id, "request cancelled or timed out")
	case err != nil:
		apiError(w, 400, id, "invalid comment")
	case int64(len(data)) > limit:
		apiError(w, 413, id, tooLarge)
	default:
		return data, true
	}
	return nil, false
}

func (a *apiServer) serveComments(w http.ResponseWriter, r *http.Request, id string) {
	if !canonicalPath(r) {
		commentsGone(w, id)
		return
	}
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	if r.URL.Path == commentScriptPath {
		if !read {
			methodError(w, id, "GET, HEAD")
			return
		}
		sum := sha256.Sum256(commentScript)
		commentCached(w, r, "public, no-cache", `"`+hex.EncodeToString(sum[:])+`"`, "text/javascript; charset=utf-8", commentScript)
		return
	}
	token, rest, ok := commentRoute(r.URL.Path)
	screenshot, isImage := strings.CutPrefix(rest, "/screenshots/")
	switch {
	case !ok || r.URL.RawQuery != "" || r.URL.ForceQuery:
		commentsGone(w, id)
	case rest == "":
		switch {
		case read:
			a.listComments(w, r, id, token)
		case r.Method == http.MethodPost:
			a.writeComment(w, r, id, token, false)
		default:
			methodError(w, id, "GET, HEAD, POST")
		}
	case rest == "/screenshots":
		if r.Method != http.MethodPost {
			methodError(w, id, "POST")
			return
		}
		a.writeComment(w, r, id, token, true)
	case isImage && validToken(screenshot):
		if !read {
			methodError(w, id, "GET, HEAD")
			return
		}
		a.showScreenshot(w, r, id, token, screenshot)
	default:
		commentsGone(w, id)
	}
}

// commentViewer lets in whoever knows the release password, within a rate. It
// returns the password hash that was checked. The refusal has no
// WWW-Authenticate, so that polling never opens a password prompt.
func (a *apiServer) commentViewer(w http.ResponseWriter, r *http.Request, id, token, kind string, limit int, window time.Duration) (string, bool) {
	_, p, unlock, ok := a.commentState(r.Context(), token)
	if !ok {
		commentsGone(w, id)
		return "", false
	}
	unlock() // bcrypt is slow
	if status, problem := a.checkViewer(r, token, p); status != 0 {
		apiError(w, status, id, problem)
		return "", false
	}
	if !a.commentRate(commentRatePrefix+kind+":"+rateIP(r)+":"+token, limit, window) {
		apiError(w, 429, id, "too many comments")
		return "", false
	}
	if rw, ok := w.(*apiResponse); ok {
		rw.release = token
	}
	return p.PasswordHash, true
}

func (a *apiServer) listComments(w http.ResponseWriter, r *http.Request, id, token string) {
	hash, ok := a.commentViewer(w, r, id, token, "read", commentReadLimit, commentReadWindow)
	if !ok {
		return
	}
	var comments []comment
	var etag string
	m, ok := a.commentRead(w, r, id, token, hash, func() (err error) {
		comments, etag, err = a.comments.list(token)
		return err
	})
	if !ok {
		return
	}
	version := contentVersion(m)
	body, err := json.Marshal(struct {
		Version  time.Time `json:"version"`
		Comments []comment `json:"comments"`
	}{version, comments})
	if err != nil {
		apiError(w, 500, id, "could not read comments")
		return
	}
	// The version too: an update must not be answered with 304.
	commentCached(w, r, "private, no-cache", commentETag([]byte(etag), []byte(version.Format(time.RFC3339Nano))), "application/json", body)
}

func (a *apiServer) showScreenshot(w http.ResponseWriter, r *http.Request, id, token, screenshot string) {
	hash, ok := a.commentViewer(w, r, id, token, "read", commentReadLimit, commentReadWindow)
	if !ok {
		return
	}
	var data []byte
	var contentType string
	if _, ok = a.commentRead(w, r, id, token, hash, func() (err error) {
		data, contentType, err = a.comments.screenshot(token, screenshot)
		return err
	}); !ok {
		return
	}
	// A visitor made these bytes: they are only ever an image.
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Content-Disposition", "inline")
	commentCached(w, r, "private, no-cache", commentETag(data), contentType, data)
}

// writeComment stores a comment, or with image a screenshot for one.
func (a *apiServer) writeComment(w http.ResponseWriter, r *http.Request, id, token string, image bool) {
	if !a.sameOriginWrite(r) {
		apiError(w, 403, id, "comment request refused")
		return
	}
	kind, limit, need := "post", commentPostLimit, uint64(commentFileLimit)
	if image {
		kind, limit, need = "shot", commentShotLimit, uint64(commentImageStored)
	}
	hash, ok := a.commentViewer(w, r, id, token, kind, limit, commentWriteWindow)
	if !ok {
		return
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || image && media != "image/png" && media != "image/jpeg" || !image && media != "application/json" {
		apiError(w, 415, id, "unsupported comment type")
		return
	}
	if !a.diskOK(need, a.cfg) {
		apiError(w, 507, id, "no space for comments")
		return
	}
	var in commentInput
	var picture []byte
	if image {
		select {
		case commentUploads <- struct{}{}:
			defer func() { <-commentUploads }()
		default:
			apiError(w, 429, id, "another image is being processed")
			return
		}
		data, ok := commentBody(w, r, id, commentImageInput, "image is too large")
		if !ok {
			return
		}
		if picture, err = a.comments.prepareImage(media, data); errors.Is(err, errCommentLimit) {
			// Here the limit is the size of this image, not of the page's store.
			apiError(w, 413, id, "image is too large")
			return
		} else if err != nil {
			commentStoreError(w, id, err, "could not save comment")
			return
		}
	} else {
		data, ok := commentBody(w, r, id, commentBodyLimit, "comment is too large")
		if !ok {
			return
		}
		if in, err = decodeCommentInput(data); err != nil {
			commentStoreError(w, id, err, "could not save comment")
			return
		}
	}
	m, unlock, ok := a.commentRecheck(w, r, id, token, hash)
	if !ok {
		return
	}
	// Again: a slow body leaves time for the disk to fill.
	if !a.diskOK(need, a.cfg) {
		unlock()
		apiError(w, 507, id, "no space for comments")
		return
	}
	var answer any
	created := true
	if image {
		var screenshot string
		screenshot, err = a.comments.addScreenshot(token, picture, time.Now())
		answer = map[string]string{"id": screenshot}
	} else {
		answer, created, err = a.comments.add(token, in, "visitor", contentVersion(m), time.Now())
	}
	unlock()
	switch {
	case err != nil:
		commentStoreError(w, id, err, "could not save comment")
	case created:
		apiJSON(w, 201, answer)
	default:
		apiJSON(w, 200, answer)
	}
}
