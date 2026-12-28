// Package storetest is the store suite's harness: one run per selected engine
// (an owner user holding the product schema, applied by the applier, and the
// probe fixture; a runtime role and a runtime user),
// created by the test admin after its identity check and dropped at the end.
package storetest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/applier"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/schema"
)

// Options configure a package's run.
type Options struct {
	// ExtraOwners is the number of extra, empty owner users (0 to 99).
	ExtraOwners int
}

func (o Options) validate() error {
	if o.ExtraOwners < 0 || o.ExtraOwners > 99 {
		return fmt.Errorf("storetest: Options.ExtraOwners is %d, want 0 to 99", o.ExtraOwners)
	}
	return nil
}

// runtimePoolCap is the runtime pool's cap per run.
const runtimePoolCap = 4

// ownerPoolCap is the run's owner pool (ADR 0009 session budget).
const ownerPoolCap = 1

// secondPoolCap is the cap for pools opened by Env.SecondPool (ADR 0009).
// Every caller uses a second pool for one competing transaction or probe.
const secondPoolCap = 2

// Env is one engine's run: the runtime store, the owner's pool and the names.
type Env struct {
	Engine      dialect.Engine
	DB          *store.DB
	Owner       *sql.DB
	Config      store.Config
	RunID       string
	OwnerName   string
	RuntimeUser string
	RuntimeRole string

	names    RunNames
	ora      oraRun
	admin    closingAdmin
	newAdm   func() (closingAdmin, error)
	ownerDB  *store.DB
	extras   []ExtraOwner
	extraDBs []*store.DB
}

// ExtraOwner is an empty owner user of the run, for tests that apply a schema
// of their own. Owner is logged in as it; Config is the run's runtime user
// with it as the owner.
//
// Login is the extra owner's own login with itself as the owner, for tests
// that open a pool as it (with another owner, say).
type ExtraOwner struct {
	Name   string
	Owner  *sql.DB
	Config store.Config
	Login  store.Config
}

type closingAdmin interface {
	Admin
	close() error
}

var envs []*Env

// Main runs the package's tests with one run per selected engine, created
// after the admin's identity check and torn down at the end.
func Main(m *testing.M, opts Options) {
	os.Exit(run(m, opts))
}

func run(m *testing.M, opts Options) int {
	if err := opts.validate(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, "storetest:", err)
		return 1
	}
	tg, err := loadTargets(os.Getenv, wd)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	code := 0
	for _, e := range tg.engines {
		env, err := setupEngine(tg, e, opts)
		if err != nil {
			fmt.Fprintf(os.Stderr, "storetest: %s run setup: %v\n", e, err)
			code = 1
			break
		}
		envs = append(envs, env)
	}
	if code == 0 {
		code = m.Run()
	}
	for _, env := range envs {
		if err := teardown(env); err != nil {
			fmt.Fprintf(os.Stderr, "storetest: %s run teardown: %v\n", env.Engine, err)
			code = 1
		}
	}
	envs = nil
	return code
}

// setupRun checks the admin's identity and only then creates the run.
// checked reports whether the check passed (so a partial run may be dropped).
func setupRun(ctx context.Context, a Admin, names RunNames) (checked bool, err error) {
	if err := a.CheckIdentity(ctx); err != nil {
		return false, err
	}
	return true, a.CreateRun(ctx, names)
}

func adminFactory(tg targets, e dialect.Engine) func() (closingAdmin, error) {
	switch e {
	case dialect.Postgres:
		return func() (closingAdmin, error) { return newPgAdminFor(*tg.pg) }
	case dialect.Oracle:
		// One pin for every admin of the Env, Env.NewAdmin's included.
		pin := &targetPin{}
		return func() (closingAdmin, error) {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, fmt.Errorf("storetest: the home directory: %w", err)
			}
			t := tg.ora
			return newOraAdminFor(filepath.Join(home, ".keys"), tg.local, ConnectorDialer(OraConnectorFactory(t.User, t.Password)), pin), nil
		}
	}
	return nil
}

