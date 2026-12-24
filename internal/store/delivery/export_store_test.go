//go:build store

package delivery

// ReceiveOn lets a store test record the real page queries in the same
// transaction as the receive. Only the production entry point takes *sql.Tx.
var ReceiveOn = (*Store).receive

// ArmSessionOn runs ArmWatch's session update on a wrapping transaction.
var ArmSessionOn = (*Store).armSession
