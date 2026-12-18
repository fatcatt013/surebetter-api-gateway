package accounts

// Staff roles (users.staff_role; NULL = a customer). Spec "Roles": Owner, Admin, Support. users.role (admin/user, a CHECK
// constraint) stays for today's app; an owner or admin keeps role admin.
const (
	StaffOwner   = "owner"
	StaffAdmin   = "admin"
	StaffSupport = "support"
)