// storeConfig is a pool's configuration for the run. On Oracle it dials the
// descriptor and the wallet snapshot of the admin's first passing check
// (run), never the alias or the wallet directory the copy names.
func storeConfig(tg targets, run oraRun, e dialect.Engine, u RunUser, owner string, maxOpen int) store.Config {
	c := store.Config{
		Engine: e, User: u.Name, Password: u.Password, Owner: owner,
		MaxOpenConns: maxOpen, MaxIdleConns: maxOpen,
		ConnMaxLifetime: 30 * time.Minute, ConnMaxIdleTime: 5 * time.Minute,
	}
	switch e {
	case dialect.Postgres:
		c.Connect = tg.pg.connect()
	case dialect.Oracle:
		c.Connect, c.WalletDir = run.Connect, run.WalletDir
	}
	return c
}

func setupEngine(tg targets, e dialect.Engine, opts Options) (*Env, error) {
	// The run's creation and the applier's run of the product schema.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	newAdm := adminFactory(tg, e)
	admin, err := newAdm()
	if err != nil {
		return nil, err
	}
	names, err := NewRunNames(NewRunID(time.Now()), opts.ExtraOwners)
	if err != nil {
		_ = admin.close()
		return nil, err
	}
	env := &Env{
		Engine: e, RunID: names.RunID, OwnerName: names.Owner.Name,
		RuntimeUser: names.Runtime.Name, RuntimeRole: names.Role,
		names: names, admin: admin, newAdm: newAdm,
	}
	checked, err := setupRun(ctx, admin, names)
	if err != nil {
		var partial *CreateRunError
		if checked && errors.As(err, &partial) {
			// Roll back only what this attempt created: a name that collided
			// with another run's object is never killed or dropped.
			err = errors.Join(err, dropOnly(admin, partial.Created))
		}
		_ = admin.close()
		return nil, err
	}
	if a, ok := admin.(*oraAdmin); ok {
		if env.ora, err = a.runConfig(); err != nil {
			return nil, errors.Join(err, teardown(env))
		}
	}
	if err := env.open(ctx, tg); err != nil {
		return nil, errors.Join(err, teardown(env))
	}
	return env, nil
}

// open applies the product schema with the applier (on the owner's pool, as
// the run's runtime role) and then the probe fixture, as the owner; it then
// opens the runtime pool (the role was granted before it, so its first
// connection holds it) and the extra owners' pools, which stay empty.
func (env *Env) open(ctx context.Context, tg targets) error {
	var err error
	n := env.names
	env.ownerDB, err = env.connect(ctx, storeConfig(tg, env.ora, env.Engine, n.Owner, n.Owner.Name, ownerPoolCap))
	if err != nil {
		return err
	}
	env.Owner = env.ownerDB.SQL()
	files, err := schema.Load(env.Engine)
	if err != nil {
		return err
	}
	d := env.ownerDB.Dialect()
	if _, err := applier.Apply(ctx, env.Owner, d, d.Catalog(n.Owner.Name), applier.Options{
		Owner: n.Owner.Name, RuntimeRole: n.Role, Holder: applier.NewHolder(), Files: files,
	}); err != nil {
		return fmt.Errorf("apply the schema: %w", env.ownerDB.Describe("apply", err))
	}
	for _, stmt := range fixture(env.Engine, n.Role) {
		if _, err := env.Owner.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("fixture: %w", err)
		}
	}
	env.Config = storeConfig(tg, env.ora, env.Engine, n.Runtime, n.Owner.Name, runtimePoolCap)
	if env.DB, err = env.connect(ctx, env.Config); err != nil {
		return err
	}
	for _, x := range n.ExtraOwners {
		xCfg := storeConfig(tg, env.ora, env.Engine, x, x.Name, 2)
		xCfg.MaxIdleConns = 1
		db, err := env.connect(ctx, xCfg)
		if err != nil {
			return err
		}
		// Release the ping session immediately so idle extra owners hold 0 sessions
		// until a test uses them (store.Open requires MaxIdleConns >= 1 on Login).
		db.SQL().SetMaxIdleConns(0)
		env.extraDBs = append(env.extraDBs, db)
		env.extras = append(env.extras, ExtraOwner{
			Name: x.Name, Owner: db.SQL(),
			Config: storeConfig(tg, env.ora, env.Engine, n.Runtime, x.Name, runtimePoolCap),
			Login:  xCfg,
		})
	}
	return nil
}

