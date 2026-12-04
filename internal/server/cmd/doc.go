// Package cmd is the agentmesh-server command and its host commands. Run
// loads the configuration (Decision 85: a file, AGENTMESH_SERVER_* variables
// and flags), opens a Store, binds the listener, loads the trust material and starts
// the leaf manager, builds the issuer and the bearer authenticator,
// and calls Serve, which starts the core, the general channel and the
// maintenance loop and serves the API handler (Milestone 4 choices 14 and 15,
// Milestone 5 choices 6, 7, 10 and 14). RunAdmin is `agentmesh-server admin`:
// host commands against the Store with no listener.
package cmd

// Program is the name of the binary these commands belong to: the first word
// of every usage line and the prefix of every error (ADR 0030 Decision 6).
const Program = "agentmesh-server"
