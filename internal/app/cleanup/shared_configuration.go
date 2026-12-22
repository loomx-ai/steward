package cleanup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/loomx-ai/steward/internal/core/asset"
	"github.com/loomx-ai/steward/internal/core/execution"
	"github.com/loomx-ai/steward/internal/core/plan"
	"github.com/loomx-ai/steward/internal/persistence"
	"github.com/loomx-ai/steward/internal/provider/contracts"
)

const routerMutationScope = "gcp_router_mutation_scope"

func solveCleanupPlan(input plan.Input) (plan.Result, error) {
	result, err := plan.Solve(input)
	if err != nil {
		return result, err
	}
	// Keep the solver's reviewable cycle blocker rather than turn it into a transport error.
	for _, blocker := range result.Blockers {
		if blocker.Code == plan.BlockDependencyCycle {
			return result, nil
		}
	}
	scopes := map[asset.AssetID]string{}
	for _, value := range input.Assets {
		scope, err := routerScope(value.Identity)
		if err != nil {
			return result, err
		}
		scopes[value.ID] = scope
	}
	result.Steps, err = serializeRouterSteps(result.Steps, scopes)
	if err != nil {
		return result, err
	}
	planESDisconnects(input, &result)
	return result, nil
}

// Reviewed snapshots identify the shared configurations a step reserves.
type mutationScopes struct {
	routers map[asset.AssetID]string
	apps    map[asset.AssetID]bool
}

func taskMutationScopes(task persistence.CleanupTaskAggregate) (*mutationScopes, error) {
	result := &mutationScopes{routers: map[asset.AssetID]string{}, apps: map[asset.AssetID]bool{}}
	for _, step := range task.Steps {
		if step.Action != "delete" {
			continue
		}
		raw, exists := step.Evidence[plan.EvidencePlannedAsset]
		if !exists {
			return nil, fmt.Errorf("reviewed cleanup asset snapshot is missing")
		}
		encoded, err := json.Marshal(raw)
		if err != nil {
			return nil, err
		}
		var value asset.Asset
		if err := json.Unmarshal(encoded, &value); err != nil {
			return nil, err
		}
		if value.ID == "" || value.ID != step.AssetID {
			return nil, fmt.Errorf("reviewed cleanup asset identity is missing or changed")
		}
		scope, err := routerScope(value.Identity)
		if err != nil {
			return nil, err
		}
		if scope != "" && value.Identity.ConnectionID != task.Task.ConnectionID {
			return nil, fmt.Errorf("reviewed Router mutation identity changed")
		}
		result.routers[step.AssetID] = scope
		if value.Identity.NativeType == esServerlessApp {
			result.apps[step.AssetID] = true
		}
		for _, ref := range step.DisconnectAccess {
			result.apps[ref.AppAssetID] = true
		}
	}
	return result, nil
}

// Call under the connection row lock in the execution creation/resume transaction.
// A paused run can retain an outstanding cloud operation, so it still owns scope.
func (s *Service) guardSharedConfiguration(ctx context.Context, repositories persistence.Repositories, aggregate persistence.CleanupTaskAggregate, continuing execution.ExecutionID) error {
	registry, _ := s.bundles.(ProviderActionRegistry)
	return guardSharedConfiguration(ctx, repositories, aggregate, registry, continuing)
}

func guardSharedConfiguration(ctx context.Context, repositories persistence.Repositories, aggregate persistence.CleanupTaskAggregate, registry ProviderActionRegistry, continuing execution.ExecutionID) error {
	selected, err := taskMutationScopes(aggregate)
	if err != nil {
		return err
	}
	scopes := map[string]bool{}
	for _, scope := range selected.routers {
		if scope != "" {
			scopes[scope] = true
		}
	}
	if len(scopes) == 0 && len(selected.apps) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	options := persistence.ListOptions{ConnectionID: aggregate.Task.ConnectionID, Limit: 500, ExcludeStatuses: []string{string(execution.ExecutionSucceeded)}}
	tasks := map[string]persistence.CleanupTaskAggregate{}
	for {
		page, err := repositories.Executions().ListExecutions(ctx, options)
		if err != nil {
			return err
		}
		for _, attempt := range page.Items {
			if attempt.ID == continuing && attempt.CleanupTaskID == string(aggregate.Task.ID) || attempt.Status == execution.ExecutionSucceeded {
				continue
			}
			active := attempt.Status != execution.ExecutionFailed && attempt.Status != execution.ExecutionPartial && attempt.Status != execution.ExecutionCanceled
			if !active && len(scopes) == 0 {
				continue
			}
			other, read := tasks[attempt.CleanupTaskID]
			if !read {
				other, err = repositories.CleanupTasks().GetTask(ctx, plan.CleanupTaskID(attempt.CleanupTaskID))
				if err != nil {
					return err
				}
				tasks[attempt.CleanupTaskID] = other
			}
			otherScopes, err := taskMutationScopes(other)
			if err != nil {
				return fmt.Errorf("%w: cannot identify previous shared provider updates: %w", persistence.ErrConflict, err)
			}
			if active {
				for id := range otherScopes.apps {
					if selected.apps[id] {
						return fmt.Errorf("%w: another cleanup execution is updating the same Elasticsearch Serverless application", persistence.ErrConflict)
					}
				}
			}
			var state *sharedExecutionState
			for _, step := range other.Steps {
				scope := otherScopes.routers[step.AssetID]
				if !scopes[scope] {
					continue
				}
				if state == nil {
					if state, err = lockSharedExecution(ctx, repositories, attempt.ID); err != nil {
						return fmt.Errorf("%w: cannot verify previous shared provider update: %w", persistence.ErrConflict, err)
					}
				}
				settled, err := settleSharedConfiguration(ctx, repositories, other, state, step, registry)
				if err != nil {
					return fmt.Errorf("%w: cannot verify previous shared provider update: %w", persistence.ErrConflict, err)
				}
				if !settled {
					return fmt.Errorf("%w: another cleanup execution has an unresolved update in this provider mutation scope", persistence.ErrConflict)
				}
			}
		}
		if page.NextCursor == "" {
			return nil
		}
		options.Cursor = page.NextCursor
	}
}

