package cleanup

import (
	"context"
	"fmt"

	"github.com/loomx-ai/steward/internal/core/asset"
	"github.com/loomx-ai/steward/internal/core/execution"
	"github.com/loomx-ai/steward/internal/core/plan"
	"github.com/loomx-ai/steward/internal/persistence"
)

type continuationState struct {
	actions                   map[string]execution.ActionAttempt
	inferredDependencyCount   int
	recoveredBlockedExecution bool
}

// Preview and submission must use the same graph, recovery rules and authorization.
func (s *Service) prepareContinuation(ctx context.Context, repositories persistence.Repositories, aggregate *persistence.CleanupTaskAggregate, attempt execution.ExecutionAttempt, actor string) (continuationState, error) {
	var state continuationState
	if err := ensureInventoryReconciled(ctx, repositories.Inventory(), []asset.ConnectionID{aggregate.Task.ConnectionID}); err != nil {
		return state, err
	}
	if err := ensureContinuationGraphFresh(ctx, repositories, aggregate.Task); err != nil {
		return state, err
	}
	relationships, err := repositories.Graph().ListRelationshipsByAssetIDs(
		ctx,
		aggregate.Task.ResolvedAssetIDs,
	)
	if err != nil {
		return state, err
	}
	// Tasks created before created-from relationships participated in
	// deletion ordering have immutable step IDs but may be missing the
	// safety edge. Preserve those IDs while backfilling the edge so both
	// execution and the UI represent the dependent resource as waiting.
	aggregate.Steps, state.inferredDependencyCount = appendCreatedFromTaskDependencies(
		aggregate.Steps,
		relationships,
	)
	actions, err := repositories.Executions().ListActions(ctx, attempt.ID)
	if err != nil {
		return state, err
	}
	state.actions = make(map[string]execution.ActionAttempt, len(actions))
	for _, action := range actions {
		state.actions[action.CleanupTaskStepID] = action
	}
	failed := aggregate.Task.Status == plan.StatusFailed && attempt.Status == execution.ExecutionFailed
	partial := aggregate.Task.Status == plan.StatusPartial && attempt.Status == execution.ExecutionPartial
	if !failed && !partial {
		if aggregate.Task.Status == plan.StatusExecuting &&
			attempt.Status == execution.ExecutionRunning {
			settled, failed := cleanupStepsSettled(aggregate.Steps, state.actions, nil)
			state.recoveredBlockedExecution = settled && failed
		}
		if !state.recoveredBlockedExecution {
			return state, fmt.Errorf("%w: cleanup task %q is not failed: task=%s execution=%s", ErrExecutionNotContinuable, aggregate.Task.ID, aggregate.Task.Status, attempt.Status)
		}
	}
	if err := s.executionAuthorizer.AuthorizeExecution(ctx, actor, plannedExecutionAssetIDs(*aggregate)); err != nil {
		return state, err
	}
	return state, nil
}

type SkipFailedPreview struct {
	Version           string          `json:"version"`
	FailedAssetIDs    []asset.AssetID `json:"failed_asset_ids"`
	ResumableAssetIDs []asset.AssetID `json:"resumable_asset_ids"`
	BlockedAssetIDs   []asset.AssetID `json:"blocked_asset_ids"`
	steps             map[plan.StepID]bool
}

func (s *Service) PreviewSkipFailed(ctx context.Context, connectionID asset.ConnectionID, taskID plan.CleanupTaskID, actor string) (SkipFailedPreview, error) {
	aggregate, attempt, err := latestCleanupExecution(ctx, s.repositories, connectionID, taskID, ErrExecutionNotContinuable)
	if err != nil {
		return SkipFailedPreview{}, err
	}
	state, err := s.prepareContinuation(ctx, s.repositories, &aggregate, attempt, actor)
	if err != nil {
		return SkipFailedPreview{}, err
	}
	return previewSkipFailed(aggregate, attempt, state.actions)
}

func previewSkipFailed(aggregate persistence.CleanupTaskAggregate, attempt execution.ExecutionAttempt, actions map[string]execution.ActionAttempt) (SkipFailedPreview, error) {
	preview := SkipFailedPreview{
		FailedAssetIDs:    []asset.AssetID{},
		ResumableAssetIDs: []asset.AssetID{},
		BlockedAssetIDs:   []asset.AssetID{},
		steps:             make(map[plan.StepID]bool),
	}
	blocked := blockedCleanupSteps(aggregate.Steps, actions, true)
	seen := make(map[asset.AssetID]bool)
	for _, step := range aggregate.Steps {
		seen[step.AssetID] = true
		action := actions[string(step.ID)]
		switch {
		case action.Status == execution.ActionFailed:
			preview.FailedAssetIDs = append(preview.FailedAssetIDs, step.AssetID)
		case action.Status == execution.ActionSucceeded || action.Status == execution.ActionSkipped:
			continue
		case blocked[step.ID]:
			preview.BlockedAssetIDs = append(preview.BlockedAssetIDs, step.AssetID)
		case action.Status == "" || (action.Status == execution.ActionPending && action.ResumeStatus == ""):
			preview.steps[step.ID] = true
			preview.ResumableAssetIDs = append(preview.ResumableAssetIDs, step.AssetID)
		default:
			// An existing provider operation cannot be treated as unstarted.
			return SkipFailedPreview{}, ErrExecutionNotContinuable
		}
	}
	// A delegated child without its own step follows its controller. Include
	// it in the review count, never enqueue a separate delete for it.
	for _, item := range aggregate.ImpactItems {
		if seen[item.AssetID] || item.Expected != plan.ExpectedDelegatedDelete ||
			(item.Result != "" && item.Result != plan.ImpactCleanupFailed) {
			continue
		}
		seen[item.AssetID] = true
		if preview.steps[item.DelegatedTo] {
			preview.ResumableAssetIDs = append(preview.ResumableAssetIDs, item.AssetID)
		} else if blocked[item.DelegatedTo] {
			preview.BlockedAssetIDs = append(preview.BlockedAssetIDs, item.AssetID)
		}
	}
	version, err := digestValue([]any{attempt.ID, attempt.ContinueCount, aggregate.Task.SnapshotHash, preview})
	preview.Version = version
	return preview, err
}

// Follow reverse edges through every level, including pre-existing pending
// actions. A retained prerequisite is also unavailable when we skip retries.
func blockedCleanupSteps(steps []plan.CleanupTaskStep, actions map[string]execution.ActionAttempt, includeSkipped bool) map[plan.StepID]bool {
	dependents := make(map[plan.StepID][]plan.StepID, len(steps))
	blocked := make(map[plan.StepID]bool)
	var queue []plan.StepID
	for _, step := range steps {
		for _, dep := range step.DependsOn {
			dependents[dep] = append(dependents[dep], step.ID)
		}
		status := actions[string(step.ID)].Status
		if status == execution.ActionFailed || includeSkipped && status == execution.ActionSkipped {
			blocked[step.ID] = true
			queue = append(queue, step.ID)
		}
	}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		for _, child := range dependents[id] {
			if !blocked[child] {
				blocked[child] = true
				queue = append(queue, child)
			}
		}
	}
	return blocked
}
