package accounts

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
)

func proxyRow(uid int64, name string) BotProxyRow {
	return BotProxyRow{UserID: uid, Name: name, Type: "http", Host: "10.8.0.2", Port: 3128, UpdatedAt: 100}
}

// sealAs is a fake sealer: the secret names the row id it was sealed for.
func sealAs(keyID string) func(id int64) ([]byte, string, error) {
	return func(id int64) ([]byte, string, error) { return []byte(fmt.Sprintf("sealed-for-%d", id)), keyID, nil }
}

func TestBotProxies_MigrationConstraints(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "u@example.com", RoleUser)
	for name, q := range map[string]string{
		"bad type": `INSERT INTO bot_proxies (user_id, name, type, host, port, updated_at) VALUES (?, 'a', 'socks4', 'h', 1, 1)`,
		"port 0":   `INSERT INTO bot_proxies (user_id, name, type, host, port, updated_at) VALUES (?, 'b', 'http', 'h', 0, 1)`,
		"port big": `INSERT INTO bot_proxies (user_id, name, type, host, port, updated_at) VALUES (?, 'c', 'http', 'h', 65536, 1)`,
	} {
		if _, err := s.db.Exec(q, p.UserID); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'bot_window_proxies_proxy'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("index: %d %v", n, err)
	}
}