// sharedExecutionState is what every step of one locked execution settles
// against, read once instead of once per step.
type sharedExecutionState struct {
	attempt  execution.ExecutionAttempt
	actions  []execution.ActionAttempt
	jobs     []execution.Job
	jobsRead bool
}

// The connection lock serializes new work; the execution lock prevents a fresh
// intent racing this terminal-state inspection.
func lockSharedExecution(ctx context.Context, repositories persistence.Repositories, id execution.ExecutionID) (*sharedExecutionState, error) {
	if err := repositories.Executions().LockExecution(ctx, id); err != nil {
		return nil, err
	}
	attempt, err := repositories.Executions().GetExecution(ctx, id)
	if err != nil {
		return nil, err
	}
	actions, err := repositories.Executions().ListActions(ctx, id)
	if err != nil {
		return nil, err
	}
	return &sharedExecutionState{attempt: attempt, actions: actions}, nil
}

// A still-runnable worker job prevents recovery, even when its lease has
// expired. Settling only ever rewrites the step's own action, which no other
// step reads.
func settleSharedConfiguration(ctx context.Context, repositories persistence.Repositories, task persistence.CleanupTaskAggregate, state *sharedExecutionState, step plan.CleanupTaskStep, registry ProviderActionRegistry) (bool, error) {
	attempt, actions := state.attempt, state.actions
	var selected *execution.ActionAttempt
	for i := range actions {
		if actions[i].CleanupTaskStepID == string(step.ID) {
			if selected != nil {
				return false, fmt.Errorf("ambiguous action history")
			}
			selected = &actions[i]
		}
	}
	if selected != nil && selected.Status == execution.ActionSucceeded {
		return true, nil
	}
	if attempt.Status != execution.ExecutionFailed && attempt.Status != execution.ExecutionPartial && attempt.Status != execution.ExecutionCanceled {
		return false, nil
	}
	if !state.jobsRead {
		jobs, err := repositories.Jobs().ListJobsByAggregate(ctx, "cleanup_task", string(task.Task.ID))
		if err != nil {
			return false, err
		}
		state.jobs, state.jobsRead = jobs, true
	}
	for _, job := range state.jobs {
		if payloadString(job.Payload, "execution_id") != string(attempt.ID) {
			continue
		}
		if job.Status != execution.JobSucceeded && job.Status != execution.JobFailed && job.Status != execution.JobCanceled {
			return false, nil
		}
	}
	if selected == nil {
		return true, nil
	} // A worker must persist intent before invoking.
	action := *selected
	if action.Status == execution.ActionIntentPersisted && action.ResumeStatus == "" && action.FailedFrom == "" && action.ProviderRequestID == "" && len(action.PreflightEvidence) == 0 && action.ProviderOperationID == "" && len(action.ProviderResult) == 0 {
		return true, nil
	}
	digest, err := sharedMutationDigest(attempt, step, action, task)
	if err != nil {
		return false, err
	}
	if proof := action.MutationSettlement; proof != nil && proof.Digest == digest && proof.Operation != "" {
		return true, nil
	}
	if registry == nil {
		return false, nil
	}
	if _, ok := step.Evidence[plan.EvidencePlannedAsset]; !ok {
		return false, fmt.Errorf("mutation recovery requires the reviewed asset snapshot")
	}
	live, err := repositories.Inventory().GetAsset(ctx, step.AssetID)
	if err != nil {
		return false, err
	}
	reviewed, err := plan.PlannedAsset(step.Evidence, live)
	if err != nil {
		return false, err
	}
	if reviewed.Identity.ConnectionID != attempt.ConnectionID || reviewed.Identity.Provider != asset.ProviderGCP {
		return false, fmt.Errorf("mutation recovery identity changed")
	}
	// Each driver must prove every possible phase; Router requests also bind child review.
	if reviewed.Identity.NativeType != "monitoring.googleapis.com/UptimeCheckConfig" && reviewed.Identity.NativeType != "compute.googleapis.com/Router" && reviewed.Identity.NativeType != "compute.googleapis.com/RouterNat" && reviewed.Identity.NativeType != "compute.googleapis.com/RoutePolicy" && reviewed.Identity.NativeType != "compute.googleapis.com/NamedSet" && reviewed.Identity.NativeType != "monitoring.googleapis.com/Dashboard" && reviewed.Identity.NativeType != "monitoring.googleapis.com/Group" && reviewed.Identity.NativeType != "monitoring.googleapis.com/AlertPolicy" && reviewed.Identity.NativeType != "monitoring.googleapis.com/NotificationChannel" && reviewed.Identity.NativeType != "billingbudgets.googleapis.com/Budget" {
		return false, nil
	}
	// ponytail: retain the database locks during rare recovery reads so a second
	// execution cannot race settlement; cap lock duration rather than add a queue.
	driver, err := registry.ResolveAction(ctx, attempt.ConnectionID, reviewed)
	if err != nil {
		return false, err
	}
	reader, ok := driver.(contracts.MutationSettlementReader)
	if !ok {
		return false, nil
	}
	request := contracts.ActionRequest{Asset: reviewed, Action: step.Action, Parameters: cloneRequest(step.RequestOptions), IdempotencyKey: resumedProviderIdempotencyKey(attempt, action)}
	if reviewed.Identity.NativeType == "monitoring.googleapis.com/UptimeCheckConfig" || reviewed.Identity.NativeType == "compute.googleapis.com/Router" || reviewed.Identity.NativeType == "monitoring.googleapis.com/NotificationChannel" || reviewed.Identity.NativeType == "monitoring.googleapis.com/Group" || reviewed.Identity.NativeType == "monitoring.googleapis.com/AlertPolicy" {
		if err := routerRecoveryImpacts(ctx, repositories, task, step, &request); err != nil {
			return false, err
		}
	}

	result := contracts.ActionResult{ProviderRequestID: action.ProviderRequestID, ProviderOperationID: action.ProviderOperationID, Data: cloneRequest(action.ProviderResult)}
	settlement, err := reader.MutationSettled(ctx, request, result)
	if err != nil {
		return false, err
	}
	if !settlement.Settled || settlement.Operation == "" {
		return false, nil
	}
	action.MutationSettlement = &execution.MutationSettlementProof{Digest: digest, Operation: settlement.Operation, VerifiedAt: time.Now().UTC()}
	// Keep the original action status, receipt, timestamps and deletion outcome.
	// Any subsequent worker update changes the digest and invalidates this proof.
	if err := repositories.Executions().UpdateAction(ctx, action); err != nil {
		return false, err
	}
	return true, nil
}

