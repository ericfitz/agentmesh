package ports_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

func TestNoIdempotency_RefusesKey(t *testing.T) {
	authorized, did := false, false
	n := ports.NoIdempotency{} // no database: a key is refused before any use of it
	_, replayed, err := n.Run(context.Background(),
		ports.IdemRequest{IdentityID: 1, Operation: "send_message", Key: "k"},
		func(context.Context) error { authorized = true; return nil },
		func(context.Context, *sql.Tx) (ports.IdemResult, error) {
			did = true
			return ports.IdemResult{}, nil
		})
	var pe *problem.Error
	if !errors.As(err, &pe) || pe.Code != problem.NotImplemented {
		t.Fatalf("err = %v, want not_implemented", err)
	}
	if want := "Idempotency-Key"; !strings.Contains(pe.Detail, want) {
		t.Errorf("detail %q does not name %s", pe.Detail, want)
	}
	if replayed || did || !authorized {
		t.Errorf("replayed %v, do ran %v, authorized %v: want false, false, true", replayed, did, authorized)
	}
}

func TestNoIdempotency_AuthorizeErrorStopsBeforeDo(t *testing.T) {
	boom := errors.New("denied")
	n := ports.NoIdempotency{}
	_, _, err := n.Run(context.Background(), ports.IdemRequest{Operation: "x"},
		func(context.Context) error { return boom },
		func(context.Context, *sql.Tx) (ports.IdemResult, error) {
			t.Error("do ran")
			return ports.IdemResult{}, nil
		})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the authorize error", err)
	}
}

func TestNoSessions_NotFound(t *testing.T) {
	v, err := ports.NoSessions{}.ResolveSession(context.Background(), 7, "s")
	if !errors.Is(err, ports.ErrSessionNotFound) {
		t.Fatalf("err = %v, want ErrSessionNotFound", err)
	}
	if v.ID() != 0 {
		t.Errorf("view %+v, want the zero view", v)
	}
}

func TestNoIdempotency_AuthorizeBeforeKeyRefusal(t *testing.T) {
	boom := errors.New("denied")
	_, _, err := ports.NoIdempotency{}.Run(context.Background(), ports.IdemRequest{Operation: "x", Key: "k"},
		func(context.Context) error { return boom },
		func(context.Context, *sql.Tx) (ports.IdemResult, error) {
			t.Error("do ran")
			return ports.IdemResult{}, nil
		})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the authorize error before the key refusal", err)
	}
}

func TestNoIdempotency_NilDB(t *testing.T) {
	_, _, err := ports.NoIdempotency{}.Run(context.Background(), ports.IdemRequest{Operation: "x"},
		func(context.Context) error { return nil },
		func(context.Context, *sql.Tx) (ports.IdemResult, error) {
			t.Error("do ran")
			return ports.IdemResult{}, nil
		})
	if !errors.Is(err, ports.ErrNoStore) {
		t.Fatalf("err = %v, want ErrNoStore", err)
	}
}