func TestBotProxies_CreateListUpdate(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "u@example.com", RoleUser)
	o, _ := mustUser(t, s, "o@example.com", RoleUser)
	r := proxyRow(p.UserID, "office")
	r.UserTag = "ja…ak"
	office, err := s.CreateBotProxy(r, sealAs("k1"))
	if err != nil {
		t.Fatal(err)
	}
	if office.ID == 0 || string(office.Secret) != fmt.Sprintf("sealed-for-%d", office.ID) || office.KeyID != "k1" || office.UserTag != "ja…ak" ||
		office.CheckOK != nil || office.Name != "office" || office.Port != 3128 {
		t.Fatalf("created: %+v", office)
	}
	home, err := s.CreateBotProxy(proxyRow(p.UserID, "home"), nil) // no login
	if err != nil || home.Secret != nil || home.KeyID != "" || home.UserTag != "" {
		t.Fatalf("no login: %+v %v", home, err)
	}
	if _, err := s.CreateBotProxy(proxyRow(p.UserID, "home"), nil); !errors.Is(err, ErrProxyNameTaken) {
		t.Fatalf("duplicate name: %v", err)
	}
	if _, err := s.CreateBotProxy(proxyRow(o.UserID, "home"), nil); err != nil {
		t.Fatalf("another user's same name: %v", err)
	}
	list, err := s.ListBotProxies(p.UserID)
	if err != nil || len(list) != 2 || list[0].Name != "home" || list[1].Name != "office" {
		t.Fatalf("list: %+v %v", list, err)
	}
	if _, found, _ := s.BotProxy(o.UserID, office.ID); found {
		t.Fatal("another user's proxy found")
	}

	// A check result and a reveal, then an update: both reset, the new fields stored.
	ok := true
	if _, err := s.SetBotProxyCheck(office.ID, ProxyCheck{OK: true, Ms: 18, IP: "203.0.113.7", At: 500}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.RevealBotProxy(office.ID, "2026-12-04", func(BotProxyRow, int) error { return nil }); err != nil {
		t.Fatal(err)
	}
	got, _, _ := s.BotProxy(p.UserID, office.ID)
	if got.CheckOK == nil || *got.CheckOK != ok || got.CheckMs != 18 || got.CheckIP != "203.0.113.7" || got.CheckAt != 500 || got.Reveals != 1 {
		t.Fatalf("before update: %+v", got)
	}
	upd, err := s.UpdateBotProxy(p.UserID, office.ID, func(old BotProxyRow) (BotProxyRow, error) {
		if !bytes.Equal(old.Secret, office.Secret) {
			t.Fatalf("change got %+v", old)
		}
		old.Name, old.Type, old.Host, old.Port, old.UpdatedAt = "office2", "socks5", "proxy.example.com", 1080, 900
		old.Secret, old.KeyID, old.UserTag = []byte("new"), "k2", "e…"
		return old, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if upd.Name != "office2" || upd.Type != "socks5" || upd.Host != "proxy.example.com" || upd.Port != 1080 || upd.UpdatedAt != 900 ||
		string(upd.Secret) != "new" || upd.KeyID != "k2" || upd.UserTag != "e…" || upd.CheckOK != nil || upd.CheckMs != 0 ||
		upd.CheckIP != "" || upd.CheckAt != 0 || upd.CheckError != "" || upd.Reveals != 0 || upd.RevealsDay != "" {
		t.Fatalf("updated: %+v", upd)
	}
	// The login removed: no secret, no tag.
	upd, err = s.UpdateBotProxy(p.UserID, office.ID, func(old BotProxyRow) (BotProxyRow, error) {
		old.Secret, old.KeyID, old.UserTag = nil, "", ""
		return old, nil
	})
	if err != nil || upd.Secret != nil || upd.KeyID != "" || upd.UserTag != "" {
		t.Fatalf("login removed: %+v %v", upd, err)
	}
	if _, err := s.UpdateBotProxy(p.UserID, office.ID, func(old BotProxyRow) (BotProxyRow, error) {
		old.Name = "home"
		return old, nil
	}); !errors.Is(err, ErrProxyNameTaken) {
		t.Fatalf("rename onto another: %v", err)
	}
	if _, err := s.UpdateBotProxy(o.UserID, office.ID, func(old BotProxyRow) (BotProxyRow, error) { return old, nil }); !errors.Is(err, ErrUnknownProxy) {
		t.Fatalf("another user's update: %v", err)
	}
	refuse := errors.New("refused")
	if _, err := s.UpdateBotProxy(p.UserID, office.ID, func(old BotProxyRow) (BotProxyRow, error) { return old, refuse }); !errors.Is(err, refuse) {
		t.Fatalf("change error: %v", err)
	}
}

func TestBotProxies_AtMost50(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "u@example.com", RoleUser)
	for i := 0; i < MaxBotProxies; i++ {
		if _, err := s.CreateBotProxy(proxyRow(p.UserID, fmt.Sprintf("p%d", i)), nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.CreateBotProxy(proxyRow(p.UserID, "one more"), nil); !errors.Is(err, ErrTooManyProxies) {
		t.Fatalf("51st: %v", err)
	}
}

func TestBotProxies_AssignmentsUsesAndDelete(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "u@example.com", RoleUser)
	o, _ := mustUser(t, s, "o@example.com", RoleUser)
	a, _ := s.CreateCode(p.UserID, "A", KindBot)
	b, _ := s.CreateCode(p.UserID, "B", KindBot)
	c, _ := s.CreateCode(p.UserID, "C", KindBot)
	other, _ := s.CreateCode(o.UserID, "O", KindBot)
	home, _ := s.CreateBotProxy(proxyRow(p.UserID, "home"), nil)
	office, _ := s.CreateBotProxy(proxyRow(p.UserID, "office"), nil)
	theirs, _ := s.CreateBotProxy(proxyRow(o.UserID, "theirs"), nil)

	for _, x := range []struct {
		code   int64
		window string
		proxy  int64
	}{{b.ID, "betano-2", home.ID}, {a.ID, "tipsport-1", home.ID}, {a.ID, "betano-1", office.ID}, {c.ID, "fortuna-1", home.ID}} {
		if err := s.SetWindowProxy(p.UserID, x.code, x.window, x.proxy); err != nil {
			t.Fatal(err)
		}
	}
	// Reassigning replaces the row.
	if err := s.SetWindowProxy(p.UserID, a.ID, "betano-1", home.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.SetWindowProxy(p.UserID, a.ID, "betano-1", office.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.SetWindowProxy(p.UserID, a.ID, "betano-3", theirs.ID); !errors.Is(err, ErrUnknownProxy) {
		t.Fatalf("another user's proxy: %v", err)
	}
	if err := s.SetWindowProxy(p.UserID, other.ID, "betano-3", home.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another user's code: %v", err)
	}
	if err := s.RevokeExtensionCode(p.UserID, c.ID); err != nil {
		t.Fatal(err)
	}
	if mine, _ := s.ListProxiesOfCode(c.ID); len(mine) != 0 {
		t.Fatalf("revoked code kept its rows: %+v", mine)
	}
	if err := s.SetWindowProxy(p.UserID, c.ID, "fortuna-1", home.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked code: %v", err)
	}

	uses, err := s.BotProxyUses(p.UserID)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(uses[home.ID]) != fmt.Sprintf("[{%d tipsport-1} {%d betano-2}]", a.ID, b.ID) ||
		fmt.Sprint(uses[office.ID]) != fmt.Sprintf("[{%d betano-1}]", a.ID) {
		t.Fatalf("uses: %v", uses)
	}
	if codes, err := s.ProxyCodes(home.ID); err != nil || fmt.Sprint(codes) != fmt.Sprintf("[%d %d]", a.ID, b.ID) {
		t.Fatalf("codes: %v %v", codes, err)
	}
	mine, err := s.ListProxiesOfCode(a.ID)
	if err != nil || len(mine) != 2 || mine[0].WindowID != "betano-1" || mine[0].Proxy.ID != office.ID || mine[1].WindowID != "tipsport-1" ||
		mine[1].Proxy.Name != "home" {
		t.Fatalf("of code: %+v %v", mine, err)
	}
	if on, _ := s.ProxyAssignedToCode(a.ID, office.ID); !on {
		t.Fatal("office not assigned to A")
	}
	if on, _ := s.ProxyAssignedToCode(b.ID, office.ID); on {
		t.Fatal("office assigned to B")
	}

	// Delete is refused while any row points at it.
	if used, err := s.DeleteBotProxy(p.UserID, home.ID); !errors.Is(err, ErrProxyInUse) || len(used) != 2 {
		t.Fatalf("delete used: %v %v", used, err)
	}
	if _, err := s.DeleteBotProxy(o.UserID, home.ID); !errors.Is(err, ErrUnknownProxy) {
		t.Fatalf("another user's delete: %v", err)
	}
	if ok, err := s.DeleteWindowProxy(b.ID, "betano-2"); !ok || err != nil {
		t.Fatalf("delete row: %v %v", ok, err)
	}
	if ok, _ := s.DeleteWindowProxy(b.ID, "betano-2"); ok {
		t.Fatal("deleted twice")
	}
	// Deleting a code deletes its rows.
	if err := s.DeleteExtensionCode(p.UserID, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteBotProxy(p.UserID, home.ID); err != nil {
		t.Fatalf("delete unused: %v", err)
	}
	if _, found, _ := s.BotProxy(p.UserID, home.ID); found {
		t.Fatal("still there")
	}
	if _, err := s.DeleteBotProxy(p.UserID, home.ID); !errors.Is(err, ErrUnknownProxy) {
		t.Fatalf("delete twice: %v", err)
	}
}

func TestBotProxies_RevealCountsInTheTransaction(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "u@example.com", RoleUser)
	px, _ := s.CreateBotProxy(proxyRow(p.UserID, "home"), sealAs("k1"))
	var seen []int
	for i := 0; i < 3; i++ {
		if err := s.RevealBotProxy(px.ID, "2026-12-04", func(r BotProxyRow, today int) error { seen = append(seen, today); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	refuse := errors.New("refused")
	if err := s.RevealBotProxy(px.ID, "2026-12-04", func(BotProxyRow, int) error { return refuse }); !errors.Is(err, refuse) {
		t.Fatalf("refused: %v", err)
	}
	// The next day starts at 0.
	if err := s.RevealBotProxy(px.ID, "2026-12-05", func(r BotProxyRow, today int) error { seen = append(seen, today); return nil }); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(seen) != "[0 1 2 0]" {
		t.Fatalf("counts: %v", seen)
	}
	got, _, _ := s.BotProxy(p.UserID, px.ID)
	if got.Reveals != 1 || got.RevealsDay != "2026-12-05" {
		t.Fatalf("row: %+v", got)
	}
	if err := s.RevealBotProxy(999, "2026-12-05", func(BotProxyRow, int) error { return nil }); !errors.Is(err, ErrUnknownProxy) {
		t.Fatalf("unknown: %v", err)
	}
}

func TestBotProxies_CheckResultAndStaleUpdatedAt(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "u@example.com", RoleUser)
	px, _ := s.CreateBotProxy(proxyRow(p.UserID, "home"), nil)
	stale := int64(99)
	if _, err := s.SetBotProxyCheck(px.ID, ProxyCheck{OK: true, IP: "1.2.3.4", At: 5}, &stale); !errors.Is(err, ErrStaleProxy) {
		t.Fatalf("stale: %v", err)
	}
	if got, _, _ := s.BotProxy(p.UserID, px.ID); got.CheckOK != nil {
		t.Fatalf("stale stored: %+v", got)
	}
	cur := px.UpdatedAt
	if _, err := s.SetBotProxyCheck(px.ID, ProxyCheck{OK: false, Ms: 20000, Error: "not seen", At: 7}, &cur); err != nil {
		t.Fatal(err)
	}
	got, _, _ := s.BotProxy(p.UserID, px.ID)
	if got.CheckOK == nil || *got.CheckOK || got.CheckMs != 20000 || got.CheckError != "not seen" || got.CheckAt != 7 || got.CheckIP != "" {
		t.Fatalf("stored: %+v", got)
	}
	if _, err := s.SetBotProxyCheck(999, ProxyCheck{OK: true}, nil); !errors.Is(err, ErrUnknownProxy) {
		t.Fatalf("unknown: %v", err)
	}
}

func TestBotProxies_Rekey(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "u@example.com", RoleUser)
	a, _ := s.CreateBotProxy(proxyRow(p.UserID, "a"), sealAs("old"))
	b, _ := s.CreateBotProxy(proxyRow(p.UserID, "b"), sealAs("old"))
	c, _ := s.CreateBotProxy(proxyRow(p.UserID, "c"), sealAs("cur"))
	n, _ := s.CreateBotProxy(proxyRow(p.UserID, "n"), nil)
	done, skipped, err := s.RekeyBotProxies("old", func(r BotProxyRow) ([]byte, string, error) {
		if r.ID == b.ID {
			return nil, "", errors.New("does not open")
		}
		return []byte("resealed"), "cur", nil
	})
	if err != nil || done != 1 || skipped != 1 {
		t.Fatalf("rekey: %d %d %v", done, skipped, err)
	}
	for id, want := range map[int64]string{a.ID: "resealed/cur", b.ID: string(b.Secret) + "/old", c.ID: string(c.Secret) + "/cur", n.ID: "/"} {
		got, _, _ := s.BotProxy(p.UserID, id)
		if string(got.Secret)+"/"+got.KeyID != want {
			t.Errorf("proxy %d: %s/%s, want %s", id, got.Secret, got.KeyID, want)
		}
	}
}

// Disabling a user deletes their proxies and window assignments (proxy logins are credentials, like bot logins);
// another user's stay. Enabling again does not bring them back.
func TestBotProxies_DisableDeletesTheUsersProxies(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "u@example.com", RoleUser)
	o, _ := mustUser(t, s, "o@example.com", RoleUser)
	admin, _ := mustUser(t, s, "admin@example.com", RoleAdmin)
	code, _ := s.CreateCode(p.UserID, "A", KindBot)
	otherCode, _ := s.CreateCode(o.UserID, "O", KindBot)
	mine, _ := s.CreateBotProxy(proxyRow(p.UserID, "home"), sealAs("k1"))
	s.CreateBotProxy(proxyRow(p.UserID, "office"), nil)
	theirs, _ := s.CreateBotProxy(proxyRow(o.UserID, "theirs"), sealAs("k1"))
	if err := s.SetWindowProxy(p.UserID, code.ID, "tipsport-1", mine.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.SetWindowProxy(o.UserID, otherCode.ID, "betano-1", theirs.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDisabled(admin.UserID, p.UserID, true); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT (SELECT COUNT(*) FROM bot_proxies WHERE user_id = ?) + (SELECT COUNT(*) FROM bot_window_proxies WHERE user_id = ?)`,
		p.UserID, p.UserID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("disabled user's rows: %d %v", n, err)
	}
	if l, _ := s.ListBotProxies(o.UserID); len(l) != 1 {
		t.Fatalf("another user's proxies: %+v", l)
	}
	if on, _ := s.ProxyAssignedToCode(otherCode.ID, theirs.ID); !on {
		t.Fatal("another user's assignment deleted")
	}
	if err := s.SetDisabled(admin.UserID, p.UserID, false); err != nil {
		t.Fatal(err)
	}
	if l, _ := s.ListBotProxies(p.UserID); len(l) != 0 {
		t.Fatalf("after enable: %+v", l)
	}
}
