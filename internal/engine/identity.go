// SPDX-License-Identifier: FSL-1.1-ALv2

package engine

// Identity says which server data was read from. It holds no user name or
// password.
type Identity struct {
	// ID is a stable identifier of the server's data, empty when it cannot be
	// read. PostgreSQL: system_identifier of pg_control_system(). MySQL would
	// use server_uuid.
	ID       string
	Endpoint string // host:port actually connected to
	Role     string // RolePrimary or RoleReplica
	// Instance is the exact start of the server process, so that a restart or
	// another server changes it.
	Instance string
}

// Mismatch says why data read from i does not belong to the connected server.
// It returns "" when it does.
//
// The ID alone is not enough: physical replicas, and clones restored from a
// physical backup, share the system identifier of their origin. The role must
// match too, and either the endpoint or the server process. A failover behind
// one endpoint therefore keeps the history of both sides.
func (i Identity) Mismatch(connected Identity) string {
	switch {
	case (i.ID == "") != (connected.ID == ""):
		return "server ID known on one side only"
	case i.ID != connected.ID:
		return "different server ID"
	case i.Role != connected.Role:
		return "different role"
	case i.Endpoint == connected.Endpoint:
		return ""
	case i.ID == "":
		return "different endpoint"
	case i.Instance == "" || i.Instance != connected.Instance:
		return "different endpoint and server process"
	}
	return ""
}
