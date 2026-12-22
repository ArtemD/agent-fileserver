package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
)

// Identity is deliberately distinct from both the bearer and its stored digest.
// ID is internal: never accidentally serialize the token lookup material.
type agentIdentity struct {
	ID    string `json:"-"`
	Label string `json:"label"`
	// Account owns the releases this key publishes; keys of one account
	// share them and never see another account's releases.
	Account string `json:"account"`
	// Level is levelAdmin only for a key in the default account that is
	// listed in the admin key file, else levelUser.
	Level string `json:"level"`
}
type tokenSummary struct {
	Label     string     `json:"label"`
	Account   string     `json:"account"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
	Status    string     `json:"status"`
	Level     string     `json:"level"`
}
type tokenRecord struct {
	Label string `json:"label"`
	// Account is empty for the default account (keys from before accounts
	// existed), so a single-account registry stays readable by older versions.
	Account   string     `json:"account,omitempty"`
	Hash      string     `json:"hash"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}
type tokenRegistry struct {
	Version int           `json:"version"`
	Tokens  []tokenRecord `json:"tokens"`
}
type tokenStore struct {
	path string
	// afterAdminWrite lets a test stop a creation between its two writes.
	afterAdminWrite func() error
}

// adminKeys is kept beside the registry rather than in tokenRecord: older
// versions parse the registry strictly, so a new field there would make them
// refuse every key after a rollback.
type adminKeys struct {
	Version int      `json:"version"`
	Hashes  []string `json:"hashes"`
}

const (
	levelUser  = "user"
	levelAdmin = "admin"
)

var errInvalidCredential = errors.New("invalid credential")

// The cause is left out so that neither a path nor file content is echoed.
var errAdminKeys = errors.New("invalid admin key file (admin-keys.json beside the token registry); restore it or move it aside")

