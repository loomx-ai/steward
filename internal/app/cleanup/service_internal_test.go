package cleanup

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/loomx-ai/steward/internal/core/asset"
	"github.com/loomx-ai/steward/internal/core/execution"
	"github.com/loomx-ai/steward/internal/core/graph"
	"github.com/loomx-ai/steward/internal/core/plan"
	"github.com/loomx-ai/steward/internal/persistence"
	"github.com/loomx-ai/steward/internal/provider/contracts"
	"github.com/loomx-ai/steward/internal/provider/spec"
)

func TestRequestedExecutionConcurrencyDefaultsAndValidatesBounds(t *testing.T) {
	t.Parallel()

	if got, err := requestedExecutionConcurrency(nil); err != nil || got != 20 {
		t.Fatalf("default concurrency=%d err=%v, want 20", got, err)
	}
	for _, value := range []int{1, 20, 100} {
		value := value
		if got, err := requestedExecutionConcurrency(&value); err != nil || got != value {
			t.Fatalf("concurrency %d resolved to %d err=%v", value, got, err)
		}
	}
	for _, value := range []int{-1, 0, 101} {
		value := value
		if _, err := requestedExecutionConcurrency(&value); !errors.Is(err, ErrExecutionConcurrency) {
			t.Fatalf("concurrency %d error=%v, want ErrExecutionConcurrency", value, err)
		}
	}
}

func TestAppendSelectionWarningsDescribesPublicImagePreparation(t *testing.T) {
	t.Parallel()

	image := asset.Asset{
		ID: "image-a",
		Identity: asset.Identity{
			NativeType: "ACS::ECS::Image",
		},
		Normalized: map[string]any{
			"configuration": map[string]any{"IsPublic": true},
		},
	}
	warnings := appendSelectionWarnings(nil, plan.Input{
		Assets: []asset.Asset{image},
	}, plan.Result{
		Steps: []plan.CleanupTaskStep{{AssetID: image.ID}},
	})
	if len(warnings) != 1 ||
		warnings[0].Code != plan.WarningPublicImageMadePrivate ||
		warnings[0].AssetID != image.ID ||
		warnings[0].Evidence["operation"] != "make_image_private" {
		t.Fatalf("warnings=%+v", warnings)
	}
}

func TestAppendSelectionWarningsShowsBoundNetworkPackageImpact(t *testing.T) {
	t.Parallel()

	value := asset.Asset{
		ID:         "bandwidth-a",
		Identity:   asset.Identity{Provider: asset.ProviderAliCloud, NativeType: "ACS::ECD::NetworkPackage"},
		Normalized: map[string]any{"chargeType": "PostPaid", "officeSiteId": "cn-hangzhou+dir-a"},
	}
	solved := plan.Result{Steps: []plan.CleanupTaskStep{{AssetID: value.ID, Action: "delete"}}}
	warnings := appendSelectionWarnings(nil, plan.Input{Assets: []asset.Asset{value}}, solved)
	if len(warnings) != 1 || warnings[0].Code != plan.WarningECDNetworkPackageDissociation ||
		warnings[0].AssetID != value.ID || warnings[0].Evidence["office_site_id"] != "cn-hangzhou+dir-a" {
		t.Fatalf("warnings=%+v", warnings)
	}
	delete(value.Normalized, "officeSiteId")
	if warnings := appendSelectionWarnings(nil, plan.Input{Assets: []asset.Asset{value}}, solved); len(warnings) != 0 {
		t.Fatalf("unbound package warnings=%+v", warnings)
	}
}

func TestAppendSelectionWarningsDescribesScalingGroupForceDelete(t *testing.T) {
	t.Parallel()

	scalingGroup := asset.Asset{
		ID: "scaling-group-a",
		Identity: asset.Identity{
			NativeType: "ACS::ESS::ScalingGroup",
		},
		Normalized: map[string]any{
			"configuration": map[string]any{"TotalInstanceCount": float64(3)},
		},
	}
	warnings := appendSelectionWarnings(nil, plan.Input{
		Assets: []asset.Asset{scalingGroup},
	}, plan.Result{
		Steps: []plan.CleanupTaskStep{{AssetID: scalingGroup.ID}},
	})
	if len(warnings) != 1 ||
		warnings[0].Code != plan.WarningScalingGroupForceDelete ||
		warnings[0].Evidence["instance_count"] != float64(3) {
		t.Fatalf("warnings=%+v", warnings)
	}
}

