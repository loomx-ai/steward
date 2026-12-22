package cleanup_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/loomx-ai/steward/internal/app/cleanup"
	"github.com/loomx-ai/steward/internal/core/asset"
	"github.com/loomx-ai/steward/internal/core/graph"
	"github.com/loomx-ai/steward/internal/core/plan"
	"github.com/loomx-ai/steward/internal/core/topology"
	"github.com/loomx-ai/steward/internal/provider/contracts"
	"github.com/loomx-ai/steward/internal/provider/spec"
)

func TestESServerlessWorkerDisconnectsReviewedAppAndUpdatesInventory(t *testing.T) {
	ctx := t.Context()
	repo := openPlanningRepositories(t)
	now := time.Now().UTC()
	const region = "cn-beijing"
	makeAsset := func(id, kind string) asset.Asset {
		a := planningAsset(asset.AssetID(id), "c-1", kind, id, now)
		a.ScopeID, a.Location = region, region
		return a
	}
	vpc := makeAsset("vpc-a", "ACS::VPC::VPC")
	vpcKind := asset.ResourceKind{ID: vpc.ResourceKindID, Provider: asset.ProviderAliCloud, NativeType: vpc.Identity.NativeType, Class: "network.vpc"}
	ep := makeAsset("essep-a", "ACS::ElasticsearchServerless::Endpoint")
	ep.Normalized = map[string]any{"vpcId": "vpc-a", "privateLinkEndpointId": "ep-a"}
	pl := makeAsset("ep-a", "ACS::PrivateLink::VpcEndpoint")
	pl.Normalized = map[string]any{"vpcId": "vpc-a"}
	app := makeAsset("search-abc", "ACS::ElasticsearchServerless::App")
	app.Normalized = map[string]any{"name": "search", "instanceId": "i-search", "privateLinkEndpointIds": []string{"ep-a", "ep-b"}, "privateEndpointAccess": map[string]any{"ep-a": []string{"PRIVATE_ES"}, "ep-b": []string{"PRIVATE_KIBANA"}}}
	binding := planningBinding("binding", ep.ID, pl.ID, graph.OwnershipExclusive, graph.CleanupDelegate, "graph-es", now)
	binding.EvidenceSource = "es-serverless:ListEndpoints"
	binding.Evidence[graph.LifecycleEvidenceControllerDeleteGuaranteed] = true
	rels := []graph.Relationship{
		{ID: "app-access", SourceAssetID: app.ID, TargetAssetID: ep.ID, Type: graph.RelationshipUses, Source: "es-serverless:GetApp", GraphRevision: "graph-es", ObservedAt: now, Confidence: 1, Evidence: map[string]any{"pvl_endpoint_id": "ep-a", "access_types": []string{"PRIVATE_ES"}}},
		{ID: "member", SourceAssetID: ep.ID, TargetAssetID: vpc.ID, Type: graph.RelationshipMemberOf, Source: "spec", GraphRevision: "graph-es", ObservedAt: now, Confidence: 1},
	}
	seedPlanningGraph(t, repo, region, "graph-es", []asset.Asset{vpc, ep, pl, app}, rels, []graph.LifecycleBinding{binding})
	seedCompleteScan(t, repo, "c-1", region, now)
	service := cleanup.NewService(repo, bundleResolver{asset.ProviderAliCloud: {
		Provider: asset.ProviderAliCloud, Revision: "bundle-a", Hash: "spec-a",
		Specs: []spec.CompiledSpec{{ResourceKind: vpcKind}},
	}}, cleanup.WithClock(func() time.Time { return now }))
	task, err := service.CreateTask(ctx, cleanup.CreateTaskRequest{Selectors: []plan.CleanupSelector{{Kind: plan.SelectorGroup, ConnectionID: "c-1", GroupKey: topology.VPCFocusKey(region, "vpc-a")}}, CreatedBy: "operator"})
	if err != nil || task.Task.Status != plan.StatusReady || len(task.Task.Warnings) != 1 || task.Task.Warnings[0].Code != plan.WarningPrivateEndpointDisconnect {
		t.Fatalf("selection=%v blockers=%v warnings=%v err=%v", task.Task.ResolvedAssetIDs, task.Task.Blockers, task.Task.Warnings, err)
	}
	_, err = service.CreateExecution(ctx, cleanup.CreateExecutionRequest{CleanupTaskID: task.Task.ID, RequestedBy: "operator", IdempotencyKey: "start-es", Confirmation: cleanup.ExecutionConfirmation{Acknowledged: true}})
	if err != nil {
		t.Fatal(err)
	}
	driver := &scriptedActionDriver{readback: contracts.ReadbackResult{State: "absent"}}
	handler := cleanup.NewExecutionHandler(service, cleanup.ActionResolverFunc(func(_ context.Context, a asset.Asset) (cleanup.ActionDriver, error) {
		if a.ID != ep.ID {
			t.Fatalf("expected endpoint action first, got %s", a.ID)
		}
		return driver, nil
	}))
	job := cleanupExecutionJobForAsset(t, repo, task.Task.ID, ep.ID)
	if err = handler.Handle(ctx, job); err != nil {
		t.Fatal(err)
	}
	if len(driver.executeRequests) != 1 || len(driver.executeRequests[0].DisconnectAccess) != 1 || driver.executeRequests[0].DisconnectAccess[0].AppAssetID != app.ID {
		t.Fatal("endpoint driver did not receive the reviewed access")
	}
	retained, err := repo.Inventory().GetAsset(ctx, app.ID)
	if err != nil || retained.ClosedAt != nil || !reflect.DeepEqual(retained.Normalized["privateLinkEndpointIds"], []any{"ep-b"}) || !reflect.DeepEqual(retained.Normalized["privateEndpointAccess"], map[string]any{"ep-b": []any{"PRIVATE_KIBANA"}}) {
		t.Fatalf("retained application=%v err=%v", retained.Normalized, err)
	}
}
