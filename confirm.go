package main

// Human confirmation (MCP 2026-07-28 elicitation over multi round-trip
// requests) for the actions that cannot be undone or make a release public:
// delete_release, remove_password, an update in place and set_expiry choosing
// deletion after expiry. The model chooses
// tool arguments, so an argument cannot prove consent; the client asks the
// person in a form and retries the same call with their answer.
//
// Only clients that declare form elicitation on a 2026-07-28 request are
// asked. Everyone else keeps the earlier behaviour, so this protects people
// using an honest client (a model talked into an action by text it read),
// not against a malicious client, which authentication and account
// separation still handle.
//
// A request whose idempotency key already has a record is a retry and is not
// asked about. It then runs in replay-only mode, which the publisher never
// leaves: it returns the recorded result or an error.
//
// No state is stored: requestState is an expiry plus an HMAC, under a
// per-process random key, over the caller's account and key, the tool and the
// complete tool arguments and the release state shown to the user. A restart
// drops pending confirmations, which are then asked again.
//
// The domain settings (set_front_page, set_favicon) are stricter: a client
// that cannot ask is refused, and the write requires the approval.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	confirmInputID  = "confirm"
	confirmLifetime = 10 * time.Minute
	confirmLabelMax = 80
	// confirmMinProtocol is the first revision with multi round-trip requests.
	confirmMinProtocol = "2026-07-28"
)

type mcpCallKey struct{}
type releaseConfirmationKey struct{}

// replayOnlyKey marks an in-process request that skipped the question because
// it is a retry, so it must not publish. Only mcpConfirm sets it.
type replayOnlyKey struct{}

var errConfirmationChanged = errors.New("release changed since confirmation")

// confirmNote is added to the descriptions of the confirmed tools.
const confirmNote = " Clients that support it ask the user to confirm first; if the user declines, nothing changes: do not retry unless the user asks."

// confirmTarget names one action exactly; the requestState is bound to it.
type confirmTarget struct {
	Tool, Token string
	Arguments   [sha256.Size]byte
	Release     releaseConfirmation
	// For updates only, and both covered by Arguments: the idempotency key to
	// look up and the options the prompt names.
	Key     string
	Options publishOptions
	// Comment is what delete_comment shows, covered by Arguments.
	Comment *commentPrompt
}

// releaseConfirmation identifies the manifest and access policy together. It
// stays inside the server, including when carried by a one-time upload ticket.
type releaseConfirmation [sha256.Size]byte

// confirmationSnapshot and check run with the store lock held. Use the bytes
// even if they fail to parse, and distinguish an absent policy from one that
// cannot be read safely. All three states can be used for deletion. Expired is
// part of it because an approval may reopen a link only if the prompt said so.
func (s *store) confirmationSnapshot(m manifest) (releaseConfirmation, error) {
	policy, err := s.policyBytes(m.Token)
	snapshot := struct {
		Release     manifest
		PolicyState string
		PolicyBytes [sha256.Size]byte
		Expired     bool
	}{Release: m, Expired: m.expired(time.Now())}
	switch {
	case err == nil:
		snapshot.PolicyState = "present"
		snapshot.PolicyBytes = sha256.Sum256(policy)
		_, err = decodeAccessPolicy(policy)
	case errors.Is(err, fs.ErrNotExist):
		snapshot.PolicyState = "missing"
	default:
		snapshot.PolicyState = "unreadable"
	}
	data, _ := json.Marshal(snapshot)
	return sha256.Sum256(data), err
}

func (c *releaseConfirmation) check(s *store, m manifest) error {
	if c == nil {
		return nil
	}
	current, _ := s.confirmationSnapshot(m)
	if *c != current {
		return errConfirmationChanged
	}
	return nil
}