// dropOnly checks the admin's identity again and drops exactly names.
func dropOnly(admin Admin, names RunNames) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := admin.CheckIdentity(ctx); err != nil {
		return err
	}
	return admin.DropRun(ctx, names)
}

// teardown closes the pools and resets the run (Reset checks the admin's
// identity again, since its session may have idled out, and drops every
// name of the run it finds).
func teardown(env *Env) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	for _, db := range append([]*store.DB{env.DB, env.ownerDB}, env.extraDBs...) {
		if db != nil {
			_ = db.Close()
		}
	}
	defer func() { _ = env.admin.close() }()
	_, err := Reset(ctx, env.admin, ResetOptions{RunID: env.RunID})
	return err
}

// OpenAdmin returns engine e's test admin as the harness makes it (from the
// copy .local/test-db.json found from startDir, and the environment),
// unchecked; close releases it. A copy or a variable the engine needs and
// lacks is refused, naming it, before any dial.
func OpenAdmin(getenv func(string) string, startDir string, e dialect.Engine) (a Admin, closeFn func() error, err error) {
	if !e.Valid() {
		return nil, nil, fmt.Errorf("storetest: unknown engine %q", e)
	}
	only := func(k string) string {
		if k == EnvEngines {
			return string(e)
		}
		return getenv(k)
	}
	tg, err := loadTargets(only, startDir)
	if err != nil {
		return nil, nil, err
	}
	adm, err := adminFactory(tg, e)()
	if err != nil {
		return nil, nil, err
	}
	return adm, adm.close, nil
}

// OpenOracleAdminFor is the account's Oracle admin as OpenAdmin makes it
// (the copy's admin_user and the environment's password, refused before any
// dial when missing), but checking t, which the caller loaded once, instead
// of reloading the binding and the copy.
func OpenOracleAdminFor(getenv func(string) string, startDir string, t OracleTarget) (a Admin, closeFn func() error, err error) {
	only := func(k string) string {
		if k == EnvEngines {
			return string(dialect.Oracle)
		}
		return getenv(k)
	}
	tg, err := loadTargets(only, startDir)
	if err != nil {
		return nil, nil, err
	}
	a, closeFn = NewOracleAdminFor(t, ConnectorDialer(OraConnectorFactory(tg.ora.User, tg.ora.Password)))
	return a, closeFn, nil
}

// FindLocalDir is the checkout's .local/ directory, found from startDir as
// the harness finds it.
func FindLocalDir(startDir string) (string, error) {
	p, err := findTestDBFile(startDir)
	if err != nil {
		return "", err
	}
	return filepath.Dir(p), nil
}

// Engines lists the engines of the package's runs, in run order.
func Engines() []dialect.Engine {
	out := make([]dialect.Engine, 0, len(envs))
	for _, env := range envs {
		out = append(out, env.Engine)
	}
	return out
}

// EnvOf returns the package's run on engine e, if it has one.
func EnvOf(e dialect.Engine) (*Env, bool) {
	for _, env := range envs {
		if env.Engine == e {
			return env, true
		}
	}
	return nil, false
}

// EachEngine runs fn as a subtest per selected engine.
func EachEngine(t *testing.T, fn func(t *testing.T, env *Env)) {
	t.Helper()
	if len(envs) == 0 {
		t.Fatal("storetest: no run: the package's TestMain must call storetest.Main")
	}
	for _, env := range envs {
		t.Run(string(env.Engine), func(t *testing.T) { fn(t, env) })
	}
}

