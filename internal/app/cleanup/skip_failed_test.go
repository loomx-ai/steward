package cleanup_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/loomx-ai/steward/internal/app/cleanup"
	"github.com/loomx-ai/steward/internal/core/asset"
	"github.com/loomx-ai/steward/internal/core/execution"
	"github.com/loomx-ai/steward/internal/core/plan"
	"github.com/loomx-ai/steward/internal/persistence"
	"github.com/loomx-ai/steward/internal/provider/contracts"
)

// Reproduce an interrupted execution with independent work still queued and
// a two-level chain whose intermediate action was already persisted.
func TestContinueSkippingFailures(t *testing.T) {
	for _, failAgain := range []bool{false, true} {
		t.Run(map[bool]string{false: "partial", true: "new failure"}[failAgain], func(t *testing.T) {
			ctx := context.Background()
			repos := openPlanningRepositories(t)
			now := time.Date(2026, 12, 22, 2, 0, 0, 0, time.UTC)
			var assets []asset.Asset
			var selectors []plan.CleanupSelector
			for _, id := range []asset.AssetID{"failed", "child", "grandchild", "done", "independent"} {
				assets = append(assets, planningAsset(id, "c-1", "ACS::ECS::Instance", "i-"+string(id), now))
				selectors = append(selectors, assetSelector(id))
			}
			seedPlanningSnapshot(t, repos, "scope-a", "graph-skip", assets, nil)
			service := cleanup.NewService(repos, bundleResolver{asset.ProviderAliCloud: {Provider: asset.ProviderAliCloud, Revision: "bundle-a", Hash: "spec-a"}},
				cleanup.WithClock(func() time.Time { return now }))
			task, err := service.CreateTask(ctx, cleanup.CreateTaskRequest{Selectors: selectors, CreatedBy: "operator"})
			if err != nil {
				t.Fatal(err)
			}
			id := task.Task.ID
			attempt, err := service.CreateExecution(ctx, cleanup.CreateExecutionRequest{
				CleanupTaskID: id, RequestedBy: "operator", IdempotencyKey: "start",
				Confirmation: cleanup.ExecutionConfirmation{Acknowledged: true},
			})
			if err != nil {
				t.Fatal(err)
			}
			for range assets {
				job := claimExecutionJob(t, repos, now)
				if err := repos.Jobs().Complete(ctx, job.ID, "test-worker", execution.JobSucceeded, "", now); err != nil {
					t.Fatal(err)
				}
			}
			task.Task.Status = plan.StatusFailed
			attempt.Status = execution.ExecutionFailed
			attempt.StartedAt, attempt.FinishedAt = &now, &now
			if err := repos.Executions().UpdateExecution(ctx, attempt); err != nil {
				t.Fatal(err)
			}
			for i, step := range task.Steps {
				action := execution.ActionAttempt{
					ID: execution.ActionAttemptID("act-" + step.AssetID), ExecutionID: attempt.ID, CleanupTaskStepID: string(step.ID),
					AssetID: step.AssetID, Action: step.Action, IdempotencyKey: "action-" + string(step.AssetID), CreatedAt: now, UpdatedAt: now,
				}
				switch step.AssetID {
				case "child":
					task.Steps[i].DependsOn = []plan.StepID{cleanupTaskStepForAsset(task.Steps, "failed").ID}
					action.Status = execution.ActionPending
				case "grandchild":
					task.Steps[i].DependsOn = []plan.StepID{cleanupTaskStepForAsset(task.Steps, "child").ID}
					continue
				case "failed":
					action.Status, action.FinishedAt = execution.ActionFailed, &now
					action.ProviderError = &execution.ProviderError{Code: "EndpointProtected", Message: "protected"}
				case "done":
					action.Status, action.FinishedAt = execution.ActionSucceeded, &now
				default:
					continue
				}
				if err := repos.Executions().AppendAction(ctx, action); err != nil {
					t.Fatal(err)
				}
			}
			if err := repos.CleanupTasks().ReplaceTask(ctx, task.Task, task.Steps, task.ImpactItems); err != nil {
				t.Fatal(err)
			}
			preview, err := service.PreviewSkipFailed(ctx, "c-1", id, "operator")
			slices.Sort(preview.BlockedAssetIDs)
			if err != nil || !slices.Equal(preview.ResumableAssetIDs, []asset.AssetID{"independent"}) ||
				!slices.Equal(preview.FailedAssetIDs, []asset.AssetID{"failed"}) ||
				!slices.Equal(preview.BlockedAssetIDs, []asset.AssetID{"child", "grandchild"}) {
				t.Fatalf("preview=%+v error=%v", preview, err)
			}
			request := cleanup.ContinueExecutionRequest{CleanupTaskID: id, RequestedBy: "operator", IdempotencyKey: "skip", SkipFailed: true, PreviewVersion: "outdated"}
			if _, err := service.ContinueExecution(ctx, request); !errors.Is(err, cleanup.ErrContinuationChanged) {
				t.Fatalf("stale scope: %v", err)
			}
			request.PreviewVersion = preview.Version
			for range 2 {
				resumed, err := service.ContinueExecution(ctx, request)
				if err != nil || resumed.ContinueCount != 1 || !slices.Equal(resumed.SkippedFailedAssetIDs, preview.FailedAssetIDs) {
					t.Fatalf("resumed=%+v err=%v", resumed, err)
				}
			}
			request.SkipFailed, request.PreviewVersion = false, ""
			if _, err := service.ContinueExecution(ctx, request); !errors.Is(err, persistence.ErrConflict) {
				t.Fatalf("same key, different mode: %v", err)
			}
			job := claimExecutionJob(t, repos, now)
			if job.TargetKey != "independent" || job.RetryGeneration != 1 {
				t.Fatalf("unexpected job: %+v", job)
			}
			if _, err := repos.Jobs().ClaimNext(ctx, "worker", now, time.Minute); !errors.Is(err, persistence.ErrNotFound) {
				t.Fatalf("unexpected extra job: %v", err)
			}
			driver := &scriptedActionDriver{readback: contracts.ReadbackResult{Exists: false, State: "absent"}}
			if failAgain {
				driver.executeErrors = []error{&contracts.ProviderCallError{Provider: execution.ProviderError{Category: execution.ErrorInvalidRequest, Message: "another failure"}}}
			}
			handler := cleanup.NewExecutionHandler(service, cleanup.ActionResolverFunc(func(_ context.Context, value asset.Asset) (cleanup.ActionDriver, error) {
				if value.ID != "independent" {
					t.Fatalf("unexpected provider call for %s", value.ID)
				}
				return driver, nil
			}))
			if err := handler.Handle(ctx, job); err != nil {
				t.Fatal(err)
			}
			wantTask, wantExecution := plan.StatusPartial, execution.ExecutionPartial
			if failAgain {
				wantTask, wantExecution = plan.StatusFailed, execution.ExecutionFailed
			}
			stored, err := repos.Executions().GetExecution(ctx, attempt.ID)
			if err != nil || stored.Status != wantExecution || stored.FinishedAt == nil || driver.executeCalls != 1 {
				t.Fatalf("execution=%+v calls=%d err=%v", stored, driver.executeCalls, err)
			}
			if failAgain && stored.FailureReason != "another failure" {
				t.Fatalf("expected the new failure reason, got %q", stored.FailureReason)
			}
			result, err := repos.CleanupTasks().GetTask(ctx, id)
			if err != nil || result.Task.Status != wantTask {
				t.Fatalf("task=%+v err=%v", result.Task, err)
			}
			original, err := repos.Executions().GetAction(ctx, "act-failed")
			if err != nil || original.Status != execution.ActionFailed || original.ProviderError == nil || original.ProviderError.Code != "EndpointProtected" {
				t.Fatalf("original failure=%+v err=%v", original, err)
			}
			preview, err = service.PreviewSkipFailed(ctx, "c-1", id, "operator")
			if err != nil || len(preview.ResumableAssetIDs) != 0 {
				t.Fatalf("second preview=%+v err=%v", preview, err)
			}
			if _, err = service.ContinueExecution(ctx, cleanup.ContinueExecutionRequest{
				CleanupTaskID: id, RequestedBy: "operator", IdempotencyKey: "none", SkipFailed: true, PreviewVersion: preview.Version,
			}); !errors.Is(err, cleanup.ErrNoIndependentResources) {
				t.Fatalf("all blocked: %v", err)
			}
			request.IdempotencyKey = "retry"
			retried, err := service.ContinueExecution(ctx, request)
			if err != nil || retried.ContinueCount != 2 || len(retried.SkippedFailedAssetIDs) != 0 {
				t.Fatalf("retry=%+v err=%v", retried, err)
			}
			original, err = repos.Executions().GetAction(ctx, "act-failed")
			if err != nil || original.Status != execution.ActionPending {
				t.Fatalf("retry original=%+v err=%v", original, err)
			}
		})
	}
}
