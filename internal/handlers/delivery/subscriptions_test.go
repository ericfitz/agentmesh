package delivery

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"testing"

	"github.com/ericfitz/agentmesh/internal/access"
	"github.com/ericfitz/agentmesh/internal/handlers/kit"
	"github.com/ericfitz/agentmesh/internal/problem"
	storedelivery "github.com/ericfitz/agentmesh/internal/store/delivery"
	"github.com/ericfitz/agentmesh/internal/store/ports"
	"github.com/ericfitz/agentmesh/internal/store/ports/portstest"
)

func TestUnsubscribe_AuthorizeAndProblem(t *testing.T) {
	ctx := t.Context()
	var p access.Principal
	var refusal error
	checkChannel := func(context.Context) error { return refusal }
	session := "5"
	sessions := &portstest.Sessions{}
	idem := &portstest.Idem{Replay: true, Result: ports.IdemResult{Status: http.StatusNoContent}}
	h := New(kit.Deps{Idem: idem, Sessions: sessions}, Stores{})
	calls := 0
	do := func(context.Context, *sql.Tx) (ports.IdemResult, error) {
		calls++
		return ports.IdemResult{}, storedelivery.ErrOwnInbox
	}
	check := func(code problem.Code) {
		t.Helper()
		_, err := h.runSubscription(ctx, &p, "unsubscribe", &session, checkChannel, do)
		if prob, ok := errors.AsType[*problem.Error](err); !ok || prob.Code != code || calls != 0 {
			t.Fatalf("replay refusal: %v, calls %d", err, calls)
		}
	}
	sessions.Err = ports.ErrSessionLapsed
	check(problem.SessionLapsed)
	sessions.Err = nil
	refusal = problem.New(problem.NotFound, "The object was not found.")
	check(problem.NotFound)
	refusal = nil
	idem.Replay = false
	res, err := h.runSubscription(ctx, &p, "unsubscribe", &session, checkChannel, do)
	if err != nil || calls != 1 || res.Problem == nil || res.Problem.Code != problem.Conflict || res.Problem.Retryable {
		t.Fatalf("own inbox: %+v, %v, calls %d", res, err, calls)
	}
	if len(idem.Requests) != 3 || len(sessions.Resolve) != 2 {
		t.Fatalf("unexpected authorizations: %+v %+v", idem.Requests, sessions.Resolve)
	}
}