func TestAppendSelectionWarningsDescribesArcDeletion(t *testing.T) {
	input := plan.Input{}
	solved := plan.Result{}
	for _, kind := range []string{"Microsoft.HybridCompute/licenses", "Microsoft.HybridCompute/machines", "Microsoft.HybridCompute/machines/extensions", "Microsoft.HybridCompute/machines/runCommands", "Microsoft.HybridCompute/machines/licenseProfiles"} {
		value := asset.Asset{ID: asset.AssetID(kind), Identity: asset.Identity{Provider: asset.ProviderAzure, NativeType: kind}}
		input.Assets = append(input.Assets, value)
		solved.Steps = append(solved.Steps, plan.CleanupTaskStep{AssetID: value.ID})
	}
	input.Assets = append(input.Assets, asset.Asset{ID: "unselected", Identity: asset.Identity{Provider: asset.ProviderAzure, NativeType: "Microsoft.HybridCompute/machines/runCommands"}})
	warnings := appendSelectionWarnings(nil, input, solved)
	warnings = appendSelectionWarnings(warnings, input, solved)
	if len(warnings) != 5 {
		t.Fatal("missing or repeated Arc warning", warnings)
	}
	for _, warning := range warnings {
		if !strings.HasPrefix(string(warning.Code), "arc_") || warning.Message == "" || warning.Evidence["operation"] != "delete" {
			t.Fatal("incorrect Arc effect", warning)
		}
	}
}

func TestRefreshPlanningActionabilityPreservesServiceManagedSuppression(t *testing.T) {
	t.Parallel()

	bundles := map[asset.Provider]spec.Bundle{
		asset.ProviderAliCloud: {
			Provider: asset.ProviderAliCloud,
			Specs: []spec.CompiledSpec{{ResourceKind: asset.ResourceKind{
				Provider: asset.ProviderAliCloud, NativeType: "ACS::Test::Resource",
				Capabilities: asset.CapabilitySet{
					asset.CapabilityIndexed, asset.CapabilityActionable,
				},
			}}},
		},
	}
	values := []asset.Asset{
		{
			ID: "stale-scan-only",
			Identity: asset.Identity{
				Provider: asset.ProviderAliCloud, NativeType: "ACS::Test::Resource",
			},
			Capabilities: asset.CapabilitySet{asset.CapabilityIndexed},
		},
		{
			ID: "service-managed",
			Identity: asset.Identity{
				Provider: asset.ProviderAliCloud, NativeType: "ACS::Test::Resource",
			},
			Capabilities: asset.CapabilitySet{asset.CapabilityIndexed},
			Normalized:   map[string]any{"_service_managed": true},
		},
	}

	refreshed := refreshPlanningActionability(values, bundles)
	if !refreshed[0].Capabilities.Has(asset.CapabilityActionable) {
		t.Fatalf("stale capability was not refreshed: %+v", refreshed[0])
	}
	if refreshed[1].Capabilities.Has(asset.CapabilityActionable) {
		t.Fatalf("service-managed capability suppression was lost: %+v", refreshed[1])
	}
	if values[0].Capabilities.Has(asset.CapabilityActionable) {
		t.Fatalf("input asset was mutated: %+v", values[0])
	}
}

func TestVerifiedSafeProviderInvokeRetryCoversObservedCleanupTransients(t *testing.T) {
	t.Parallel()

	for _, test := range []execution.ProviderError{
		{Code: "SnapshotCreatedImage", Summary: map[string]any{"operation": "AlibabaCloud.DeleteSnapshot"}},
		{Code: "InternalServerError", Category: execution.ErrorRetryable, Summary: map[string]any{"operation": "AlibabaCloud.FC.DeleteService"}},
		{Category: execution.ErrorRetryable, Summary: map[string]any{"operation": "AlibabaCloud.ECI.DeleteContainerGroup"}},
		{Code: "TaskConflict", Summary: map[string]any{"operation": "AlibabaCloud.DeleteVSwitch"}},
		{Code: "InstanceInUse", Summary: map[string]any{"operation": "AlibabaCloud.ESS.DeleteScalingGroup"}},
		{Code: "InvalidOperation.InvalidEniState", Summary: map[string]any{"operation": "AlibabaCloud.DeleteNetworkInterface"}},
	} {
		if !verifiedSafeProviderInvokeRetry(test) {
			t.Fatalf("provider error was not classified for bounded retry: %+v", test)
		}
	}
}

