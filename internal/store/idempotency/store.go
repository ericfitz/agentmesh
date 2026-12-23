// Package idempotency stores idempotency receipts and implements the
// ports.Idempotency seam over them (api-50 to api-52, Task C.5).
//
// A keyed request claims a receipt row in a short transaction of its own, runs
// its mutation in a second transaction whose first statement locks that row,
// and completes the receipt in the same transaction. A refusal that will not
// change on a retry (a Problem) rolls the mutation back and is stored apart,
// fenced by the receipt's attempt. A receipt never holds a response body: only
// ids, a seq, a time, a status and a problem's code with its errors.
package idempotency

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ericfitz/agentmesh/internal/problem"
	"github.com/ericfitz/agentmesh/internal/store"
	"github.com/ericfitz/agentmesh/internal/store/dialect"
	"github.com/ericfitz/agentmesh/internal/store/hook"
	"github.com/ericfitz/agentmesh/internal/store/ports"
)

// TakeoverAfter is how long a receipt may stay in progress before its key is
// free again (api-51). It is not a setting and has nothing to do with the
// retention.
const TakeoverAfter = 60 * time.Second

// ReplayDetail is the detail of a replayed Problem: the schema keeps a
// problem's code and errors, never its text, so a replay says only this.
const ReplayDetail = "The request failed as it did when it was first made."

// closingTimeout bounds the statements that end a request's receipt after its
// mutation transaction has ended. They run on a context that outlives a
// canceled request, so a client that gave up does not leave a receipt behind.
const closingTimeout = 10 * time.Second

const (
	maxKeyBytes       = 128
	maxOperationBytes = 40
)

// The unexported answers Run turns into the caller's errors.
var (
	errTaken      = errors.New("idempotency: the receipt was taken over")
	errProblem    = errors.New("idempotency: rolled back for a problem")
	errBadRequest = errors.New("idempotency: the request names no identity, operation or a key within bounds")
)

// Store keeps receipts for one retention.
type Store struct {
	db        *store.DB
	retention time.Duration
}

var _ ports.Idempotency = (*Store)(nil)

// NewStore returns the receipts store over db. A nil db answers every keyed
// run with ports.ErrNoStore (the server built over no store); with a db the
// retention must be positive.
func NewStore(db *store.DB, retention time.Duration) *Store {
	if db != nil && retention <= 0 {
		panic("idempotency: the retention must be positive")
	}
	return &Store{db: db, retention: retention}
}

// verdict is how a receipt row judges a request.
type verdict int

const (
	// released: completed longer ago than the retention, or in progress for
	// longer than TakeoverAfter. The key is free: operation and hash are not compared.
	released verdict = iota
	// mismatch: another operation or request hash.
	mismatch
	// replay: completed within the retention.
	replay
	// inUse: in progress for TakeoverAfter or less.
	inUse
)

// receipt is a row as read, with both ages already judged by the database clock.
type receipt struct {
	id        int64
	operation string
	hash      string
	attempt   string
	completed bool
	released  bool
	result    ports.IdemResult
}

// identity of the request a row is judged against.
type request struct {
	identityID int64
	operation  string
	key        string
	hash       string // the fingerprint in hex
}

// judge applies the four cases in their order. It is the one judgment of the
// first read and of the locked read of a reclaim.
func judge(rec receipt, operation, hash string) verdict {
	switch {
	case rec.released:
		return released
	case rec.operation != operation || rec.hash != hash:
		return mismatch
	case rec.completed:
		return replay
	}
	return inUse
}

// Run implements ports.Idempotency.
func (s *Store) Run(ctx context.Context, r ports.IdemRequest, authorize func(ctx context.Context) error,
	do func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error)) (ports.IdemResult, bool, error) {
	if err := authorize(ctx); err != nil {
		return ports.IdemResult{}, false, err
	}
	if s.db == nil {
		return ports.IdemResult{}, false, ports.ErrNoStore
	}
	if r.Key == "" {
		return s.runKeyless(ctx, do)
	}
	if r.IdentityID <= 0 || r.Operation == "" || len(r.Operation) > maxOperationBytes || len(r.Key) > maxKeyBytes {
		return ports.IdemResult{}, false, errBadRequest
	}
	req := request{identityID: r.IdentityID, operation: r.Operation, key: r.Key, hash: hex.EncodeToString(r.Fingerprint[:])}

	c, rep, err := s.claim(ctx, req)
	if err != nil {
		return ports.IdemResult{}, false, err
	}
	if rep != nil {
		// The claim may have waited behind another request: decide again on
		// the caller as it is now (api-51).
		if err := authorize(ctx); err != nil {
			return ports.IdemResult{}, false, err
		}
		return *rep, true, nil
	}
	res, err := s.mutate(ctx, c, do)
	return res, false, err
}

