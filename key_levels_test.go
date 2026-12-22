package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func adminKey(t *testing.T, store *tokenStore, label string, days int) (tokenSummary, string) {
	t.Helper()
	summary, raw, err := store.CreateLevel(label, defaultAccount, days, levelAdmin)
	if err != nil {
		t.Fatal(err)
	}
	return summary, raw
}

func keyHash(raw string) string {
	digest := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(digest[:])
}

func wantLevel(t *testing.T, store *tokenStore, raw, want string) {
	t.Helper()
	identity, err := store.Authenticate(raw, time.Now())
	if err != nil || identity.Level != want {
		t.Fatalf("want level %q: %+v %v", want, identity, err)
	}
}

func adminFile(t *testing.T, store *tokenStore) []string {
	t.Helper()
	var file adminKeys
	if err := readPrivateJSON(store.adminPath(), 1<<20, &file); err != nil {
		t.Fatal(err)
	}
	return file.Hashes
}

func TestKeyLevelDefaultsAndRefusals(t *testing.T) {
	store := securityTokens(t)
	for account, level := range map[string]string{defaultAccount: "", "other": "root", "maria": levelAdmin} {
		if _, _, err := store.CreateLevel("refused", account, 0, level); err == nil {
			t.Fatalf("accepted level %q in account %q", level, account)
		}
	}
	for _, path := range []string{store.path, store.adminPath()} {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Fatal("refused creation wrote", path)
		}
	}
	summary, raw, err := store.Create("plain", defaultAccount, 0)
	if err != nil || summary.Level != levelUser {
		t.Fatalf("default: %+v %v", summary, err)
	}
	// A registry without the file, as older versions leave it: all users.
	wantLevel(t, store, raw, levelUser)
	list, err := store.List()
	if err != nil || list[0].Level != levelUser {
		t.Fatalf("list: %+v %v", list, err)
	}
	if _, err = os.Lstat(store.adminPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("a user key created the admin key file")
	}
	admin, adminRaw := adminKey(t, store, "boss", 0)
	if admin.Level != levelAdmin {
		t.Fatalf("summary: %+v", admin)
	}
	wantLevel(t, store, adminRaw, levelAdmin)
	wantLevel(t, store, raw, levelUser)
	assertSecurityMode(t, store.adminPath(), 0600)
	identity, _ := store.Authenticate(adminRaw, time.Now())
	encoded, _ := json.Marshal(identity)
	if !bytes.Contains(encoded, []byte(`"level":"admin"`)) {
		t.Fatalf("identity JSON: %s", encoded)
	}
}

// The registry must stay readable by 0.12.0, which refuses unknown fields. These
// are its record types, copied so that a change to tokenRecord fails here.
func TestKeyLevelKeepsRegistrySchema(t *testing.T) {
	type record struct {
		Label     string     `json:"label"`
		Account   string     `json:"account,omitempty"`
		Hash      string     `json:"hash"`
		CreatedAt time.Time  `json:"created_at"`
		ExpiresAt *time.Time `json:"expires_at,omitempty"`
		RevokedAt *time.Time `json:"revoked_at,omitempty"`
	}
	type registry struct {
		Version int      `json:"version"`
		Tokens  []record `json:"tokens"`
	}
	store := securityTokens(t)
	adminKey(t, store, "boss", 1)
	if err := store.Revoke("boss"); err != nil {
		t.Fatal(err)
	}
	var old registry
	if err := readPrivateJSON(store.path, 4<<20, &old); err != nil || len(old.Tokens) != 1 {
		t.Fatalf("0.12.0 cannot read the registry: %v", err)
	}
}

