package accounts

import (
	"net/http"
	"strings"
)

// ClientInfo is where a request comes from: nginx's X-Real-IP (clientIP) and the browser's user agent.
type ClientInfo struct {
	IP        string
	UserAgent string
}

func clientInfo(r *http.Request) ClientInfo {
	return ClientInfo{IP: clientIP(r), UserAgent: clip(strings.TrimSpace(r.UserAgent()), 512)}
}

// browserTokens are tried in order: Edge and Opera also say Chrome, Chrome also says Safari.
var browserTokens = []struct{ token, name string }{
	{"EdgA/", "Edge"}, {"EdgiOS/", "Edge"}, {"Edg/", "Edge"}, {"OPR/", "Opera"}, {"FxiOS/", "Firefox"}, {"Firefox/", "Firefox"},
	{"CriOS/", "Chrome"}, {"Chrome/", "Chrome"},
}

// deviceOf labels a user agent for the Sessions list ("Chrome 143 · Windows", "Safari · iPhone") and says whether it is
// a desktop, phone or tablet. A user agent cannot tell Windows 10 from 11, and Safari's own version is not shown.
func deviceOf(ua string) (label, kind string) {
	browser := ""
	for _, b := range browserTokens {
		if i := strings.Index(ua, b.token); i >= 0 {
			browser = b.name
			if v := leadingDigits(ua[i+len(b.token):]); v != "" {
				browser += " " + v
			}
			break
		}
	}
	if browser == "" && strings.Contains(ua, "Safari/") {
		browser = "Safari"
	}
	os := ""
	kind = "desktop"
	switch {
	case strings.Contains(ua, "iPhone"):
		os, kind = "iPhone", "phone"
	case strings.Contains(ua, "iPad"):
		os, kind = "iPad", "tablet"
	case strings.Contains(ua, "Android"):
		os, kind = "Android", "tablet"
		if strings.Contains(ua, "Mobile") {
			kind = "phone"
		}
	case strings.Contains(ua, "Windows"):
		os = "Windows"
	case strings.Contains(ua, "CrOS"):
		os = "ChromeOS"
	case strings.Contains(ua, "Mac OS X"):
		os = "macOS"
	case strings.Contains(ua, "Linux"):
		os = "Linux"
	}
	var parts []string
	for _, p := range []string{browser, os} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return "Unknown device", kind
	}
	return strings.Join(parts, " · "), kind
}

func leadingDigits(s string) string {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return s[:i]
}