// Construction is read-only, including when the registry does not yet exist.
// The API's mount of this path is intentionally read-only.
func newTokenStore(path string) (*tokenStore, error) {
	if path == "" {
		return nil, fmt.Errorf("token registry path is required")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err = noSymlinkAncestors(abs, true); err != nil {
		return nil, err
	}
	t := &tokenStore{path: abs}
	if _, err = t.read(); err != nil {
		return nil, err
	}
	return t, nil
}

// defaultAccount owns every key and release from before accounts existed.
const defaultAccount = "owner"

// validAccount accepts 1 to 64 lowercase letters, digits, '.', '_' and '-',
// starting with a letter or digit.
func validAccount(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for i, r := range name {
		alnum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if !alnum && (i == 0 || (r != '.' && r != '_' && r != '-')) {
			return false
		}
	}
	return true
}

// accountOf maps a stored account field to its account: empty is the default.
func accountOf(stored string) string {
	if stored == "" {
		return defaultAccount
	}
	return stored
}

// storedAccount is the inverse of accountOf, so default-account records keep
// their pre-account form.
func storedAccount(account string) string {
	if account == defaultAccount {
		return ""
	}
	return account
}

// validLevel refuses an admin key outside the default account, which would be
// listed but never treated as admin.
func validLevel(account, level string) error {
	if level != levelUser && level != levelAdmin {
		return fmt.Errorf("invalid level: use user or admin")
	}
	if level == levelAdmin && account != defaultAccount {
		return fmt.Errorf("invalid level: an admin key must be in account owner")
	}
	return nil
}

func validLabel(label string) bool {
	if label == "" || !utf8.ValidString(label) || utf8.RuneCountInString(label) > 200 {
		return false
	}
	for _, r := range label {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// Check exact schema keys before Go's decoder, which otherwise accepts
// case-insensitive aliases (including Unicode folds) of sensitive fields.
// Missing required fields are separately validated by the policy/registry reader.
func strictJSON(data []byte, out any) error {
	if !utf8.Valid(data) {
		return fmt.Errorf("invalid JSON UTF-8")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	var value func(reflect.Type, int) error
	value = func(typ reflect.Type, depth int) error {
		if depth > 64 {
			return fmt.Errorf("JSON nesting exceeds limit")
		}
		tok, err := d.Token()
		if err != nil {
			return err
		}
		if tok == nil {
			if typ.Kind() != reflect.Pointer {
				return fmt.Errorf("unexpected JSON null")
			}
			return nil
		}
		for typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			if typ.Kind() != reflect.Struct {
				return fmt.Errorf("unexpected JSON object")
			}
			fields := map[string]reflect.Type{}
			for i := 0; i < typ.NumField(); i++ {
				f := typ.Field(i)
				key := strings.Split(f.Tag.Get("json"), ",")[0]
				if f.IsExported() && key != "-" {
					if key == "" {
						key = f.Name
					}
					fields[key] = f.Type
				}
			}
			seen := map[string]bool{}
			for d.More() {
				key, err := d.Token()
				if err != nil {
					return err
				}
				k, ok := key.(string)
				field, known := fields[k]
				if !ok || !known || seen[k] {
					return fmt.Errorf("unknown or duplicate JSON field")
				}
				seen[k] = true
				if err = value(field, depth+1); err != nil {
					return err
				}
			}
		case '[':
			if typ.Kind() != reflect.Slice && typ.Kind() != reflect.Array {
				return fmt.Errorf("unexpected JSON array")
			}
			for d.More() {
				if err = value(typ.Elem(), depth+1); err != nil {
					return err
				}
			}
		default:
			return fmt.Errorf("invalid JSON delimiter")
		}
		_, err = d.Token()
		return err
	}
	typ := reflect.TypeOf(out)
	if typ == nil || typ.Kind() != reflect.Pointer {
		return fmt.Errorf("JSON destination must be a pointer")
	}
	if err := value(typ.Elem(), 0); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return fmt.Errorf("trailing JSON data")
	}
	d = json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	return d.Decode(out)
}

func readPrivateJSON(path string, limit int64, out any) error {
	data, err := readPrivateFile(path, limit)
	if err != nil {
		return err
	}
	return strictJSON(data, out)
}

func readPrivateFile(path string, limit int64) ([]byte, error) {
	if err := noSymlinkAncestors(path, false); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || st.Size() > limit {
		return nil, fmt.Errorf("invalid private state file")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("private state exceeds size limit")
	}
	return data, nil
}

func (t *tokenStore) read() (tokenRegistry, error) {
	reg := tokenRegistry{}
	err := readPrivateJSON(t.path, 4<<20, &reg)
	if errors.Is(err, fs.ErrNotExist) {
		return tokenRegistry{Version: 1, Tokens: []tokenRecord{}}, nil
	}
	if err != nil {
		return reg, err
	}
	if reg.Version != 1 || reg.Tokens == nil || len(reg.Tokens) > 10000 {
		return reg, fmt.Errorf("invalid token registry")
	}
	labels, hashes := map[string]bool{}, map[string]bool{}
	for _, r := range reg.Tokens {
		hash, e := hex.DecodeString(r.Hash)
		if !validLabel(r.Label) || labels[r.Label] || (r.Account != "" && (!validAccount(r.Account) || r.Account == defaultAccount)) || e != nil || len(hash) != sha256.Size || r.Hash != strings.ToLower(r.Hash) || hashes[r.Hash] || r.CreatedAt.IsZero() {
			return reg, fmt.Errorf("invalid token registry record")
		}
		if (r.ExpiresAt != nil && !r.ExpiresAt.After(r.CreatedAt)) || (r.RevokedAt != nil && r.RevokedAt.Before(r.CreatedAt)) {
			return reg, fmt.Errorf("invalid token registry timestamps")
		}
		labels[r.Label], hashes[r.Hash] = true, true
	}
	return reg, nil
}

func (t *tokenStore) adminPath() string {
	return filepath.Join(filepath.Dir(t.path), "admin-keys.json")
}

// readAdmins returns the listed admin key hashes; no file means no admins.
// It never writes: the API mounts this directory read-only.
func (t *tokenStore) readAdmins() (map[string]bool, error) {
	var file adminKeys
	err := readPrivateJSON(t.adminPath(), 1<<20, &file)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]bool{}, nil
	}
	if err != nil || file.Version != 1 || file.Hashes == nil || len(file.Hashes) > 10000 {
		return nil, errAdminKeys
	}
	admins := make(map[string]bool, len(file.Hashes))
	for _, h := range file.Hashes {
		hash, e := hex.DecodeString(h)
		if e != nil || len(hash) != sha256.Size || h != strings.ToLower(h) || admins[h] {
			return nil, errAdminKeys
		}
		admins[h] = true
	}
	return admins, nil
}

