package server

import (
	"context"

	ab2bus "github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/gen"
)

func optInt64(n int64) *int64 {
	if n == 0 {
		return nil
	}
	return &n
}

func optInts(s []int64) *[]int64 {
	if s == nil {
		return nil
	}
	return &s
}

func taskToGen(t ab2bus.Task) gen.Task {
	out := gen.Task{
		Id: t.ID, Channel: t.Channel, Revision: t.Revision, Subject: t.Subject,
		Description: optStr(t.Description), Status: gen.TaskStatus(t.Status), Owner: optStr(t.Owner),
		Parent: optInt64(t.Parent), Rank: t.Rank, BlockedBy: optInts(t.BlockedBy),
		LeasedUntil: optInt64(t.LeasedUntil), Blocked: t.Blocked,
		ReclaimedFrom: optStr(t.ReclaimedFrom), ReclaimedAt: optInt64(t.ReclaimedAt),
		OpenBlockers: optInts(t.OpenBlockers), UpdatedAt: t.UpdatedAt, UpdatedBy: t.UpdatedBy,
	}
	if t.Metadata != nil {
		md := t.Metadata
		out.Metadata = &md
	}
	return out
}

func taskResultToGen(r ab2bus.TaskUpdateResult) gen.TaskUpdateResult {
	out := gen.TaskUpdateResult{Task: taskToGen(r.Task), Replaced: r.Replaced}
	if r.Deleted {
		d := true
		out.Deleted = &d
	}
	return out
}

// CreateTask maps the request to tasks.Service.Create.
func (a *api) CreateTask(ctx context.Context, r gen.CreateTaskRequestObject) (gen.CreateTaskResponseObject, error) {
	in, err := createTaskInput(r)
	if err != nil {
		return nil, err
	}
	t, err := a.tasks.Create(ctx, IdentityFrom(ctx), in)
	if err != nil {
		return nil, err
	}
	return gen.CreateTask201JSONResponse(taskToGen(t)), nil
}

// createTaskInput reads the request; the body is required.
func createTaskInput(r gen.CreateTaskRequestObject) (ab2bus.TaskCreateInput, error) {
	if r.Body == nil {
		return ab2bus.TaskCreateInput{}, ab2bus.Errorf(ab2bus.CodeValidation, false, "the request body is required")
	}
	b := r.Body
	return ab2bus.TaskCreateInput{
		Channel: r.Channel, Subject: b.Subject, Description: derefOr(b.Description),
		Parent: derefOr(b.Parent), Before: derefOr(b.Before), After: derefOr(b.After),
		BlockedBy: derefOr(b.BlockedBy), Metadata: derefOr(b.Metadata),
		IdempotencyKey: idemKey(r.Params.IdempotencyKey),
	}, nil
}

func (a *api) ListTasks(ctx context.Context, r gen.ListTasksRequestObject) (gen.ListTasksResponseObject, error) {
	ts, err := a.tasks.List(ctx, IdentityFrom(ctx), listTasksInput(r))
	if err != nil {
		return nil, err
	}
	out := make(gen.ListTasks200JSONResponse, len(ts))
	for i, s := range ts {
		out[i] = taskSummaryToGen(s)
	}
	return out, nil
}

// listTasksInput reads the path and the query; an absent filter is "".
func listTasksInput(r gen.ListTasksRequestObject) ab2bus.TaskListInput {
	return ab2bus.TaskListInput{
		Channel: r.Channel, Status: string(derefOr(r.Params.Status)), Owner: derefOr(r.Params.Owner),
	}
}

func taskSummaryToGen(s ab2bus.TaskSummary) gen.TaskSummary {
	g := gen.TaskSummary{
		Id: s.ID, Subject: s.Subject, Status: gen.TaskStatus(s.Status), Owner: optStr(s.Owner),
		Parent: optInt64(s.Parent), Depth: s.Depth, OpenBlockers: optInts(s.OpenBlockers),
		LeasedUntil: optInt64(s.LeasedUntil), ReclaimedFrom: optStr(s.ReclaimedFrom),
		ReclaimedAt: optInt64(s.ReclaimedAt),
	}
	if s.HasDetails {
		h := true
		g.HasDetails = &h
	}
	return g
}

