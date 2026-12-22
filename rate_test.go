package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRateIP(t *testing.T) {
	for header, want := range map[string]string{
		"2001:db8:1:2::1":                    "2001:db8:1:2::/64",
		"2001:db8:1:2:ffff:ffff:ffff:ffff":   "2001:db8:1:2::/64",
		"2001:db8:1:3::1":                    "2001:db8:1:3::/64",
		"2001:DB8:1:2:0:0:0:1":               "2001:db8:1:2::/64",
		"fe80::1%eth0":                       "fe80::/64",
		"fe80::2%another-zone":               "fe80::/64",
		"::1":                                "::/64",
		"192.0.2.1":                          "192.0.2.1",
		"::ffff:192.0.2.1":                   "192.0.2.1",
		"::ffff:192.0.2.1%eth0":              "192.0.2.1",
		"":                                   "unknown",
		"not an address":                     "unknown",
		"192.0.2.1:80":                       "unknown",
		"[2001:db8::1]":                      "unknown",
		"2001:db8::/64":                      "unknown",
		"fe80::1%" + strings.Repeat("z", 99): "fe80::/64",
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("X-Fserver-Client-IP", header)
		if got := rateIP(r); got != want {
			t.Errorf("rateIP(%q) = %q, want %q", header, got, want)
		}
	}
}

// Each of the three per-client limits is shared by one IPv6 /64 and by nothing
// wider; IPv4 stays per address (issue #98).
func TestRateLimitsCountIPv6ByNetwork(t *testing.T) {
	f := testAPI(t)
	protected := publishAPI(t, f, `{"password":"privatePassword"}`, tarFixture{"b.txt", 0, "private", nil})
	limits := map[string]func(ip string) int{
		"failed keys": func(ip string) int {
			r := httptest.NewRequest("POST", "/mcp", nil)
			r.Header.Set("Authorization", "Bearer wrong")
			r.Header.Set("X-Fserver-Client-IP", ip)
			w := httptest.NewRecorder()
			f.a.ServeHTTP(w, r)
			return w.Code
		},
		"failed tickets": func(ip string) int {
			return f.put(strings.NewReader("x"), putOpts{auth: []string{"Bearer upl_wrong"}, length: 1, clientIP: ip}).Code
		},
		"visitor passwords": func(ip string) int {
			r := httptest.NewRequest("GET", "/_internal/authorize", nil)
			r.Header.Set("X-Forwarded-Uri", "/"+protected.Token+"/b.txt")
			r.Header.Set("X-Fserver-Client-IP", ip)
			r.SetBasicAuth("viewer", "wrong-password")
			w := httptest.NewRecorder()
			f.a.ServeHTTP(w, r)
			return w.Code
		},
	}
	// Ten distinct addresses of one network, then another of the same network,
	// then addresses that must not share the count.
	for name, attempt := range limits {
		for _, group := range []struct {
			spend       []string
			same, other []string
		}{
			{[]string{"2001:db8:1:2::%d"}, []string{"2001:db8:1:2:ffff::1"}, []string{"2001:db8:1:3::1"}},
			{[]string{"192.0.2.7"}, []string{"::ffff:192.0.2.7"}, []string{"192.0.2.8"}},
			{[]string{"garbage"}, []string{"other garbage"}, []string{"192.0.2.9"}},
		} {
			// The auth and ticket limits share one count: start each afresh.
			clear(f.a.rates)
			for i := range 10 {
				ip := strings.Replace(group.spend[0], "%d", string(rune('0'+i)), 1)
				if code := attempt(ip); code != http.StatusUnauthorized {
					t.Fatalf("%s: attempt %d from %q: %d", name, i, ip, code)
				}
			}
			for _, ip := range group.same {
				if code := attempt(ip); code != http.StatusTooManyRequests {
					t.Errorf("%s: %q does not share the limit: %d", name, ip, code)
				}
			}
			for _, ip := range group.other {
				if code := attempt(ip); code != http.StatusUnauthorized {
					t.Errorf("%s: %q shares the limit: %d", name, ip, code)
				}
			}
		}
	}
}
