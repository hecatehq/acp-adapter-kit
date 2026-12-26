package acp

// PermissionKindAllows reports whether a recognized permission kind authorizes
// the operation. Option IDs and display names must never determine approval.
func PermissionKindAllows(kind string) bool {
	return kind == "allow_once" || kind == "allow_always"
}
