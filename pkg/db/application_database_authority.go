package db

// otherDatabaseGrant is one CONNECT/TEMPORARY ACL entry of another connectable
// database, resolved against the application role.
type otherDatabaseGrant struct {
	Database      string
	Privilege     string
	ProviderOwner bool
	Grantable     bool
	OwnedByRole   bool // the role is, or is a member of, the database owner
	PublicGrantee bool // the entry is the PUBLIC pseudo-role
	RoleGrantee   bool // the role is, or is a member of, the named grantee
}

// otherDatabaseAuthorityExcess judges the role's own authority on other
// databases. The governed CONNECT operation preserves existing login reach on
// superuser-owned provider databases when replacing PUBLIC CONNECT with direct
// grants (workspace scripts/pg-connect-privileges.md). That representation does
// not add an application capability. TEMP, grant options and ownership remain
// excess, as does a direct grant on any product database.
func otherDatabaseAuthorityExcess(grants []otherDatabaseGrant) bool {
	for _, grant := range grants {
		providerConnect := grant.ProviderOwner && grant.Privilege == "CONNECT" &&
			(grant.Database == "postgres" || grant.Database == "template1" || grant.Database == "ubi_admin")
		if grant.OwnedByRole || grant.Grantable || (!grant.PublicGrantee && grant.RoleGrantee && !providerConnect) {
			return true
		}
	}
	return false
}