// runKeyless runs do in one transaction (step 2): a result without a Problem
// commits; a Problem or an error rolls back.
func (s *Store) runKeyless(ctx context.Context, do func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error)) (ports.IdemResult, bool, error) {
	var res ports.IdemResult
	err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		res = ports.IdemResult{}
		out, derr := do(ctx, tx)
		if derr != nil {
			return derr
		}
		res = out
		if out.Problem != nil {
			return errProblem
		}
		return nil
	})
	if errors.Is(err, errProblem) && !errors.Is(err, store.ErrNotRetried) {
		// The Problem's transaction rolled back. When the rollback failed or
		// the transaction had already ended, the error also wraps
		// ErrNotRetried and that outcome is returned instead.
		return res, false, nil
	}
	if err != nil {
		return ports.IdemResult{}, false, err
	}
	return res, false, nil
}

// claimed is the receipt this request owns.
type claimed struct {
	id      int64
	attempt string
}

// claim is step 3: insert the receipt, or judge the one that is there. It
// returns the receipt now owned, or a stored result to replay. A row that is
// found missing is met once more from the insert; a second time is
// ports.ErrKeyInUse (there is no loop).
func (s *Store) claim(ctx context.Context, req request) (claimed, *ports.IdemResult, error) {
	for pass := 0; pass < 2; pass++ {
		hook.Reach(ctx, "idempotency.before_claim")
		attempt, err := newAttempt()
		if err != nil {
			return claimed{}, nil, err
		}
		id, err := s.insert(ctx, req, attempt)
		if err == nil {
			return claimed{id: id, attempt: attempt}, nil, nil
		}
		if s.db.Class(err) != dialect.UniqueViolation {
			return claimed{}, nil, err
		}

		hook.Reach(ctx, "idempotency.after_conflict")
		rec, found, err := s.readByKey(ctx, req)
		if err != nil {
			return claimed{}, nil, err
		}
		if !found {
			continue
		}
		v := judge(rec, req.operation, req.hash)
		if v == released {
			out, err := s.reclaim(ctx, rec.id, req)
			if err != nil {
				return claimed{}, nil, err
			}
			if out.noRow {
				continue
			}
			if out.reset {
				return claimed{id: rec.id, attempt: out.attempt}, nil, nil
			}
			v, rec = out.verdict, out.rec
		}
		return answer(v, rec)
	}
	return claimed{}, nil, ports.ErrKeyInUse
}

// answer turns a verdict other than released into the request's outcome.
func answer(v verdict, rec receipt) (claimed, *ports.IdemResult, error) {
	switch v {
	case mismatch:
		return claimed{}, nil, ports.ErrKeyMismatch
	case replay:
		res := rec.result
		return claimed{}, &res, nil
	case inUse:
		return claimed{}, nil, ports.ErrKeyInUse
	}
	return claimed{}, nil, errors.New("idempotency: an unreleased receipt was judged released")
}

// insert claims the key in a transaction of its own. A unique violation rolls
// that transaction back (after a failed statement Postgres runs nothing more
// in it) and is returned for the caller to classify.
func (s *Store) insert(ctx context.Context, req request, attempt string) (int64, error) {
	d := s.db.Dialect()
	p := d.Placeholder
	var id int64
	err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		var ierr error
		id, ierr = d.InsertReturningID(ctx, tx,
			"INSERT INTO idem_receipts (identity_id, idem_key, operation, request_hash, attempt, started_at)"+
				" VALUES ("+p(1)+", "+p(2)+", "+p(3)+", "+p(4)+", "+p(5)+", "+d.Now()+")",
			req.identityID, req.key, req.operation, req.hash, attempt)
		return ierr // already described
	})
	return id, err
}

