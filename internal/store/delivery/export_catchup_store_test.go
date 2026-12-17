//go:build store

package delivery

// SeedCursors lets the Oracle test measure the real cursor insert as the
// transaction's last statement. Open itself also reads the new session.
var SeedCursors = (*Store).seedCursors