func TestIncorrectVSwitchIDIsAbsentOnlyForDeleteVSwitch(t *testing.T) {
	t.Parallel()

	providerError := &contracts.ProviderCallError{Provider: execution.ProviderError{
		Category: execution.ErrorInvalidRequest,
		Code:     "IncorrectVSwitchId",
		Summary:  map[string]any{"operation": "AlibabaCloud.DeleteVSwitch"},
	}}
	if !isVerifiedAbsentProviderError(providerError) {
		t.Fatal("DeleteVSwitch IncorrectVSwitchId must be treated as absent")
	}

	providerError.Provider.Summary["operation"] = "AlibabaCloud.DescribeVSwitches"
	if isVerifiedAbsentProviderError(providerError) {
		t.Fatal("IncorrectVSwitchId must not be treated as absent for non-delete operations")
	}
}

func TestScheduledSafeProviderRetryIsNotSuppressedAsTerminal(t *testing.T) {
	t.Parallel()

	providerError := execution.ProviderError{
		Category: execution.ErrorDependencyViolation,
		Code:     "SnapshotCreatedImage",
		Summary:  map[string]any{"operation": "AlibabaCloud.DeleteSnapshot"},
	}
	action := execution.ActionAttempt{
		ProviderError: &providerError,
		Request: map[string]any{
			providerInvokeRetryCountRequestKey: float64(1),
		},
	}
	if terminalDeterministicProviderRejection(action) {
		t.Fatal("a scheduled bounded snapshot retry must be allowed to invoke")
	}

	action.Request[providerInvokeRetryCountRequestKey] = float64(maxVerifiedProviderInvokeRetries + 1)
	if !terminalDeterministicProviderRejection(action) {
		t.Fatal("a deterministic rejection beyond the retry bound must remain terminal")
	}
}

func TestCreatedFromDependencyIsBackfilledForLegacyCleanupStep(t *testing.T) {
	t.Parallel()

	image := plan.CleanupTaskStep{ID: "step-image", AssetID: "image"}
	snapshot := plan.CleanupTaskStep{ID: "step-snapshot", AssetID: "snapshot"}
	updated, added := appendCreatedFromRuntimeDependencies(
		snapshot,
		[]plan.CleanupTaskStep{snapshot, image},
		[]graph.Relationship{{
			SourceAssetID: "image",
			TargetAssetID: "snapshot",
			Type:          graph.RelationshipCreatedFrom,
		}},
	)
	if added != 1 || len(updated.DependsOn) != 1 || updated.DependsOn[0] != image.ID {
		t.Fatalf("updated legacy snapshot step=%+v added=%d", updated, added)
	}

	updated, added = appendCreatedFromRuntimeDependencies(
		updated,
		[]plan.CleanupTaskStep{updated, image},
		[]graph.Relationship{{
			SourceAssetID: "image",
			TargetAssetID: "snapshot",
			Type:          graph.RelationshipCreatedFrom,
		}},
	)
	if added != 0 || len(updated.DependsOn) != 1 {
		t.Fatalf("dependency backfill is not idempotent: %+v added=%d", updated, added)
	}
}

func TestCreatedFromDependenciesAreBackfilledWithoutChangingLegacyStepIDs(t *testing.T) {
	t.Parallel()

	steps := []plan.CleanupTaskStep{
		{ID: "step-snapshot", AssetID: "snapshot"},
		{ID: "step-image", AssetID: "image"},
	}
	updated, added := appendCreatedFromTaskDependencies(
		steps,
		[]graph.Relationship{{
			SourceAssetID: "image",
			TargetAssetID: "snapshot",
			Type:          graph.RelationshipCreatedFrom,
		}},
	)
	if added != 1 || updated[0].ID != "step-snapshot" ||
		len(updated[0].DependsOn) != 1 || updated[0].DependsOn[0] != "step-image" {
		t.Fatalf("updated legacy task steps=%+v added=%d", updated, added)
	}
	if len(steps[0].DependsOn) != 0 {
		t.Fatalf("input steps were mutated: %+v", steps)
	}
}

func TestCleanupStepsSettleWhenActiveActionIsBlockedByFailedDependency(t *testing.T) {
	t.Parallel()

	steps := []plan.CleanupTaskStep{
		{ID: "step-image", AssetID: "image"},
		{ID: "step-snapshot", AssetID: "snapshot", DependsOn: []plan.StepID{"step-image"}},
	}
	settled, failed := cleanupStepsSettled(
		steps,
		map[string]execution.ActionAttempt{
			"step-image":    {Status: execution.ActionFailed},
			"step-snapshot": {Status: execution.ActionInvoking},
		},
		nil,
	)
	if !settled || !failed {
		t.Fatalf("settled=%t failed=%t, want blocked execution to settle as failed", settled, failed)
	}
}