// binder numbers placeholders in the order its values are bound: no
// placeholder is ever reused (go-ora binds positional arguments by occurrence).
type binder struct {
	d    dialect.Dialect
	args []any
}

func (b *binder) bind(v any) string {
	b.args = append(b.args, v)
	return b.d.Placeholder(len(b.args))
}

// columns is the select list of a receipt: both ages are computed by the
// statement, on the database clock. Strict comparisons: a receipt exactly
// TakeoverAfter old is still in progress.
func (s *Store) columns(b *binder) string {
	d := s.d()
	return "id, operation, request_hash, attempt," +
		" CASE WHEN completed_at IS NULL THEN 0 ELSE 1 END," +
		" CASE WHEN completed_at IS NULL THEN" +
		" (CASE WHEN started_at < " + d.NowPlusMillis(b.bind(-TakeoverAfter.Milliseconds())) + " THEN 1 ELSE 0 END)" +
		" ELSE (CASE WHEN completed_at < " + d.NowPlusMillis(b.bind(-s.retention.Milliseconds())) + " THEN 1 ELSE 0 END) END," +
		" http_status, result_id, result_seq, result_ref, result_time, problem_code, errors"
}

func (s *Store) d() dialect.Dialect { return s.db.Dialect() }

type scanner interface{ Scan(dest ...any) error }

func scanReceipt(row scanner) (receipt, error) {
	var (
		rec                     receipt
		completed, rel          int
		status, rid, rseq, rref sql.NullInt64
		rtime                   sql.NullTime
		code, errs              sql.NullString
	)
	if err := row.Scan(&rec.id, &rec.operation, &rec.hash, &rec.attempt, &completed, &rel,
		&status, &rid, &rseq, &rref, &rtime, &code, &errs); err != nil {
		return receipt{}, err
	}
	rec.completed, rec.released = completed == 1, rel == 1
	rec.result = ports.IdemResult{Status: int(status.Int64), ID: rid.Int64, Seq: rseq.Int64, Ref: rref.Int64}
	if rtime.Valid {
		rec.result.Time = rtime.Time.UTC()
	}
	if code.Valid {
		pe, err := storedProblem(code.String, errs.String)
		if err != nil {
			return receipt{}, err
		}
		rec.result.Problem = pe
	}
	return rec, nil
}

// storedProblem rebuilds a replayed Problem from its code and errors. A code
// this server does not know is a damaged row, not an input to accept.
func storedProblem(code, errs string) (*problem.Error, error) {
	known := false
	for _, c := range problem.Codes() {
		if string(c) == code {
			known = true
			break
		}
	}
	if !known {
		return nil, errors.New("idempotency: a receipt holds an unknown problem code")
	}
	pe := problem.New(problem.Code(code), ReplayDetail)
	pe.Retryable = false
	if errs != "" {
		if err := json.Unmarshal([]byte(errs), &pe.Errors); err != nil {
			return nil, errors.New("idempotency: a receipt holds damaged errors")
		}
	}
	return pe, nil
}

// readByKey reads the row for the request's identity and key, without a lock.
func (s *Store) readByKey(ctx context.Context, req request) (receipt, bool, error) {
	b := &binder{d: s.d()}
	cols := s.columns(b)
	where := " WHERE identity_id = " + b.bind(req.identityID) + " AND idem_key = " + b.bind(req.key)
	rec, err := scanReceipt(s.db.SQL().QueryRowContext(ctx, "SELECT "+cols+" FROM idem_receipts"+where, b.args...)) //nolint:gosec // dialect text and placeholders only; values are bound
	if errors.Is(err, sql.ErrNoRows) {
		return receipt{}, false, nil
	}
	if err != nil {
		return receipt{}, false, s.describe("read", err)
	}
	return rec, true, nil
}