func TestKeyLevelDamagedAdminFile(t *testing.T) {
	hash := strings.Repeat("a", 64)
	many := make([]string, 10001)
	for i := range many {
		many[i] = fmt.Sprintf("%064x", i)
	}
	tooMany, _ := json.Marshal(adminKeys{Version: 1, Hashes: many})
	damage := map[string]string{
		"empty": "", "null": "null", "no-hashes": `{"version":1}`, "null-hashes": `{"version":1,"hashes":null}`,
		"null-hash": `{"version":1,"hashes":[null]}`, "number": `{"version":1,"hashes":[1]}`,
		"version": `{"version":2,"hashes":[]}`, "unknown": `{"version":1,"hashes":[],"secret-marker":1}`,
		"duplicate": `{"version":1,"hashes":["` + hash + `","` + hash + `"]}`,
		"uppercase": `{"version":1,"hashes":["` + strings.ToUpper(hash) + `"]}`,
		"short":     `{"version":1,"hashes":["abcd"]}`, "too-many": string(tooMany),
		"oversized":   `{"version":1,"hashes":[]}` + strings.Repeat(" ", 1<<20),
		"permissions": "", "symlink": "",
	}
	for name, body := range damage {
		t.Run(name, func(t *testing.T) {
			store := securityTokens(t)
			_, raw := adminKey(t, store, "boss", 0)
			valid, err := os.ReadFile(store.adminPath())
			if err != nil {
				t.Fatal(err)
			}
			switch name {
			case "permissions":
				err = os.Chmod(store.adminPath(), 0644)
			case "symlink":
				outside := put(t, t.TempDir(), "outside.json", valid)
				if err = os.Remove(store.adminPath()); err == nil {
					err = os.Symlink(outside, store.adminPath())
				}
			default:
				err = os.WriteFile(store.adminPath(), []byte(body), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(store.adminPath())
			wantLevel(t, store, raw, levelUser)
			_, listErr := store.List()
			_, _, createErr := store.CreateLevel("second", defaultAccount, 0, levelAdmin)
			for _, err := range []error{listErr, createErr} {
				if !errors.Is(err, errAdminKeys) || strings.Contains(err.Error(), store.path) || strings.Contains(err.Error(), "secret-marker") {
					t.Fatal("damaged file:", err)
				}
			}
			if after, _ := os.ReadFile(store.adminPath()); !bytes.Equal(before, after) {
				t.Fatal("damaged file overwritten")
			}
			if _, _, err = store.Create("user", defaultAccount, 0); err != nil {
				t.Fatal(err)
			}
			if err = store.Revoke("boss"); err != nil {
				t.Fatal(err)
			}
			if _, err = store.Authenticate(raw, time.Now()); !errors.Is(err, errInvalidCredential) {
				t.Fatal("revoked key authenticated")
			}
		})
	}
}

func TestKeyLevelOrphanAndForeignHashes(t *testing.T) {
	store := securityTokens(t)
	_, teammate, err := store.Create("maria", "maria", 0)
	if err != nil {
		t.Fatal(err)
	}
	orphan := strings.Repeat("b", 64)
	if err = writePrivateJSON(store.adminPath(), adminKeys{Version: 1, Hashes: []string{orphan, keyHash(teammate)}}); err != nil {
		t.Fatal(err)
	}
	wantLevel(t, store, teammate, levelUser)
	list, err := store.List()
	if err != nil || list[0].Level != levelUser {
		t.Fatalf("listed hash outside owner: %+v %v", list, err)
	}
	_, raw := adminKey(t, store, "boss", 0)
	if got := adminFile(t, store); !slices.Equal(got, []string{keyHash(teammate), keyHash(raw)}) {
		t.Fatal("orphan not pruned:", got)
	}
}

func TestKeyLevelInterruptedCreation(t *testing.T) {
	store := securityTokens(t)
	_, first := adminKey(t, store, "first", 0)
	before, err := os.ReadFile(store.path)
	if err != nil {
		t.Fatal(err)
	}
	stop := errors.New("stopped")
	store.afterAdminWrite = func() error { return stop }
	if _, _, err = store.CreateLevel("lost", defaultAccount, 0, levelAdmin); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	after, err := os.ReadFile(store.path)
	if err != nil || !bytes.Equal(before, after) || len(adminFile(t, store)) != 2 {
		t.Fatalf("admin key file was not written first: %v", err)
	}
	wantLevel(t, store, first, levelAdmin)
	store.afterAdminWrite = nil
	_, second := adminKey(t, store, "lost", 0)
	if got := adminFile(t, store); !slices.Equal(got, []string{keyHash(first), keyHash(second)}) {
		t.Fatal("orphan kept:", got)
	}
}

func TestKeyLevelFullRegistryLeavesAdminFile(t *testing.T) {
	store := securityTokens(t)
	_, raw := adminKey(t, store, "boss", 0)
	reg, err := store.read()
	if err != nil {
		t.Fatal(err)
	}
	long := func(i int) string { return fmt.Sprintf("%06d", i) + strings.Repeat("界", 194) }
	record := func(i int) tokenRecord {
		return tokenRecord{Label: long(i), Hash: fmt.Sprintf("%064x", i), CreatedAt: reg.Tokens[0].CreatedAt}
	}
	one, _ := json.Marshal(record(0))
	// Stop one long record short of the limit, counting the revocation reserve.
	used, _ := json.Marshal(reg)
	count := (4<<20 - len(used) - 1 - 64) / (len(one) + 1 + 64)
	for i := range count {
		reg.Tokens = append(reg.Tokens, record(i))
	}
	if err = store.write(reg, true); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(store.adminPath())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = store.CreateLevel(long(count), defaultAccount, 0, levelAdmin); err == nil || err.Error() != "token registry is full" {
		t.Fatal("full registry:", err)
	}
	if after, _ := os.ReadFile(store.adminPath()); !bytes.Equal(before, after) {
		t.Fatal("full registry changed the admin key file")
	}
	wantLevel(t, store, raw, levelAdmin)
}

func TestKeyLevelRevokedAndExpiredAdmin(t *testing.T) {
	store := securityTokens(t)
	_, revoked := adminKey(t, store, "revoked", 0)
	summary, expiring := adminKey(t, store, "expiring", 1)
	if err := store.Revoke("revoked"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Authenticate(revoked, time.Now()); !errors.Is(err, errInvalidCredential) {
		t.Fatal("revoked admin authenticated")
	}
	if _, err := store.Authenticate(expiring, *summary.ExpiresAt); !errors.Is(err, errInvalidCredential) {
		t.Fatal("expired admin authenticated")
	}
}

func TestKeyLevelConcurrentCreation(t *testing.T) {
	store := securityTokens(t)
	const count = 20
	raws := make([]string, count)
	errs := make([]error, count)
	var wg sync.WaitGroup
	for i := range count {
		wg.Add(1)
		go func() {
			defer wg.Done()
			level := []string{levelUser, levelAdmin}[i%2]
			other, err := newTokenStore(store.path)
			if err == nil {
				_, raws[i], err = other.CreateLevel(fmt.Sprintf("agent-%02d", i), defaultAccount, 0, level)
			}
			errs[i] = err
		}()
	}
	wg.Wait()
	for i := range count {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		wantLevel(t, store, raws[i], []string{levelUser, levelAdmin}[i%2])
	}
	if got := adminFile(t, store); len(got) != count/2 {
		t.Fatal("lost an admin hash:", len(got))
	}
}
