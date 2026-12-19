package accounts

import (
	"testing"
	"time"
)

func TestDeviceOf(t *testing.T) {
	for _, c := range []struct{ ua, label, kind string }{
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/143.0.0.0 Safari/537.36", "Chrome 143 · Windows", "desktop"},
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/143.0.0.0 Safari/537.36 Edg/143.0.3650.66", "Edge 143 · Windows", "desktop"},
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 18_2 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.2 Mobile/15E148 Safari/604.1", "Safari · iPhone", "phone"},
		{"Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/143.0.0.0 Mobile Safari/537.36", "Chrome 143 · Android", "phone"},
		{"Mozilla/5.0 (Linux; Android 14; SM-X710) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/143.0.0.0 Safari/537.36", "Chrome 143 · Android", "tablet"},
		{"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/143.0.0.0 Safari/537.36", "Chrome 143 · macOS", "desktop"},
		{"Mozilla/5.0 (X11; Linux x86_64; rv:146.0) Gecko/20100101 Firefox/146.0", "Firefox 146 · Linux", "desktop"},
		{"curl/8.5.0", "Unknown device", "desktop"},
		{"", "Unknown device", "desktop"},
	} {
		if label, kind := deviceOf(c.ua); label != c.label || kind != c.kind {
			t.Errorf("%q: %q %q, want %q %q", c.ua, label, kind, c.label, c.kind)
		}
	}
}

const chromeUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/143.0.0.0 Safari/537.36"

func TestSessions_StoreDeviceAndMaskedIP(t *testing.T) {
	s, clk, _ := newTestService(t)
	a := newAPI(t, s)
	p, _ := mustUser(t, s, "u@example.com", RoleUser)
	c := newClient()
	if code, b := a.call(c, "POST", "/api/auth/login", map[string]string{"email": "u@example.com", "password": testPassword},
		map[string]string{"X-Real-IP": "89.24.113.7", "User-Agent": chromeUA}); code != 200 {
		t.Fatalf("login: %d %s", code, b)
	}
	var ua, ip string
	read := func() {
		t.Helper()
		if err := s.db.QueryRow(`SELECT user_agent, ip FROM sessions WHERE user_id = ? ORDER BY id DESC LIMIT 1`, p.UserID).Scan(&ua, &ip); err != nil {
			t.Fatal(err)
		}
	}
	if read(); ua != chromeUA || ip != "89.24.113.xx" {
		t.Fatalf("at log in: %q %q", ua, ip)
	}
	a.call(c, "GET", "/api/auth/me", nil, map[string]string{"X-Real-IP": "31.30.5.9"})
	if read(); ip != "89.24.113.xx" {
		t.Fatalf("written before a minute passed: %q", ip)
	}
	clk.advance(2 * time.Minute)
	a.call(c, "GET", "/api/auth/me", nil, map[string]string{"X-Real-IP": "31.30.5.9"})
	if read(); ip != "31.30.5.xx" {
		t.Fatalf("the IP did not follow the device: %q", ip)
	}
	d, err := s.Customer(p.UserID)
	if err != nil || len(d.Sessions) != 2 || d.Sessions[0].Device != "Chrome 143 · Windows" || d.Sessions[0].IP != "31.30.5.xx" ||
		d.Sessions[0].DeviceKind != "desktop" {
		t.Fatalf("admin sessions: %+v %v", d.Sessions, err)
	}
}