// lockRow reads the row by id through ForUpdate and judges nothing: the
// columns, ages included, are the row as it is now.
func (s *Store) lockRow(ctx context.Context, tx *sql.Tx, id int64) (receipt, bool, error) {
	setup, suffix, reset, err := s.d().ForUpdate(store.LockWait)
	if err != nil {
		return receipt{}, false, err
	}
	if setup != "" {
		if _, err := tx.ExecContext(ctx, setup); err != nil {
			return receipt{}, false, s.describe("lock", err)
		}
	}
	b := &binder{d: s.d()}
	cols := s.columns(b)
	where := " WHERE id = " + b.bind(id)
	hook.Reach(ctx, "idempotency.before_reclaim_lock")                                                              // immediately before the locking statement
	rec, serr := scanReceipt(tx.QueryRowContext(ctx, "SELECT "+cols+" FROM idem_receipts"+where+suffix, b.args...)) //nolint:gosec // dialect text and placeholders only; values are bound
	hook.Reach(ctx, "idempotency.after_reclaim_lock")                                                               // the locking statement has returned
	if serr != nil && !errors.Is(serr, sql.ErrNoRows) {
		// On Postgres tx is aborted and the reset would fail too.
		return receipt{}, false, s.describe("lock", serr)
	}
	if reset != "" {
		if _, err := tx.ExecContext(ctx, reset); err != nil {
			return receipt{}, false, s.describe("lock", err)
		}
	}
	return rec, serr == nil, nil
}

func (s *Store) describe(op string, err error) error {
	return s.db.Describe("idempotency: "+op, err)
}

// reclaimOutcome is what a reclaim's locked read found.
type reclaimOutcome struct {
	noRow   bool
	reset   bool   // the row was still released and now belongs to this request
	attempt string // the new attempt, when reset
	verdict verdict
	rec     receipt
}

// reclaim is step 3's second transaction: lock the row by id, judge it again
// by the same four cases (its owner may have finished while this request
// waited for the lock; nothing read before the lock decides anything), and
// reset it to this request only when it is still released.
func (s *Store) reclaim(ctx context.Context, id int64, req request) (reclaimOutcome, error) {
	attempt, err := newAttempt()
	if err != nil {
		return reclaimOutcome{}, err
	}
	hook.Reach(ctx, "idempotency.before_reclaim")
	var out reclaimOutcome
	err = s.db.InTx(ctx, func(tx *sql.Tx) error {
		out = reclaimOutcome{}
		rec, found, lerr := s.lockRow(ctx, tx, id)
		if lerr != nil {
			return lerr
		}
		if !found {
			out.noRow = true
			return nil
		}
		v := judge(rec, req.operation, req.hash)
		if v != released {
			out.verdict, out.rec = v, rec
			return nil
		}
		b := &binder{d: s.d()}
		set := "operation = " + b.bind(req.operation) + ", request_hash = " + b.bind(req.hash) + ", attempt = " + b.bind(attempt) +
			", started_at = " + s.d().Now() + ", completed_at = NULL, http_status = NULL, result_id = NULL, result_seq = NULL," +
			" result_ref = NULL, result_time = NULL, problem_code = NULL, errors = NULL"
		res, uerr := tx.ExecContext(ctx, "UPDATE idem_receipts SET "+set+" WHERE id = "+b.bind(id), b.args...) //nolint:gosec // dialect text and placeholders only; values are bound
		if uerr != nil {
			return s.describe("reclaim", uerr)
		}
		if n, rerr := res.RowsAffected(); rerr != nil || n != 1 {
			return errors.New("idempotency: the reclaim changed no row")
		}
		out.reset, out.attempt = true, attempt
		return nil
	})
	if err != nil {
		if s.db.Class(err) == dialect.LockTimeout {
			// The row's owner is still inside its mutation transaction.
			return reclaimOutcome{}, ports.ErrKeyInUse
		}
		return reclaimOutcome{}, err
	}
	return out, nil
}

