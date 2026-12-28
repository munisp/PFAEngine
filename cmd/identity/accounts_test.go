package main

import (
	"testing"

	"github.com/munisp/pfaengine/internal/authn"
)

func TestMayCreateAccount(t *testing.T) {
	admin := &authn.Claims{Roles: []authn.Role{authn.RoleTenantAdmin}}
	ops := &authn.Claims{Roles: []authn.Role{authn.RoleOps}}
	member := &authn.Claims{Roles: []authn.Role{authn.RoleMember}}
	cases := []struct {
		name  string
		c     *authn.Claims
		roles []authn.Role
		want  bool
	}{
		{"admin creates admin", admin, []authn.Role{authn.RoleTenantAdmin}, true},
		{"ops creates member", ops, []authn.Role{authn.RoleMember}, true},
		{"ops creates admin", ops, []authn.Role{authn.RoleTenantAdmin}, false},
		{"ops creates mixed", ops, []authn.Role{authn.RoleMember, authn.RoleOps}, false},
		{"member creates member", member, []authn.Role{authn.RoleMember}, false},
		{"member creates admin", member, []authn.Role{authn.RoleTenantAdmin}, false},
		{"no caller", nil, []authn.Role{authn.RoleMember}, false},
		{"no roles", admin, nil, false},
	}
	for _, tc := range cases {
		if got := mayCreateAccount(tc.c, tc.roles); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}