func TestSkipFailedPreviewIncludesBlockedVPCAndDelegatedRouteTable(t *testing.T) {
	t.Parallel()
	task := persistence.CleanupTaskAggregate{
		Steps: []plan.CleanupTaskStep{
			{ID: "done1", AssetID: "done1"},
			{ID: "done2", AssetID: "done2"},
			{ID: "endpoint", AssetID: "endpoint"},
			{ID: "eni1", AssetID: "eni1", DependsOn: []plan.StepID{"endpoint"}},
			{ID: "eni2", AssetID: "eni2", DependsOn: []plan.StepID{"endpoint"}},
			{ID: "sg1", AssetID: "sg1", DependsOn: []plan.StepID{"eni1"}},
			{ID: "sg2", AssetID: "sg2", DependsOn: []plan.StepID{"eni2"}},
			{ID: "vsw1", AssetID: "vsw1", DependsOn: []plan.StepID{"eni1"}},
			{ID: "vsw2", AssetID: "vsw2", DependsOn: []plan.StepID{"eni2"}},
			{ID: "vpc", AssetID: "vpc", DependsOn: []plan.StepID{"sg1", "sg2", "vsw1", "vsw2"}},
		},
		ImpactItems: []plan.ImpactItem{
			{AssetID: "route-table", Expected: plan.ExpectedDelegatedDelete, DelegatedTo: "vpc"},
		},
	}
	actions := map[string]execution.ActionAttempt{
		"done1":    {Status: execution.ActionSucceeded},
		"done2":    {Status: execution.ActionSucceeded},
		"endpoint": {Status: execution.ActionFailed},
		"eni1":     {Status: execution.ActionPending},
	}
	preview, err := previewSkipFailed(task, execution.ExecutionAttempt{}, actions)
	if err != nil || len(preview.ResumableAssetIDs) != 0 || len(preview.steps) != 0 ||
		!slices.Equal(preview.FailedAssetIDs, []asset.AssetID{"endpoint"}) ||
		!slices.Equal(preview.BlockedAssetIDs, []asset.AssetID{"eni1", "eni2", "sg1", "sg2", "vsw1", "vsw2", "vpc", "route-table"}) {
		t.Fatalf("blocked preview=%+v err=%v", preview, err)
	}

	// An independent controller also covers its delegated child, with one job.
	task.Steps = append(task.Steps, plan.CleanupTaskStep{ID: "other", AssetID: "other"})
	task.ImpactItems = append(task.ImpactItems, plan.ImpactItem{AssetID: "other-child", Expected: plan.ExpectedDelegatedDelete, DelegatedTo: "other"})
	preview, err = previewSkipFailed(task, execution.ExecutionAttempt{}, actions)
	if err != nil || len(preview.steps) != 1 || !preview.steps["other"] ||
		!slices.Equal(preview.ResumableAssetIDs, []asset.AssetID{"other", "other-child"}) {
		t.Fatalf("independent preview=%+v err=%v", preview, err)
	}
	actions["other"] = execution.ActionAttempt{Status: execution.ActionPending, ResumeStatus: execution.ActionWaiting}
	if _, err := previewSkipFailed(task, execution.ExecutionAttempt{}, actions); !errors.Is(err, ErrExecutionNotContinuable) {
		t.Fatalf("a pending retry must not be treated as unstarted: %v", err)
	}
}

func TestAcceptedProviderRequestResumesFromWaiting(t *testing.T) {
	t.Parallel()

	action := execution.ActionAttempt{ProviderRequestID: "accepted-delete-request"}
	if status := actionResumeStatus(action); status != execution.ActionWaiting {
		t.Fatalf("accepted provider request resume status = %s, want waiting", status)
	}
}

func TestFailedROSStackInstanceOperationResumesFromInvoking(t *testing.T) {
	t.Parallel()

	action := execution.ActionAttempt{
		Status:         execution.ActionFailed,
		FailedFrom:     execution.ActionWaiting,
		IdempotencyKey: "action-stack-group",
		ProviderResult: map[string]any{
			"phase": "delete_stack_instances", "operation_id": "operation-failed",
		},
		ProviderError: &execution.ProviderError{Code: "FAILED"},
	}
	if status := actionResumeStatus(action); status != execution.ActionInvoking {
		t.Fatalf("failed ROS stack instance resume status = %s, want invoking", status)
	}
	action.Status = execution.ActionInvoking
	key := resumedProviderIdempotencyKey(execution.ExecutionAttempt{ContinueCount: 2}, action)
	if key != "action-stack-group:continue:2" {
		t.Fatalf("resumed provider idempotency key = %q", key)
	}
}