// mutate is steps 4 to 8.
func (s *Store) mutate(ctx context.Context, c claimed,
	do func(ctx context.Context, tx *sql.Tx) (ports.IdemResult, error)) (ports.IdemResult, error) {
	hook.Reach(ctx, "idempotency.before_mutation")
	var res ports.IdemResult
	err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		res = ports.IdemResult{}
		if err := s.lockOwn(ctx, tx, c); err != nil {
			return err
		}
		out, derr := do(ctx, tx)
		if derr != nil {
			return derr
		}
		// The answer carries the time the database keeps, so the first
		// answer and a replay agree to the last digit.
		out.Time = storedTime(out.Time)
		res = out
		if out.Problem != nil {
			return errProblem
		}
		n, cerr := s.complete(ctx, tx, c, out)
		if cerr != nil {
			return cerr
		}
		if n != 1 {
			return errTaken
		}
		hook.Reach(ctx, "idempotency.before_commit") // the next statement is the COMMIT
		return nil
	})
	switch {
	case err == nil:
		return res, nil
	case errors.Is(err, errTaken):
		return ports.IdemResult{}, ports.ErrKeyInUse
	case errors.Is(err, store.ErrCommitUnknown):
		// Step 8: the receipt stays as the database has it.
		return ports.IdemResult{}, err
	case errors.Is(err, errProblem) && !errors.Is(err, store.ErrNotRetried):
		return s.storeProblem(ctx, c, res)
	}
	s.drop(ctx, c)
	return ports.IdemResult{}, err
}

// lockOwn is step 4's first statement: lock the request's own receipt, still
// in progress and still this request's. No row is errTaken.
func (s *Store) lockOwn(ctx context.Context, tx *sql.Tx, c claimed) error {
	setup, suffix, reset, err := s.d().ForUpdate(store.LockWait)
	if err != nil {
		return err
	}
	if setup != "" {
		if _, err := tx.ExecContext(ctx, setup); err != nil {
			return s.describe("lock own", err)
		}
	}
	b := &binder{d: s.d()}
	where := " WHERE id = " + b.bind(c.id) + " AND attempt = " + b.bind(c.attempt) + " AND completed_at IS NULL"
	var id int64
	serr := tx.QueryRowContext(ctx, "SELECT id FROM idem_receipts"+where+suffix, b.args...).Scan(&id) //nolint:gosec // dialect text and placeholders only; values are bound
	if serr != nil && !errors.Is(serr, sql.ErrNoRows) {
		return s.describe("lock own", serr)
	}
	if reset != "" {
		if _, err := tx.ExecContext(ctx, reset); err != nil {
			return s.describe("lock own", err)
		}
	}
	if serr != nil {
		return errTaken
	}
	return nil
}

// complete writes the result into the receipt this request owns and reports
// the rows it changed: 1, or 0 when another request took the key over.
func (s *Store) complete(ctx context.Context, q dialect.Execer, c claimed, r ports.IdemResult) (int64, error) {
	d := s.d()
	b := &binder{d: d}
	nul := func(v int64) string {
		if v == 0 {
			return "NULL"
		}
		return b.bind(v)
	}
	set := "completed_at = " + d.Now() + ", http_status = " + nul(int64(r.Status)) + ", result_id = " + nul(r.ID) +
		", result_seq = " + nul(r.Seq) + ", result_ref = " + nul(r.Ref)
	if r.Time.IsZero() {
		set += ", result_time = NULL"
	} else {
		set += ", result_time = " + d.TimeParam(b.bind(storedTime(r.Time)))
	}
	if r.Problem == nil {
		set += ", problem_code = NULL, errors = NULL"
	} else {
		set += ", problem_code = " + b.bind(string(r.Problem.Code))
		if len(r.Problem.Errors) == 0 {
			set += ", errors = NULL"
		} else {
			raw, err := json.Marshal(r.Problem.Errors)
			if err != nil {
				return 0, fmt.Errorf("idempotency: encode errors: %w", err)
			}
			if err := store.CheckText(string(raw)); err != nil {
				return 0, fmt.Errorf("idempotency: the problem's errors cannot be stored: %w", err)
			}
			set += ", errors = " + b.bind(d.Text(string(raw)))
		}
	}
	where := " WHERE id = " + b.bind(c.id) + " AND attempt = " + b.bind(c.attempt) + " AND completed_at IS NULL"
	res, err := q.ExecContext(ctx, "UPDATE idem_receipts SET "+set+where, b.args...) //nolint:gosec // dialect text and placeholders only; values are bound
	if err != nil {
		return 0, s.describe("complete", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, s.describe("complete", err)
	}
	return n, nil
}

// storedTime is a result time as the database keeps it: UTC, to the
// millisecond. The zero time stays zero.
func storedTime(t time.Time) time.Time {
	if t.IsZero() {
		return t
	}
	return t.UTC().Truncate(time.Millisecond)
}

// closing returns the context of a statement that ends the request's receipt.
func closing(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), closingTimeout)
}

