package accounts

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMaskIP(t *testing.T) {
	for in, want := range map[string]string{
		"185.62.40.17":          "185.62.40.xx",
		" 10.0.0.1 ":            "10.0.0.xx",
		"2001:db8:1234:5678::1": "2001:db8:1234::xx",
		"::ffff:192.0.2.9":      "192.0.2.xx",
		"":                      "",
		"not an ip":             "",
	} {
		if got := maskIP(in); got != want {
			t.Errorf("maskIP(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestActorOf(t *testing.T) {
	s, _, _ := newTestService(t)
	id, hdr := staffUser(t, s, "admin@example.com", StaffAdmin)
	srv := httptest.NewServer(s.RequireSession(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(ActorOf(r))
	})))
	t.Cleanup(srv.Close)
	req, _ := http.NewRequest("GET", srv.URL, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var a Actor
	if err := json.NewDecoder(resp.Body).Decode(&a); err != nil {
		t.Fatal(err)
	}
	if a != (Actor{ID: id, Email: "admin@example.com", Role: StaffAdmin, IP: "185.62.40.xx"}) {
		t.Fatalf("actor %+v", a)
	}
}