// levelOf ignores a listed hash whose record is outside the default account.
func levelOf(r tokenRecord, admins map[string]bool) string {
	if accountOf(r.Account) == defaultAccount && admins[r.Hash] {
		return levelAdmin
	}
	return levelUser
}

func (t *tokenStore) Authenticate(raw string, now time.Time) (agentIdentity, error) {
	reg, err := t.read()
	if err != nil {
		return agentIdentity{}, errInvalidCredential
	}
	digest := sha256.Sum256([]byte(raw))
	var identity agentIdentity
	var record tokenRecord
	found := false
	for _, r := range reg.Tokens {
		stored, _ := hex.DecodeString(r.Hash)
		match := subtle.ConstantTimeCompare(stored, digest[:])
		if match == 1 && r.RevokedAt == nil && (r.ExpiresAt == nil || now.Before(*r.ExpiresAt)) {
			identity = agentIdentity{ID: identityID(stored), Label: r.Label, Account: accountOf(r.Account)}
			record, found = r, true
		}
	}
	if !found {
		return agentIdentity{}, errInvalidCredential
	}
	// A damaged admin key file takes away admin rights only, never the key.
	admins, _ := t.readAdmins()
	identity.Level = levelOf(record, admins)
	return identity, nil
}

func identityID(storedHash []byte) string {
	id := sha256.Sum256(append([]byte("fserver-agent-identity:"), storedHash...))
	return hex.EncodeToString(id[:])
}

// Active reports whether the key behind an identity is still usable, so
// credentials it minted (upload tickets) stop working when it is revoked or expires.
func (t *tokenStore) Active(id string, now time.Time) bool {
	reg, err := t.read()
	if err != nil {
		return false
	}
	active := false
	for _, r := range reg.Tokens {
		stored, _ := hex.DecodeString(r.Hash)
		if subtle.ConstantTimeCompare([]byte(identityID(stored)), []byte(id)) == 1 &&
			r.RevokedAt == nil && (r.ExpiresAt == nil || now.Before(*r.ExpiresAt)) {
			active = true
		}
	}
	return active
}
func summarizeToken(r tokenRecord, level string, now time.Time) tokenSummary {
	status := "active"
	if r.RevokedAt != nil {
		status = "revoked"
	} else if r.ExpiresAt != nil && !now.Before(*r.ExpiresAt) {
		status = "expired"
	}
	return tokenSummary{Label: r.Label, Account: accountOf(r.Account), CreatedAt: r.CreatedAt, ExpiresAt: r.ExpiresAt, RevokedAt: r.RevokedAt, Status: status, Level: level}
}
func (t *tokenStore) List() ([]tokenSummary, error) {
	reg, err := t.read()
	if err != nil {
		return nil, err
	}
	// The owner must learn of a damaged file here rather than see every key
	// listed as a user key.
	admins, err := t.readAdmins()
	if err != nil {
		return nil, err
	}
	out := make([]tokenSummary, 0, len(reg.Tokens))
	now := time.Now().UTC()
	for _, r := range reg.Tokens {
		out = append(out, summarizeToken(r, levelOf(r, admins), now))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Label < out[j].Label })
	return out, nil
}
func (t *tokenStore) writerLock() (func(), error) {
	dir := filepath.Dir(t.path)
	if err := noSymlinkAncestors(dir, true); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() || st.Mode().Perm() != 0700 {
		return nil, fmt.Errorf("token registry directory must be private (0700)")
	}
	f, err := os.OpenFile(t.path+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	st, err = f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0600 {
		f.Close()
		return nil, fmt.Errorf("invalid token registry lock")
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); _ = f.Close() }, nil
}