// confirmPublishDigest hashes typed arguments independent of JSON formatting.
// Keep the small fields in their normal JSON representation and stream bulk
// strings into the hash to avoid making another full copy of an inline upload.
func confirmPublishDigest(args mcpPublishArgs) [sha256.Size]byte {
	archive, files := args.ArchiveBase64, args.Files
	args.ArchiveBase64, args.Files = nil, nil
	meta, _ := json.Marshal(args)
	h := sha256.New()
	_, _ = h.Write(meta)
	var buf [32 << 10]byte
	writeString := func(value *string) {
		if value == nil {
			_, _ = h.Write([]byte{0})
			return
		}
		buf[0] = 1
		_, _ = h.Write(binary.BigEndian.AppendUint64(buf[:1], uint64(len(*value))))
		for remaining := *value; len(remaining) > 0; {
			n := copy(buf[:], remaining)
			_, _ = h.Write(buf[:n])
			remaining = remaining[n:]
		}
	}
	writeString(archive)
	if files == nil {
		_, _ = h.Write([]byte{0})
	} else {
		_, _ = h.Write([]byte{1})
	}
	for _, f := range files {
		writeString(&f.Path)
		writeString(f.Text)
		writeString(f.ContentBase64)
	}
	var digest [sha256.Size]byte
	h.Sum(digest[:0])
	return digest
}

// clientCanConfirm reports whether this request's client said it can show a
// form: a 2026-07-28 request whose _meta client capabilities include
// elicitation (form, or no mode, which means form).
func clientCanConfirm(req *mcp.CallToolRequest) bool {
	if req == nil || req.Session == nil {
		return false
	}
	p := req.Session.InitializeParams()
	if p == nil || p.ProtocolVersion < confirmMinProtocol || p.Capabilities == nil || p.Capabilities.Elicitation == nil {
		return false
	}
	e := p.Capabilities.Elicitation
	return e.Form != nil || e.URL == nil
}

func (a *apiServer) confirmMAC(id agentIdentity, t confirmTarget, expiry int64) []byte {
	m := hmac.New(sha256.New, a.confirmSecret[:])
	for _, s := range []string{"agent-fileserver confirm v2", id.Account, id.ID, t.Tool, t.Token,
		strconv.FormatInt(expiry, 10)} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(s)))
		m.Write(n[:])
		m.Write([]byte(s))
	}
	m.Write(t.Arguments[:])
	m.Write(t.Release[:])
	return m.Sum(nil)
}

func (a *apiServer) confirmState(id agentIdentity, t confirmTarget, now time.Time) string {
	expiry := now.Add(confirmLifetime).Unix()
	b := binary.BigEndian.AppendUint64(nil, uint64(expiry))
	return base64.RawURLEncoding.EncodeToString(append(b, a.confirmMAC(id, t, expiry)...))
}

func (a *apiServer) confirmStateValid(id agentIdentity, t confirmTarget, state string, now time.Time) bool {
	b, err := base64.RawURLEncoding.DecodeString(state)
	if err != nil || len(b) != 8+sha256.Size {
		return false
	}
	expiry := int64(binary.BigEndian.Uint64(b[:8]))
	if now.Unix() > expiry || expiry > now.Add(confirmLifetime).Unix() {
		return false
	}
	return hmac.Equal(b[8:], a.confirmMAC(id, t, expiry))
}

// confirmLabel is the release label as one short line of plain text.
func confirmLabel(label string) string {
	label = strings.Join(strings.FieldsFunc(label, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	}), " ")
	if r := []rune(label); len(r) > confirmLabelMax {
		label = string(r[:confirmLabelMax-1]) + "…"
	}
	return label
}

