package accounts

import (
	"testing"
)

// M2 (review 2): the admin user list leaves deleted accounts out.
func TestListUsers_LeavesDeletedAccountsOut(t *testing.T) {
	s, _, _ := newTestService(t)
	p, _ := mustUser(t, s, "d@example.com", RoleUser)
	mustUser(t, s, "k@example.com", RoleUser)
	if err := s.DeleteAccount(p, "1.1.1.1", testPassword); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListUsers()
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range list {
		if u.ID == p.UserID {
			t.Fatalf("a deleted account is listed: %+v", u)
		}
	}
	if len(list) != 1 {
		t.Fatalf("users: %+v", list)
	}
}