// Create makes a user key.
func (t *tokenStore) Create(label, account string, days int) (tokenSummary, string, error) {
	return t.CreateLevel(label, account, days, levelUser)
}

// CreateLevel is the only way to make an admin key: no existing key is promoted.
func (t *tokenStore) CreateLevel(label, account string, days int, level string) (tokenSummary, string, error) {
	if !validLabel(label) || days < 0 || days > 365000 {
		return tokenSummary{}, "", fmt.Errorf("invalid token label or lifetime")
	}
	if !validAccount(account) {
		return tokenSummary{}, "", fmt.Errorf("invalid account: use 1 to 64 lowercase letters, digits, '.', '_' or '-', starting with a letter or digit")
	}
	if err := validLevel(account, level); err != nil {
		return tokenSummary{}, "", err
	}
	unlock, err := t.writerLock()
	if err != nil {
		return tokenSummary{}, "", err
	}
	defer unlock()
	reg, err := t.read()
	if err != nil {
		return tokenSummary{}, "", err
	}
	for _, r := range reg.Tokens {
		if r.Label == label {
			return tokenSummary{}, "", fmt.Errorf("token label already exists")
		}
	}
	if len(reg.Tokens) >= 10000 {
		return tokenSummary{}, "", fmt.Errorf("token registry is full")
	}
	raw := make([]byte, 32)
	if _, err = io.ReadFull(rand.Reader, raw); err != nil {
		return tokenSummary{}, "", err
	}
	bearer := base64.RawURLEncoding.EncodeToString(raw)
	hash := sha256.Sum256([]byte(bearer))
	now := time.Now().UTC()
	r := tokenRecord{Label: label, Account: storedAccount(account), Hash: hex.EncodeToString(hash[:]), CreatedAt: now}
	if days > 0 {
		expiry := now.AddDate(0, 0, days)
		r.ExpiresAt = &expiry
	}
	var admins []string
	if level == levelAdmin {
		listed, err := t.readAdmins()
		if err != nil {
			return tokenSummary{}, "", err
		}
		// Drop hashes that match no key, left by interrupted creations.
		for _, existing := range reg.Tokens {
			if listed[existing.Hash] {
				admins = append(admins, existing.Hash)
			}
		}
		admins = append(admins, r.Hash)
	}
	reg.Tokens = append(reg.Tokens, r)
	// Refuse a full registry before the admin key file changes.
	if err = fitsRegistry(reg, true); err != nil {
		return tokenSummary{}, "", err
	}
	// The admin key file goes first: a hash without a key grants nothing,
	// while a key written first could be left without its level.
	if level == levelAdmin {
		if err = writePrivateJSON(t.adminPath(), adminKeys{Version: 1, Hashes: admins}); err != nil {
			return tokenSummary{}, "", err
		}
		if t.afterAdminWrite != nil {
			if err = t.afterAdminWrite(); err != nil {
				return tokenSummary{}, "", err
			}
		}
	}
	if err = t.write(reg, true); err != nil {
		return tokenSummary{}, "", err
	}
	return summarizeToken(r, level, now), bearer, nil
}
func (t *tokenStore) Revoke(label string) error {
	unlock, err := t.writerLock()
	if err != nil {
		return err
	}
	defer unlock()
	reg, err := t.read()
	if err != nil {
		return err
	}
	for i := range reg.Tokens {
		if reg.Tokens[i].Label == label {
			if reg.Tokens[i].RevokedAt != nil {
				return nil
			}
			now := time.Now().UTC()
			reg.Tokens[i].RevokedAt = &now
			return t.write(reg, false)
		}
	}
	return fmt.Errorf("token label not found")
}

func (t *tokenStore) write(reg tokenRegistry, reserveRevocations bool) error {
	if err := fitsRegistry(reg, reserveRevocations); err != nil {
		return err
	}
	return writePrivateJSON(t.path, reg)
}