func TestRetryableDNSLookupSkipResumesFromWaiting(t *testing.T) {
	t.Parallel()

	action := execution.ActionAttempt{
		Status:            execution.ActionSkipped,
		SkipReason:        string(asset.SkipProviderRegionUnavailable),
		ProviderRequestID: "accepted-delete-request",
		ProviderError: &execution.ProviderError{
			Message: "dial tcp: lookup example.invalid: no such host",
		},
	}
	if status := actionResumeStatus(action); status != execution.ActionWaiting {
		t.Fatalf("retryable DNS lookup skip resume status = %s, want waiting", status)
	}
}

func TestDeletionTimeoutInSteadyStateRetriesDelete(t *testing.T) {
	t.Parallel()

	action := execution.ActionAttempt{
		Status:     execution.ActionFailed,
		FailedFrom: execution.ActionWaiting,
		ProviderError: &execution.ProviderError{
			Code:    "DeletionCheckTimeout",
			Summary: map[string]any{"last_state": "Running"},
		},
	}
	if status := actionResumeStatus(action); status != execution.ActionInvoking {
		t.Fatalf("steady-state timeout resume status = %s, want invoking", status)
	}
}

func TestDeletionTimeoutInProgressKeepsWaiting(t *testing.T) {
	t.Parallel()

	action := execution.ActionAttempt{
		Status:     execution.ActionFailed,
		FailedFrom: execution.ActionWaiting,
		ProviderError: &execution.ProviderError{
			Code:    "DeletionCheckTimeout",
			Summary: map[string]any{"last_state": "Deleting"},
		},
	}
	if status := actionResumeStatus(action); status != execution.ActionWaiting {
		t.Fatalf("in-progress timeout resume status = %s, want waiting", status)
	}
}

func TestBoundedJobLogPayloadTruncatesLargePagesButKeepsPagingFields(t *testing.T) {
	t.Parallel()

	small := map[string]any{"RequestId": "req-1"}
	if got := boundedJobLogPayload(small); got["RequestId"] != "req-1" || len(got) != 1 {
		t.Fatalf("small payload changed: %#v", got)
	}
	assets := make([]any, 500)
	for index := range assets {
		assets[index] = map[string]any{"name": strings.Repeat("asset-", 200)}
	}
	got := boundedJobLogPayload(map[string]any{"RequestId": "req-2", "NextToken": "page-3", "Count": 500, "Items": assets})
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) > maxJobLogPayloadBytes {
		t.Fatalf("payload not bounded: %d bytes", len(encoded))
	}
	items, _ := got["Items"].([]any)
	if got["RequestId"] != "req-2" || got["NextToken"] != "page-3" || fmt.Sprint(got["Count"]) != "500" ||
		got["StewardTruncated"] == nil || len(items) != maxJobLogListItems+1 || items[maxJobLogListItems] != "... 490 more items truncated" {
		t.Fatalf("truncated payload = %s", encoded)
	}
}

func TestLifecycleComponentFollowsRequiredDeletionsAndBindings(t *testing.T) {
	t.Parallel()

	assets := []asset.Asset{{ID: "a"}, {ID: "b"}, {ID: "c"}, {ID: "d"}, {ID: "e"}, {ID: "f"}}
	relationships := []graph.Relationship{
		{ID: "a-b", SourceAssetID: "a", TargetAssetID: "b", Evidence: map[string]any{graph.RelationshipEvidenceRequiredDeletion: true}},
		{ID: "e-a", SourceAssetID: "e", TargetAssetID: "a"},
		{ID: "d-f", SourceAssetID: "d", TargetAssetID: "f", Evidence: map[string]any{graph.RelationshipEvidenceRequiredDeletion: true}},
	}
	bindings := []graph.LifecycleBinding{
		{ID: "c-b", ControllerAssetID: "c", ManagedAssetID: "b"},
		{ID: "d-e", ControllerAssetID: "d", ManagedAssetID: "e"},
	}
	gotAssets, gotRelationships, gotBindings := lifecycleComponentFromSnapshot([]asset.AssetID{"a"}, assets, relationships, bindings)
	var ids []string
	for _, value := range gotAssets {
		ids = append(ids, string(value.ID))
	}
	for _, value := range gotRelationships {
		ids = append(ids, string(value.ID))
	}
	for _, value := range gotBindings {
		ids = append(ids, string(value.ID))
	}
	// e is only a relationship neighbour of a, so it is not walked.
	if got := strings.Join(ids, ","); got != "a,b,c,a-b,e-a,c-b" {
		t.Fatalf("component = %s", got)
	}
}
