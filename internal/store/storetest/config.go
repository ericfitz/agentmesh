package storetest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/ericfitz/agentmesh/internal/secret"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// Environment variables the harness reads.
const (
	EnvEngines = "AGENTMESH_TEST_ENGINES"
	EnvPgPW    = "AGENTMESH_TEST_PG_PW" //nolint:gosec // a variable name, not a credential
	EnvAdbPW   = "AGENTMESH_TEST_ADB_PW"
)

// oraTarget is the Oracle test account, from the oracle key of
// .local/test-db.json and AGENTMESH_TEST_ADB_PW. What it dials comes from
// CheckTarget (the binding, a verified wallet snapshot and its descriptor).
type oraTarget struct {
	User     string
	Password secret.String
}

// targets are the selected engines' test databases, in selection order.
type targets struct {
	engines []dialect.Engine
	local   string
	pg      *pgTarget
	ora     *oraTarget
}

// selectedEngines parses AGENTMESH_TEST_ENGINES (default postgres,oracle).
func selectedEngines(v string) ([]dialect.Engine, error) {
	if strings.TrimSpace(v) == "" {
		v = "postgres,oracle"
	}
	var out []dialect.Engine
	for _, s := range strings.Split(v, ",") {
		e := dialect.Engine(strings.TrimSpace(s))
		if !e.Valid() {
			return nil, fmt.Errorf("storetest: %s: unknown engine %q (want postgres or oracle)", EnvEngines, s)
		}
		for _, have := range out {
			if have == e {
				return nil, fmt.Errorf("storetest: %s: engine %q is named twice", EnvEngines, e)
			}
		}
		out = append(out, e)
	}
	return out, nil
}

// findTestDBFile walks up from dir to the first directory holding .local/
// and returns its .local/test-db.json. The walk stops at the repository root
// (the first directory holding .git, a directory or a worktree's file), so a
// .local/ above the repository, such as ~/.local, never counts.
func findTestDBFile(dir string) (string, error) {
	for {
		local := filepath.Join(dir, ".local")
		if st, err := os.Stat(local); err == nil && st.IsDir() {
			return filepath.Join(local, "test-db.json"), nil
		}
		parent := filepath.Dir(dir)
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil || parent == dir {
			return "", errors.New("storetest: no .local/ directory above the test's directory; run scripts/dev-db.sh up")
		}
		dir = parent
	}
}

// loadTargets reads the configuration of every selected engine. A selected
// engine with a missing key or variable fails, naming it; none is skipped.
func loadTargets(getenv func(string) string, startDir string) (targets, error) {
	engines, err := selectedEngines(getenv(EnvEngines))
	if err != nil {
		return targets{}, err
	}
	path, err := findTestDBFile(startDir)
	if err != nil {
		return targets{}, err
	}
	raw, err := os.ReadFile(path) //nolint:gosec // a fixed name under the repository's .local/
	if err != nil {
		return targets{}, fmt.Errorf("storetest: read %s: %w", path, err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return targets{}, fmt.Errorf("storetest: %s does not parse: %w", path, err)
	}
	t := targets{engines: engines, local: filepath.Dir(path)}
	for _, e := range engines {
		section, ok := top[string(e)]
		if !ok {
			return targets{}, fmt.Errorf("storetest: %s has no %s key", path, e)
		}
		switch e {
		case dialect.Postgres:
			t.pg, err = parsePg(section, getenv)
		case dialect.Oracle:
			t.ora, err = parseOra(section, getenv)
		}
		if err != nil {
			return targets{}, fmt.Errorf("storetest: %s: %w", path, err)
		}
	}
	return t, nil
}

func parsePg(section json.RawMessage, getenv func(string) string) (*pgTarget, error) {
	var v struct {
		Host      string `json:"host"`
		Port      int    `json:"port"`
		Database  string `json:"database"`
		AdminUser string `json:"admin_user"`
	}
	dec := json.NewDecoder(bytes.NewReader(section))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("postgres: %w", err)
	}
	switch {
	case !isLoopbackIP(v.Host):
		// Checked here so no connection string with another host is built.
		return nil, fmt.Errorf("postgres.host %q is not a loopback IP literal", v.Host)
	case v.Port < 1 || v.Port > 65535:
		return nil, errors.New("postgres.port is missing or out of range")
	case !validName(v.Database):
		return nil, errors.New("postgres.database is missing or not of the form [a-z][a-z0-9_]*")
	case !validName(v.AdminUser):
		return nil, errors.New("postgres.admin_user is missing or not of the form [a-z][a-z0-9_]*")
	}
	pw := getenv(EnvPgPW)
	if pw == "" {
		return nil, fmt.Errorf("the environment variable %s is not set (run the suite through make store-test)", EnvPgPW)
	}
	return &pgTarget{Host: v.Host, Port: v.Port, Database: v.Database, User: v.AdminUser, Password: secret.New(pw)}, nil
}

// OracleAccount is the Oracle test account's name: the provisioning script's
// account phase creates it, and the harness logs in as it and nothing else.
const OracleAccount = "am_test_admin"

// parseOra reads the members the harness uses; the oracle key also holds the
// provisioning script's members, which are not the harness's to judge.
func parseOra(section json.RawMessage, getenv func(string) string) (*oraTarget, error) {
	var v struct {
		Connect   string `json:"connect"`
		WalletDir string `json:"wallet_dir"`
		AdminUser string `json:"admin_user"`
	}
	if err := json.Unmarshal(section, &v); err != nil {
		return nil, fmt.Errorf("oracle: %w", err)
	}
	switch {
	case v.Connect == "":
		return nil, errors.New("oracle.connect is missing")
	case v.AdminUser == "":
		return nil, errors.New("oracle.admin_user is missing (Task 6 creates the test account)")
	case v.AdminUser != OracleAccount:
		return nil, fmt.Errorf("oracle.admin_user is not %s, the test account the provisioning script creates", OracleAccount)
	}
	pw := getenv(EnvAdbPW)
	if pw == "" {
		return nil, fmt.Errorf("the environment variable %s is not set (run the suite through make store-test)", EnvAdbPW)
	}
	return &oraTarget{User: v.AdminUser, Password: secret.New(pw)}, nil
}

// validName reports whether a configured database or login name may
// be written into a connection string.
func validName(s string) bool {
	if s == "" || s[0] < 'a' || s[0] > 'z' || len(s) > 63 {
		return false
	}
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

// isLoopbackIP reports whether host parses as a loopback IP literal (a host
// name, even localhost, does not).
func isLoopbackIP(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
