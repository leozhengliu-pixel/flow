package store

func fenceLock(tx *sqlTx, write bool) string {
	// SQLite serializes writes. A stale snapshot cannot upgrade to a writer.
	if tx.dialect == "sqlite" {
		return ""
	}
	if write {
		return " FOR UPDATE"
	}
	return " FOR SHARE"
}