func (a *apiServer) confirmPrompt(t confirmTarget, v manifest) (message, checkbox string) {
	name := "this release"
	if label := confirmLabel(v.Label); label != "" {
		name = fmt.Sprintf("the release %q", label)
	}
	switch t.Tool {
	case "delete_release":
		return fmt.Sprintf("Delete %s permanently? The link %s stops working and the release cannot be restored.", name, v.URL),
			"Yes, delete it"
	case "remove_password":
		return fmt.Sprintf("Remove the visitor password from %s? Anyone with the link %s can then open it.", name, v.URL),
			"Yes, make it public"
	case "delete_comment":
		c := t.Comment
		replies := ""
		switch {
		case c.replies == 1:
			replies = " and its 1 reply"
		case c.replies > 1:
			replies = fmt.Sprintf(" and its %d replies", c.replies)
		}
		return fmt.Sprintf("Delete the comment by %q%s permanently from %s at %s? It cannot be restored. The comment says: %q",
			confirmLabel(c.name), replies, name, v.URL, confirmLabel(c.text)), "Yes, delete it"
	}
	o := t.Options
	if t.Tool == "set_expiry" {
		if *o.ExpiresInDays == 0 {
			if v.expired(time.Now()) {
				return fmt.Sprintf("Set %s to be deleted after expiry? It has expired: the link %s works again, with no end date. If an expiry date is set later, it is deleted permanently on that date.", name, v.URL),
					"Yes, delete it after expiry"
			}
			return fmt.Sprintf("Set %s to be deleted after expiry? It will not expire now, but if an expiry date is set later, it is deleted permanently on that date. Link: %s", name, v.URL),
				"Yes, delete it after expiry"
		}
		message = fmt.Sprintf("Delete %s permanently %s from now? The link %s then stops working and the release cannot be restored.",
			name, confirmDays(*o.ExpiresInDays), v.URL)
		if v.expired(time.Now()) {
			message += " It has expired: the link works again until then."
		}
		return message, "Yes, delete it then"
	}
	message = fmt.Sprintf("Replace the content of %s with the new upload? Visitors see the new content at once. "+
		"Links stay under %s/%s/, but the exact page or file link can change.", name, a.s.baseURL, t.Token)
	if o.Password != nil {
		message += " A new visitor password will be set."
	}
	if o.Comments != nil && *o.Comments != v.Comments {
		if *o.Comments {
			message += " Visitor comments will be turned on."
		} else {
			message += " Visitor comments will be turned off; the existing ones are kept and hidden."
		}
	}
	// The choice in force after the update: the one given, else the current one.
	after := v.afterExpiry()
	if o.AfterExpiry != nil {
		after = *o.AfterExpiry
	}
	if days := o.ExpiresInDays; days != nil {
		if v.expired(time.Now()) {
			message += " It has expired, so its link works again."
		}
		switch {
		case *days == 0:
			message += " It will never expire."
		case after == afterExpiryDelete:
			message += fmt.Sprintf(" It will be deleted automatically in %s.", confirmDays(*days))
		default:
			message += fmt.Sprintf(" Its link will stop working in %s; the release is kept.", confirmDays(*days))
		}
	}
	// With a date in days the sentence above already says what happens then.
	// Without days the current date stays, also for the new content.
	switch {
	case o.ExpiresInDays == nil && after == afterExpiryDelete && v.ExpiresAt != nil:
		message += fmt.Sprintf(" The release, new content included, will be deleted permanently at %s.",
			v.ExpiresAt.UTC().Format("2006-01-02 15:04 UTC"))
	case o.AfterExpiry != nil && (o.ExpiresInDays == nil || *o.ExpiresInDays == 0):
		switch {
		case o.ExpiresInDays != nil && after == afterExpiryDelete:
			message += " If an expiry date is set later, it will be deleted permanently on that date."
		case o.ExpiresInDays != nil:
			message += " If an expiry date is set later, it will be kept after that date."
		case after == afterExpiryDelete:
			message += " It will be deleted permanently when it expires."
		default:
			message += " It will be kept when it expires."
		}
	}
	// An empty label keeps the current one.
	if o.Label != "" && o.Label != v.Label {
		message += fmt.Sprintf(" The label becomes %q.", confirmLabel(o.Label))
	}
	return message, "Yes, replace the content"
}

func confirmDays(n int) string {
	if n == 1 {
		return "1 day"
	}
	return fmt.Sprintf("%d days", n)
}

// hasReplay reports whether this key already has an idempotency record that the
// publisher would honour. An unreadable one counts: it cannot be published over.
func (a *apiServer) hasReplay(keyID, key string) bool {
	r, err := readReplay(a.replayPath(keyID, key))
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	return time.Since(r.Created) <= replayLifetime
}

