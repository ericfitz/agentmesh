package store

import "database/sql/driver"

// IsOraRows reports whether rows is the wrapper of an Oracle session's rows.
func IsOraRows(rows driver.Rows) bool { _, ok := rows.(*oraRows); return ok }
