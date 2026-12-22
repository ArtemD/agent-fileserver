package main

import (
	"bytes"
	"net/netip"
	"os"
	"testing"
	"time"
)

// countryFixture is the synthetic database of tests/geoip_fixture.py, built
// 2026-03-01: 203.0.113.0/24 FI, 2001:db8::/32 EE, 198.51.100.0/24 ZZ.
func countryFixture(t testing.TB) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/country.mmdb")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestCountryDatabase(t *testing.T) {
	db, err := parseCountryDB(countryFixture(t))
	if err != nil || !db.built.Equal(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatal(db, err)
	}
	for ip, want := range map[string]string{
		"203.0.113.9": "FI", "::ffff:203.0.113.9": "FI", "2001:db8::1": "EE", "2001:db8::1%eth0": "EE",
		"198.51.100.1": "", "192.0.2.1": "", "2001:db9::1": "", "10.0.0.1": "", "::1": "",
	} {
		if got := db.country(netip.MustParseAddr(ip)); got != want {
			t.Errorf("%s = %q, want %q", ip, got, want)
		}
	}
	if got := db.country(netip.Addr{}); got != "" {
		t.Errorf("no address = %q", got)
	}
}

func TestCountryDatabaseRefusesDamage(t *testing.T) {
	good := countryFixture(t)
	for name, data := range map[string][]byte{
		"empty":      nil,
		"text":       []byte("<html>not found</html>"),
		"truncated":  good[:len(good)-1],
		"half":       good[len(good)/2:],
		"other type": bytes.Replace(good, []byte("DBIP-Country-Lite"), []byte("DBIP-Country-Life"), 1),
		"too large":  append(make([]byte, countryDBMaxBytes), good...),
	} {
		if db, err := parseCountryDB(bytes.Clone(data)); err != errCountryDB || db != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Stored records may hold ZZ from Cloudflare's header; see visitRecord.valid.
func TestCountryCodeStillAcceptsStoredZZ(t *testing.T) {
	if !countryCode("ZZ") {
		t.Fatal("records with ZZ would be deleted as damaged")
	}
}