func (s *store) confirmationTarget(token, account string) (manifest, releaseConfirmation, string) {
	unlock, err := s.lock()
	if err != nil {
		return manifest{}, releaseConfirmation{}, "could not prepare the confirmation"
	}
	defer unlock()
	m, err := s.activeManifest(token)
	if err != nil || m.account() != account {
		return manifest{}, releaseConfirmation{}, "release not found"
	}
	snapshot, err := s.confirmationSnapshot(m)
	if err != nil {
		return m, snapshot, "could not read release policy"
	}
	return m, snapshot, ""
}

// mcpConfirm attaches the approved release state, or the replay-only mode of a
// retry, to the in-process request.
// A non-nil result is a prompt, refusal, or lookup error.
func (a *apiServer) mcpConfirm(ctx context.Context, t confirmTarget, digest func() [sha256.Size]byte) (context.Context, *mcp.CallToolResult) {
	req, _ := ctx.Value(mcpCallKey{}).(*mcp.CallToolRequest)
	if !clientCanConfirm(req) || !validToken(t.Token) {
		return ctx, nil // earlier behaviour; an invalid token is refused by the action itself
	}
	identity, ok := ctx.Value(mcpIdentityKey{}).(agentIdentity)
	if !ok {
		return ctx, mcpFailure("missing authenticated request")
	}
	// Look the release up with the caller's account first: an unknown or
	// other account's release is refused exactly as before, with no prompt.
	v, snapshot, failure := a.s.confirmationTarget(t.Token, identity.Account)
	// An unreadable policy does not stop a deletion, and waits for the replay
	// lookup of an update: a retry is answered from its record.
	unreadable := failure == "could not read release policy" && (t.Tool == "delete_release" || t.Key != "")
	if failure != "" && !unreadable {
		return ctx, mcpFailure(failure)
	}
	// Refused whatever the answer, so not asked.
	if t.Tool == "remove_password" && v.Comments {
		return ctx, mcpFailure(errCommentsPassword.Error())
	}
	t.Release = snapshot
	if digest != nil {
		t.Arguments = digest()
	}
	now := time.Now()
	answer, answered := req.Params.InputResponses[confirmInputID]
	answered = answered && a.confirmStateValid(identity, t, req.Params.RequestState, now)
	accepted := false
	if answered {
		r, _ := answer.(*mcp.ElicitResult)
		accepted = r != nil && r.Action == "accept" && r.Content["confirm"] == true
		if !accepted {
			return ctx, mcpFailure("cancelled: the user did not confirm")
		}
	}
	if t.Key != "" && a.hasReplay(identity.ID, t.Key) {
		return context.WithValue(ctx, replayOnlyKey{}, true), nil
	}
	// Do not ask about an update that would be refused: the release has expired
	// and no new expiry revives it.
	if t.Key != "" && t.Options.ExpiresInDays == nil && v.expired(now) {
		return ctx, mcpFailure("release not found")
	}
	if t.Key != "" && a.commentsNeedPassword(t.Options.Comments, t.Options.Password != nil, t.Token) {
		return ctx, mcpFailure(errCommentsNeedPassword.Error())
	}
	if failure != "" && t.Tool != "delete_release" {
		return ctx, mcpFailure(failure)
	}
	if accepted {
		return context.WithValue(ctx, releaseConfirmationKey{}, &snapshot), nil
	}
	// First call, or an answer without a valid state for this exact action
	// (expired, tampered, from another call or a restart): ask (again).
	message, checkbox := a.confirmPrompt(t, v)
	return ctx, confirmForm(message, checkbox, a.confirmState(identity, t, now))
}

// confirmForm is the request for a person's answer.
func confirmForm(message, checkbox, state string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		InputRequests: mcp.InputRequestMap{confirmInputID: &mcp.ElicitParams{Mode: "form", Message: message,
			RequestedSchema: map[string]any{"type": "object", "required": []string{"confirm"},
				"properties": map[string]any{"confirm": map[string]any{"type": "boolean", "title": checkbox, "default": false}}}}},
		RequestState: state,
	}
}

