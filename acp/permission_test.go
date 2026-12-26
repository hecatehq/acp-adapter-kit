package acp_test

import (
	"github.com/hecatehq/acp-adapter-kit/acp"
	"testing"
)

func TestPermissionKindAllows(t *testing.T) {
	for _, kind := range []string{"allow_once", "allow_always", "reject_once", "reject_always", "", "allow_custom", "ALLOW_ONCE", " allow_once", "allow"} {
		want := kind == "allow_once" || kind == "allow_always"
		if got := acp.PermissionKindAllows(kind); got != want {
			t.Errorf("PermissionKindAllows(%q) = %v, want %v", kind, got, want)
		}
	}
}