// storeProblem is step 6: the mutation has rolled back, and the receipt is
// completed in a transaction of its own, by id and attempt with a row-count
// check (this statement and drop take no ForUpdate first: the mutation
// transaction has ended, and only a reclaim's short reset can hold the row).
// If that fails for certain, the in-progress receipt is deleted, so no client
// holds a final answer that was not stored; if its commit's outcome is unknown
// the receipt is left as the database has it. A request whose session is lost may leave its mutation
// transaction holding the receipt's row lock until the server notices; until
// then a retry answers ports.ErrKeyInUse and nothing runs twice.
func (s *Store) storeProblem(ctx context.Context, c claimed, res ports.IdemResult) (ports.IdemResult, error) {
	if !storable(res.Problem) {
		// Only the codes of storedCodes are kept (api-52); any other is returned
		// as an error and the receipt deleted, so the next call runs again.
		s.drop(ctx, c)
		return ports.IdemResult{}, res.Problem
	}
	cctx, cancel := closing(ctx)
	defer cancel()
	var n int64
	err := s.db.InTx(cctx, func(tx *sql.Tx) error {
		var cerr error
		n, cerr = s.complete(cctx, tx, c, res)
		if cerr != nil {
			return cerr
		}
		hook.Reach(cctx, "idempotency.before_problem_commit") // the next statement is the COMMIT
		return nil
	})
	if err != nil {
		if errors.Is(err, store.ErrCommitUnknown) {
			// As in mutate's step 8: the commit may have landed, and then the
			// receipt holds a final answer that a retry must replay. Deleting
			// it could discard that answer and run the mutation twice. A
			// commit that did not land leaves the receipt in progress, which
			// step 3 releases after TakeoverAfter.
			return ports.IdemResult{}, err
		}
		// A definite failure: the completing statement did not commit, so the
		// receipt is still in progress. Delete only a receipt that is.
		s.drop(ctx, c)
		return ports.IdemResult{}, err
	}
	if n != 1 {
		return ports.IdemResult{}, ports.ErrKeyInUse
	}
	return res, nil
}

// storedCodes are the codes of a Problem that api-52 keeps for a replay. Every
// other code stores nothing: a stored answer outlives its cause, and these five
// describe the request itself, which a retry with the same body answers the same
// way. unauthenticated and forbidden would outlive the access change that caused
// them; not_found also answers for a hidden object (access-01), so a retry must
// see what a fresh request sees (ADR 0005 Decision 32); session_lapsed,
// rate_limited, internal and unavailable describe a moment, and not_implemented
// a build. A new code is not stored until it is added here.
var storedCodes = []problem.Code{
	problem.ValidationFailed, problem.Conflict, problem.Replaced,
	problem.PayloadTooLarge, problem.InspectionRejected,
}

// storable reports whether a Problem may be kept for a replay: one of
// storedCodes, and not a failure a retry can cure.
func storable(p *problem.Error) bool {
	return !p.Retryable && slices.Contains(storedCodes, p.Code)
}

// drop is step 7: delete the receipt by id and attempt, only while it is
// still in progress, in a transaction of its own so a retry runs again. A
// completed receipt is never deleted here: it holds an answer a retry replays.
// A delete that fails leaves an in-progress receipt, which step 3 releases
// after TakeoverAfter.
func (s *Store) drop(ctx context.Context, c claimed) {
	cctx, cancel := closing(ctx)
	defer cancel()
	_ = s.db.InTx(cctx, func(tx *sql.Tx) error {
		b := &binder{d: s.d()}
		q := "DELETE FROM idem_receipts WHERE id = " + b.bind(c.id) + " AND attempt = " + b.bind(c.attempt) + " AND completed_at IS NULL" //nolint:gosec // dialect placeholders only; values are bound
		_, err := tx.ExecContext(cctx, q, b.args...)                                                                                      //nolint:gosec // dialect text and placeholders only; values are bound
		return err
	})
}

// newAttempt is a fresh random owner value: 16 bytes in hex (32 characters).
func newAttempt() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("idempotency: random attempt: %w", err)
	}
	return hex.EncodeToString(raw[:]), nil
}