// mcpConfirmDomain asks about a change of a domain setting. It returns a nil
// result only with an accepted, valid answer, whose approval is then in the
// context; unlike mcpConfirm, it never lets a client through unasked.
func (a *apiServer) mcpConfirmDomain(ctx context.Context, tool string, arguments [sha256.Size]byte, c domainChange) (context.Context, *mcp.CallToolResult) {
	req, _ := ctx.Value(mcpCallKey{}).(*mcp.CallToolRequest)
	if !clientCanConfirm(req) {
		return ctx, mcpFailure("confirmation required")
	}
	identity, ok := ctx.Value(mcpIdentityKey{}).(agentIdentity)
	if !ok {
		return ctx, mcpFailure("missing authenticated request")
	}
	v, err := a.domainTarget(c.token)
	if err != nil {
		_, msg := domainProblem(err)
		return ctx, mcpResult(apiErrorBody{Error: msg, Hint: errorHints[msg]}, true)
	}
	// The state covers the settings shown and, for a release, its snapshot.
	bound := v.digest[:]
	if v.snapshot != nil {
		bound = append(bound, v.snapshot[:]...)
	}
	t := confirmTarget{Tool: tool, Token: c.token, Arguments: arguments, Release: sha256.Sum256(bound)}
	now := time.Now()
	answer, answered := req.Params.InputResponses[confirmInputID]
	if answered && a.confirmStateValid(identity, t, req.Params.RequestState, now) {
		r, _ := answer.(*mcp.ElicitResult)
		if r == nil || r.Action != "accept" || r.Content["confirm"] != true {
			return ctx, mcpFailure("cancelled: the user did not confirm")
		}
		return context.WithValue(ctx, domainApprovalKey{}, &domainApproval{settings: v.digest, release: v.snapshot}), nil
	}
	message, checkbox := a.domainPrompt(c, v)
	return ctx, confirmForm(message, checkbox, a.confirmState(identity, t, now))
}

func (a *apiServer) domainPrompt(c domainChange, v domainTarget) (message, checkbox string) {
	root := a.s.domainRoot()
	if c.favicon {
		current := "Now no icon is set."
		if icon := v.settings.Favicon; icon != nil {
			current = fmt.Sprintf("Now an icon of %d bytes is set.", len(icon))
		}
		if c.png == nil {
			return fmt.Sprintf("Remove the icon at %sfavicon.ico? Releases that name no icon of their own, of every account, then show the browser's default. %s",
				root, current), "Yes, change the icon"
		}
		return fmt.Sprintf("Serve this PNG (%d by %d pixels, %d bytes, SHA-256 %x) at %sfavicon.ico? It applies to every release on the domain that names no icon of its own, including releases of other accounts. %s",
			c.width, c.height, len(c.png), sha256.Sum256(c.png), root, current), "Yes, change the icon"
	}
	current := "Now " + root + " answers Not Found."
	switch {
	case v.now.Status == "active" && v.now.Kind == "url":
		current = "Now " + root + " redirects to " + v.now.URL + "."
	case v.now.Status == "active":
		current = "Now " + root + " redirects to the release at " + v.now.URL + "."
	case v.now.Status == "unavailable":
		current = "Now " + root + " answers Not Found, as the front page set before is unavailable."
	}
	checkbox = "Yes, change the front page"
	switch {
	case c.url != "":
		return fmt.Sprintf("Redirect everyone who opens %s to %s? %s", root, c.url, current), checkbox
	case c.token == "":
		return fmt.Sprintf("Turn off the front page, so that %s answers Not Found? %s", root, current), checkbox
	}
	name := "this release"
	if label := confirmLabel(v.release.Label); label != "" {
		name = fmt.Sprintf("the release %q", label)
	}
	message = fmt.Sprintf("Redirect everyone who opens %s to %s at %s? Anyone who opens the domain learns this release link. "+
		"Other keys of account owner can still change, protect, expire or delete that release. %s", root, name, v.release.URL, current)
	if note := frontNotice(v.release, v.protected); note != "" {
		message += " " + note
	}
	return message, checkbox
}