func sharedMutationDigest(attempt execution.ExecutionAttempt, step plan.CleanupTaskStep, action execution.ActionAttempt, task persistence.CleanupTaskAggregate) (string, error) {
	action.MutationSettlement = nil
	var lifecycle any
	raw, err := json.Marshal(step.Evidence[plan.EvidencePlannedAsset])
	if err != nil {
		return "", err
	}
	var reviewed asset.Asset
	if err := json.Unmarshal(raw, &reviewed); err != nil {
		return "", err
	}
	if reviewed.Identity.NativeType == "monitoring.googleapis.com/UptimeCheckConfig" || reviewed.Identity.NativeType == "compute.googleapis.com/Router" || reviewed.Identity.NativeType == "monitoring.googleapis.com/NotificationChannel" || reviewed.Identity.NativeType == "monitoring.googleapis.com/Group" || reviewed.Identity.NativeType == "monitoring.googleapis.com/AlertPolicy" {
		// Router UUIDs and Monitoring consumer receipts bind reviews outside their own step.
		lifecycle = struct {
			Steps   []plan.CleanupTaskStep
			Impacts []plan.ImpactItem
		}{task.Steps, task.ImpactItems}
	}
	encoded, err := json.Marshal(struct {
		Attempt   execution.ExecutionAttempt
		Step      plan.CleanupTaskStep
		Action    execution.ActionAttempt
		Lifecycle any `json:",omitempty"`
	}{attempt, step, action, lifecycle})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}