// Unique returns prefix followed by "_" and 10 random base-36 characters.
func (env *Env) Unique(prefix string) string {
	var b strings.Builder
	b.WriteString(prefix)
	b.WriteByte('_')
	limit := big.NewInt(int64(len(base36)))
	for range 10 {
		n, err := rand.Int(rand.Reader, limit)
		if err != nil {
			panic("storetest: crypto/rand failed: " + err.Error())
		}
		b.WriteByte(base36[n.Int64()])
	}
	return b.String()
}

// connect is store.Open through Connect.
func (env *Env) connect(ctx context.Context, c store.Config) (*store.DB, error) {
	return Connect(ctx, env.Engine, func() (*store.DB, error) { return store.Open(ctx, c) })
}

// SecondPool opens another runtime pool with the run's configuration, capped at
// secondPoolCap (ADR 0009) so two concurrent Oracle suites stay under the ADB
// session limit.
func (env *Env) SecondPool(t *testing.T) *store.DB {
	t.Helper()
	c := env.Config
	c.MaxOpenConns = secondPoolCap
	c.MaxIdleConns = 1
	db, err := env.connect(t.Context(), c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// OwnerStore returns the store the harness opened as the owner's login.
func (env *Env) OwnerStore() *store.DB { return env.ownerDB }

// GrantOwnerRole makes member, one of the run's extra owners, a member of
// the owner's role (Postgres), WITH INHERIT inherit, through the test admin;
// the test's cleanup revokes it.
func (env *Env) GrantOwnerRole(t *testing.T, member string, inherit bool) {
	t.Helper()
	env.grantRole(t, env.OwnerName, member, inherit)
}

// GrantRuntimeRole makes member, one of the run's extra owners, a member of
// the run's runtime role until the test ends. Postgres only.
func (env *Env) GrantRuntimeRole(t *testing.T, member string) {
	t.Helper()
	env.grantRole(t, env.RuntimeRole, member, true)
}

func (env *Env) grantRole(t *testing.T, role, member string, inherit bool) {
	t.Helper()
	a, err := env.ownerRoleAdmin(member)
	if err != nil {
		t.Fatal(err)
	}
	stmt := `GRANT "` + role + `" TO "` + member + `" WITH INHERIT ` + strings.ToUpper(strconv.FormatBool(inherit))
	if err := a.membership(t.Context(), "grant "+role+" to "+member, stmt); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := a.membership(ctx, "revoke "+role+" from "+member, `REVOKE "`+role+`" FROM "`+member+`"`); err != nil {
			t.Errorf("storetest: %v", err)
		}
	})
}

// ownerRoleAdmin is GrantOwnerRole's refusals: the run's Postgres admin, or
// an error when the engine has no role membership to grant or member is not
// one of the run's extra owners.
func (env *Env) ownerRoleAdmin(member string) (*pgAdmin, error) {
	a, ok := env.admin.(*pgAdmin)
	if !ok {
		return nil, fmt.Errorf("storetest: GrantOwnerRole: %s has no role membership to grant", env.Engine)
	}
	if !slices.ContainsFunc(env.extras, func(x ExtraOwner) bool { return x.Name == member }) {
		return nil, fmt.Errorf("storetest: GrantOwnerRole: %q is not an extra owner of the run", member)
	}
	return a, nil
}

// Admin returns the harness's admin.
func (env *Env) Admin() Admin { return env.admin }

// NewAdmin returns a second admin with a pinned session of its own,
// unchecked until its CheckIdentity.
func (env *Env) NewAdmin(t *testing.T) Admin {
	t.Helper()
	a, err := env.newAdm()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.close() })
	return a
}

// ExtraOwner returns extra owner i, from 1 to Options.ExtraOwners.
func (env *Env) ExtraOwner(t *testing.T, i int) ExtraOwner {
	t.Helper()
	if i < 1 || i > len(env.extras) {
		t.Fatalf("storetest: ExtraOwner(%d): the run has %d extra owners", i, len(env.extras))
	}
	return env.extras[i-1]
}