// Leave space for revocation timestamps when admitting new records, so filling
// the registry cannot make an ordinary later revocation exceed the read bound.
func fitsRegistry(reg tokenRegistry, reserveRevocations bool) error {
	encoded, err := json.Marshal(reg)
	if err != nil {
		return err
	}
	reserved := 0
	if reserveRevocations {
		for _, r := range reg.Tokens {
			if r.RevokedAt == nil {
				reserved += 64
			}
		}
	}
	if len(encoded)+1+reserved > 4<<20 {
		return fmt.Errorf("token registry is full")
	}
	return nil
}

// Private writes are durable-before-rename and atomically replace only one file.
func writePrivateJSON(path string, value any) (err error) {
	if err = noSymlinkAncestors(path, true); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".state-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(value); err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

type accessPolicy struct {
	Protected    bool      `json:"protected"`
	PasswordHash string    `json:"password_hash,omitempty"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func makeAccessPolicy(password string) (accessPolicy, error) {
	p := accessPolicy{UpdatedAt: time.Now().UTC()}
	if password == "" {
		return p, nil
	}
	if !utf8.ValidString(password) || len(password) < 8 || len(password) > 72 {
		return accessPolicy{}, fmt.Errorf("password must be 8–72 UTF-8 bytes without control characters")
	}
	for _, r := range password {
		if unicode.IsControl(r) {
			return accessPolicy{}, fmt.Errorf("password must not contain control characters")
		}
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return accessPolicy{}, err
	}
	p.Protected = true
	p.PasswordHash = string(hash)
	return p, nil
}
func (p accessPolicy) validate() error {
	if p.UpdatedAt.IsZero() {
		return fmt.Errorf("policy timestamp is required")
	}
	if !p.Protected {
		if p.PasswordHash != "" {
			return fmt.Errorf("public policy contains a password hash")
		}
		return nil
	}
	h := p.PasswordHash
	if len(h) != 60 || !(strings.HasPrefix(h, "$2a$") || strings.HasPrefix(h, "$2b$") || strings.HasPrefix(h, "$2y$")) {
		return fmt.Errorf("invalid password hash")
	}
	for _, c := range h[7:] {
		if !(c == '.' || c == '/' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
			return fmt.Errorf("invalid password hash")
		}
	}
	cost, err := bcrypt.Cost([]byte(h))
	if err != nil || cost != bcrypt.DefaultCost {
		return fmt.Errorf("invalid password hash cost")
	}
	return nil
}
func (p accessPolicy) Check(username, password string) bool {
	if p.validate() != nil {
		return false
	}
	if !p.Protected {
		return true
	}
	if username != "viewer" || len(password) > 72 || !utf8.ValidString(password) {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(p.PasswordHash), []byte(password)) == nil
}
func (s *store) policy(token string) (accessPolicy, error) {
	if !validToken(token) {
		return accessPolicy{}, fmt.Errorf("invalid release token")
	}
	st, err := os.Lstat(filepath.Join(s.public, token))
	if err != nil {
		return accessPolicy{}, err
	}
	if !st.IsDir() {
		return accessPolicy{}, fmt.Errorf("release is not active")
	}
	return s.readPolicy(token)
}
func (s *store) readPolicy(token string) (accessPolicy, error) {
	data, err := s.policyBytes(token)
	if err != nil {
		return accessPolicy{}, err
	}
	return decodeAccessPolicy(data)
}

func (s *store) policyBytes(token string) ([]byte, error) {
	return readPrivateFile(filepath.Join(s.policies, token+".json"), 4096)
}

func decodeAccessPolicy(data []byte) (accessPolicy, error) {
	var raw struct {
		Protected    *bool      `json:"protected"`
		PasswordHash string     `json:"password_hash,omitempty"`
		UpdatedAt    *time.Time `json:"updated_at"`
	}
	if err := strictJSON(data, &raw); err != nil {
		return accessPolicy{}, err
	}
	if raw.Protected == nil || raw.UpdatedAt == nil {
		return accessPolicy{}, fmt.Errorf("missing policy fields")
	}
	p := accessPolicy{Protected: *raw.Protected, PasswordHash: raw.PasswordHash, UpdatedAt: *raw.UpdatedAt}
	if err := p.validate(); err != nil {
		return accessPolicy{}, err
	}
	return p, nil
}
func (s *store) setPolicy(token string, p accessPolicy) error {
	return s.setPolicyConfirmed(token, p, nil)
}

func (s *store) setPolicyConfirmed(token string, p accessPolicy, confirmation *releaseConfirmation) error {
	if err := p.validate(); err != nil {
		return err
	}
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	m, err := s.activeManifest(token)
	if err != nil {
		return err
	}
	if err = confirmation.check(s, m); err != nil {
		return err
	}
	if m.Comments && !p.Protected {
		return errCommentsPassword
	}
	return writePrivateJSON(filepath.Join(s.policies, token+".json"), p)
}

// Explicit owner-local migration only. Existing policies are never overwritten,
// especially malformed ones; partial migration remains fail-closed on failure.
func (s *store) migratePolicies() error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	entries, err := os.ReadDir(s.public)
	if err != nil {
		return err
	}
	var skipped error
	for _, entry := range entries {
		token := entry.Name()
		if !validToken(token) || !entry.IsDir() {
			continue
		}
		m, err := s.activeManifest(token)
		if err != nil {
			return err
		}
		if _, err = s.readPolicy(token); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		// A public policy would leave comments on without a password. Without
		// one the release stays closed; say so after migrating the others.
		if m.Comments {
			skipped = errCommentsPassword
			continue
		}
		p, _ := makeAccessPolicy("")
		if err = writePrivateJSON(filepath.Join(s.policies, token+".json"), p); err != nil {
			return err
		}
	}
	return skipped
}
func (s *store) publishWithPolicy(source, label string, spa bool, p accessPolicy) (manifest, string, error) {
	return s.publishWithPolicyContext(context.Background(), source, label, spa, p)
}

// Removal is selected-release-only. Historical soft-unpublish trash is untouched.
// A cleanup error is reported after removal from serving, never hidden as success.
func (s *store) deleteRelease(token string) (manifest, error) {
	return s.deleteReleaseConfirmed(token, nil)
}

func (s *store) deleteReleaseConfirmed(token string, confirmation *releaseConfirmation) (manifest, error) {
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
	return m, s.deleteLocked(token)
}

// deleteExpired deletes the release only if, under the lock, it is still
// expired and still to be deleted, so a set_expiry or update that raced the
// sweeper wins.
func (s *store) deleteExpired(token string, now time.Time) (bool, error) {
	unlock, err := s.lock()
	if err != nil {
		return false, err
	}
	defer unlock()
	m, err := s.activeManifest(token)
	if err != nil || !m.sweepable(now) {
		return false, err
	}
	return true, s.deleteLocked(token)
}

func (s *store) deleteLocked(token string) error {
	container, err := os.MkdirTemp(s.staging, "delete-"+token+"-")
	if err != nil {
		return err
	}
	source := filepath.Join(s.public, token)
	target := filepath.Join(container, "release")
	if err = os.Chmod(source, 0755); err != nil {
		_ = os.Remove(container)
		return err
	}
	if err = os.Rename(source, target); err != nil {
		_ = os.Remove(container)
		return errors.Join(err, os.Chmod(source, 0555))
	}
	treeErr := removePrivateTree(container)
	manifestErr := os.Remove(filepath.Join(s.manifests, token+".json"))
	policyErr := os.Remove(filepath.Join(s.policies, token+".json"))
	// Missing policy is already fail-closed and must not prevent deleting a legacy
	// or damaged release. Every other cleanup error remains visible.
	if errors.Is(policyErr, fs.ErrNotExist) {
		policyErr = nil
	}
	return errors.Join(treeErr, manifestErr, policyErr)
}
func removePrivateTree(path string) error {
	if err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.Chmod(p, 0700)
		}
		return nil
	}); err != nil {
		return err
	}
	return os.RemoveAll(path)
}

// Every copy read checks cancellation, including gzip input (which runs in Go).
type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
