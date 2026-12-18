package accounts

import "net/http"

// Staff roles (users.staff_role; NULL = a customer). Spec "Roles": Owner, Admin, Support. users.role (admin/user, a CHECK
// constraint) stays for today's app; an owner or admin keeps role admin.
const (
	StaffOwner   = "owner"
	StaffAdmin   = "admin"
	StaffSupport = "support"
)

// Permission is one staff capability: a row of the mockup's role matrix (admin, Team screen).
type Permission string

const (
	PermCustomersView Permission = "customers.view"   // customers, payments and the audit log: Owner, Admin, Support
	PermResets        Permission = "customers.resets" // send password resets, sign out sessions: Owner, Admin, Support
	PermNotes         Permission = "customers.notes"  // internal notes: Owner, Admin, Support
	PermSubscriptions Permission = "subscriptions"    // grant free time, change or cancel plans: Owner, Admin
	PermPayments      Permission = "payments"         // refund and retry (Phase 4): Owner, Admin
	PermPlans         Permission = "plans"            // edit plans and coupons: Owner, Admin
	PermDisable       Permission = "accounts.disable" // disable accounts, revoke their codes: Owner, Admin
	PermInvites       Permission = "invites"          // create and revoke invites: Owner, Admin
	PermTeam          Permission = "team"             // team, roles and settings: Owner
)

// Can reports whether staff role role has permission p. Not staff ("") has none.
func Can(role string, p Permission) bool {
	switch role {
	case StaffOwner:
		return true
	case StaffAdmin:
		return p != PermTeam
	case StaffSupport:
		return p == PermCustomersView || p == PermResets || p == PermNotes
	}
	return false
}

func validStaffRole(r string) bool { return r == StaffOwner || r == StaffAdmin || r == StaffSupport }

// legacyRole is the users.role a staff role keeps: admin for Owner and Admin, user for Support and customers.
func legacyRole(staff string) string {
	if staff == StaffOwner || staff == StaffAdmin {
		return RoleAdmin
	}
	return RoleUser
}

// staffLabel is a staff role as the admin screens name it.
func staffLabel(role string) string {
	switch role {
	case StaffOwner:
		return "Owner"
	case StaffAdmin:
		return "Admin"
	case StaffSupport:
		return "Support"
	}
	return "None"
}

// RequireStaff admits a browser session of a staff member whose role has permission p; others get 403 forbidden.
func (s *Service) RequireStaff(p Permission, next http.Handler) http.Handler {
	return s.RequireSession(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !Can(principal(r).StaffRole, p) {
			writeErr(w, http.StatusForbidden, "forbidden")
			return
		}
		next.ServeHTTP(w, r)
	}))
}
