package storetest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ericfitz/agentmesh/internal/store/dialect"
)

// StaleAfter is the age, read from the time in a run id, after which a run
// counts as dead: longer than the longest store run.
const StaleAfter = 4 * time.Hour

// ResetOptions selects the runs Reset drops: the run RunID, or (Stale) every
// run whose id encodes a time more than StaleAfter before Now. Exactly one
// of the two is given.
type ResetOptions struct {
	RunID string
	Stale bool
	Now   time.Time

	// only, when set (this package's tests), limits Stale to these run ids,
	// so a test's sweep never drops a concurrent suite's runs.
	only map[string]bool
}

// ResetResult names what Reset handed to DropRun: the users, the roles, and
// on Postgres the owners' schemas (an owner's schema has its name).
type ResetResult struct{ Users, Roles, Schemas []string }

func (o ResetOptions) validate() error {
	switch {
	case o.Stale == (o.RunID != ""):
		return errors.New("storetest: reset: give exactly one of a run id and Stale")
	case o.Stale && o.Now.IsZero():
		return errors.New("storetest: reset: Stale needs Now")
	case !o.Stale && !validRunID(o.RunID):
		return fmt.Errorf("storetest: reset: %q is not a run id", o.RunID)
	}
	return nil
}

// validRunID reports whether id is a run id (the form NewRunID makes).
func validRunID(id string) bool {
	got, _, _, ok := ParseRunName(RunName(id, "o"))
	return ok && got == id
}

// Reset drops runs through the admin's own DropRun: it checks the admin's
// identity (CheckIdentity), lists the run names it can see (ListRunNames),
// groups them by run id and calls DropRun once per selected run with the
// names found for it, so a partial run is finished. It sends no statement of
// its own. A second Reset of the same runs finds nothing and returns an
// empty result.
func Reset(ctx context.Context, a Admin, o ResetOptions) (ResetResult, error) {
	if err := o.validate(); err != nil {
		return ResetResult{}, err
	}
	if err := a.CheckIdentity(ctx); err != nil {
		return ResetResult{}, err
	}
	users, roles, err := a.ListRunNames(ctx)
	if err != nil {
		return ResetResult{}, err
	}
	runs := map[string]*RunNames{}
	var bad []error
	badRun := map[string]bool{}
	cutoff := o.Now.Add(-StaleAfter)
	sel := func(name string, isRole bool) {
		id, suffix, created, ok := ParseRunName(name)
		if !ok || (o.Stale && !created.Before(cutoff)) || (!o.Stale && id != o.RunID) || (o.only != nil && !o.only[id]) {
			return
		}
		if isRole != (suffix == "g") {
			kind := "user"
			if isRole {
				kind = "role"
			}
			bad = append(bad, fmt.Errorf("storetest: reset: %s is a %s, not what its suffix names; nothing of run %s was dropped", name, kind, id))
			badRun[id] = true
			return
		}
		n := runs[id]
		if n == nil {
			n = &RunNames{RunID: id}
			runs[id] = n
		}
		place(n, suffix, name)
	}
	for _, u := range users {
		sel(u, false)
	}
	for _, r := range roles {
		sel(r, true)
	}
	for id := range badRun {
		delete(runs, id)
	}
	ids := make([]string, 0, len(runs))
	for id := range runs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var res ResetResult
	for _, id := range ids {
		n := *runs[id]
		if err := a.DropRun(ctx, n); err != nil {
			return res, fmt.Errorf("storetest: reset of run %s: %w", id, err)
		}
		res.add(n, a.Engine())
	}
	slices.Sort(res.Users)
	slices.Sort(res.Roles)
	slices.Sort(res.Schemas)
	return res, errors.Join(bad...)
}

// place puts name, of the given suffix, in its slot of n. An extra owner
// a<k>o goes to index k-1, the slots before it left empty, as DropRun's
// validation asks.
func place(n *RunNames, suffix, name string) {
	switch {
	case suffix == "o":
		n.Owner.Name = name
	case suffix == "u":
		n.Runtime.Name = name
	case suffix == "g":
		n.Role = name
	case strings.HasPrefix(suffix, "a"):
		k, err := strconv.Atoi(strings.TrimSuffix(suffix[1:], "o"))
		if err != nil || k < 1 {
			return // ParseRunName admits only a1o to a99o
		}
		for len(n.ExtraOwners) < k {
			n.ExtraOwners = append(n.ExtraOwners, RunUser{})
		}
		n.ExtraOwners[k-1].Name = name
	}
}

func (r *ResetResult) add(n RunNames, e dialect.Engine) {
	for _, u := range append(n.owners(), n.Runtime) {
		if u.Name == "" {
			continue
		}
		r.Users = append(r.Users, u.Name)
	}
	if e == dialect.Postgres {
		for _, u := range n.owners() {
			if u.Name != "" {
				r.Schemas = append(r.Schemas, u.Name)
			}
		}
	}
	if n.Role != "" {
		r.Roles = append(r.Roles, n.Role)
	}
}

// ListRunNames lists the run names the account can see: users from
// ALL_USERS and the roles it holds from USER_ROLE_PRIVS; an admin adopted as
// ADMIN (AdoptOracleAdminCheck) lists roles from DBA_ROLES.
func (a *oraAdmin) ListRunNames(ctx context.Context) (users, roles []string, err error) {
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	q := oraRunUsersQuery + ` UNION ALL ` + oraRunRolesQuery
	if a.dbaRoles {
		q = oraRunUsersQuery + ` UNION ALL ` + oraDBARolesQuery
	}
	return listRunNames(ctx, a.p, q, true)
}

// ListRunNames lists the run's login roles (users) and other roles.
func (a *pgAdmin) ListRunNames(ctx context.Context) (users, roles []string, err error) {
	a.p.mu.Lock()
	defer a.p.mu.Unlock()
	return listRunNames(ctx, a.p, pgRunRolesQuery, false)
}

// Engine is the admin's engine.
func (a *oraAdmin) Engine() dialect.Engine { return dialect.Oracle }

// Engine is the admin's engine.
func (a *pgAdmin) Engine() dialect.Engine { return dialect.Postgres }