func (a *api) GetTask(ctx context.Context, r gen.GetTaskRequestObject) (gen.GetTaskResponseObject, error) {
	t, err := a.tasks.Get(ctx, IdentityFrom(ctx), r.Id)
	if err != nil {
		return nil, err
	}
	return gen.GetTask200JSONResponse(taskToGen(t)), nil
}

// UpdateTask maps the request to tasks.Service.Update.
func (a *api) UpdateTask(ctx context.Context, r gen.UpdateTaskRequestObject) (gen.UpdateTaskResponseObject, error) {
	p, err := updateTaskInput(r)
	if err != nil {
		return nil, err
	}
	res, err := a.tasks.Update(ctx, IdentityFrom(ctx), p)
	if err != nil {
		return nil, err
	}
	return gen.UpdateTask200JSONResponse(taskResultToGen(res)), nil
}

// patchStatus converts the wire status of a patch; nil stays nil.
func patchStatus(g *gen.TaskStatus) *string {
	if g == nil {
		return nil
	}
	s := string(*g)
	return &s
}

// updateTaskInput reads the request; the body is required. A nil pointer
// member leaves the field unchanged.
func updateTaskInput(r gen.UpdateTaskRequestObject) (ab2bus.TaskPatch, error) {
	if r.Body == nil {
		return ab2bus.TaskPatch{}, ab2bus.Errorf(ab2bus.CodeValidation, false, "the request body is required")
	}
	b := r.Body
	return ab2bus.TaskPatch{
		ID: r.Id, Status: patchStatus(b.Status), Owner: b.Owner, Subject: b.Subject, Description: b.Description,
		Parent: b.Parent, Before: derefOr(b.Before), After: derefOr(b.After),
		AddBlockedBy: derefOr(b.AddBlockedBy), RemoveBlockedBy: derefOr(b.RemoveBlockedBy),
		LeasedUntil: b.LeasedUntil, Metadata: derefOr(b.Metadata),
		Delete:         derefOr(b.Delete),
		IdempotencyKey: idemKey(r.Params.IdempotencyKey),
	}, nil
}

// ClaimTask maps the request to tasks.Service.Claim; the body is optional.
func (a *api) ClaimTask(ctx context.Context, r gen.ClaimTaskRequestObject) (gen.ClaimTaskResponseObject, error) {
	res, err := a.tasks.Claim(ctx, IdentityFrom(ctx), claimTaskInput(r))
	if err != nil {
		return nil, err
	}
	return gen.ClaimTask200JSONResponse(taskResultToGen(res)), nil
}

// claimTaskInput reads the request; an absent body or lease is 0.
func claimTaskInput(r gen.ClaimTaskRequestObject) ab2bus.TaskClaimInput {
	in := ab2bus.TaskClaimInput{ID: r.Id, IdempotencyKey: idemKey(r.Params.IdempotencyKey)}
	if r.Body != nil {
		in.LeasedUntil = derefOr(r.Body.LeasedUntil)
	}
	return in
}

// ReleaseTask maps the request to tasks.Service.Release.
func (a *api) ReleaseTask(ctx context.Context, r gen.ReleaseTaskRequestObject) (gen.ReleaseTaskResponseObject, error) {
	res, err := a.tasks.Release(ctx, IdentityFrom(ctx), releaseTaskInput(r))
	if err != nil {
		return nil, err
	}
	return gen.ReleaseTask200JSONResponse(taskResultToGen(res)), nil
}

// releaseTaskInput reads the path and the Idempotency-Key header.
func releaseTaskInput(r gen.ReleaseTaskRequestObject) ab2bus.TaskReleaseInput {
	return ab2bus.TaskReleaseInput{ID: r.Id, IdempotencyKey: idemKey(r.Params.IdempotencyKey)}
}
