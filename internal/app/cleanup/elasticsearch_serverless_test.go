package cleanup

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/loomx-ai/steward/internal/core/asset"
	"github.com/loomx-ai/steward/internal/core/execution"
	"github.com/loomx-ai/steward/internal/core/graph"
	"github.com/loomx-ai/steward/internal/core/plan"
	"github.com/loomx-ai/steward/internal/core/topology"
	"github.com/loomx-ai/steward/internal/persistence"
	"github.com/loomx-ai/steward/internal/persistence/sqlite"
)

func TestESServerlessExplicitAppDeletionOrdersEndpointsWithoutDisconnect(t *testing.T) {
	input := esCleanupInput(t)
	input.ResolvedAssetIDs = append(input.ResolvedAssetIDs, "search-abc")
	input.Selectors = append(input.Selectors, plan.CleanupSelector{Kind: plan.SelectorAsset, AssetID: "search-abc"})
	result, err := solveCleanupPlan(input)
	if err != nil {
		t.Fatal(err)
	}
	if blockers := appendSelectionBlockers(result.Blockers, input, result); len(blockers) != 0 {
		t.Fatal(blockers)
	}
	var app plan.StepID
	for _, step := range result.Steps {
		switch step.AssetID {
		case "search-abc":
			app = step.ID
		case "essep-a", "essep-b":
			if app == "" || !slices.Contains(step.DependsOn, app) || len(step.DisconnectAccess) != 0 {
				t.Fatalf("unexpected endpoint step %+v", step)
			}
		}
	}
	if app == "" {
		t.Fatal("explicit application selection was lost")
	}
}

func esCleanupInput(t *testing.T) plan.Input {
	t.Helper()
	makeAsset := func(id, kind string, normalized map[string]any) asset.Asset {
		return asset.Asset{ID: asset.AssetID(id), Identity: asset.Identity{Provider: asset.ProviderAliCloud, ConnectionID: "connection", NativeType: kind, NativeID: id, ScopeKey: "region:cn-beijing"}, Location: "cn-beijing", ScopeID: "beijing", Normalized: normalized, Capabilities: asset.CapabilitySet{asset.CapabilityIndexed, asset.CapabilityActionable}}
	}
	vpc := makeAsset("vpc-a", "ACS::VPC::VPC", map[string]any{"vpc_id": "vpc-a"})
	vpc.ResourceKindID = "vpc"
	types := []string{"PRIVATE_ES", "PRIVATE_KIBANA"}
	app := makeAsset("search-abc", esServerlessApp, map[string]any{"name": "search", "instanceId": "i-search", "privateLinkEndpointIds": []string{"ep-a", "ep-b", "ep-other"}, "privateEndpointAccess": map[string]any{"ep-a": types, "ep-b": types, "ep-other": []string{"PRIVATE_ES"}}})
	selection := SelectionInput{
		Selectors: []plan.CleanupSelector{{Kind: plan.SelectorGroup, ConnectionID: "connection", GroupKey: topology.VPCFocusKey("cn-beijing", "vpc-a")}},
		Scopes:    []asset.Scope{{ID: "beijing", ConnectionID: "connection", Kind: asset.ScopeRegion, NativeID: "cn-beijing"}},
		Kinds:     map[asset.ResourceKindID]asset.ResourceKind{"vpc": {ID: "vpc", Class: "network.vpc"}},
		Assets:    []asset.Asset{app, vpc},
	}
	var bindings []graph.LifecycleBinding
	for _, suffix := range []string{"a", "b"} {
		pl := makeAsset("ep-"+suffix, "ACS::PrivateLink::VpcEndpoint", map[string]any{"vpcId": "vpc-a"})
		endpoint := makeAsset("essep-"+suffix, esServerlessEndpoint, map[string]any{"vpcId": "vpc-a", "privateLinkEndpointId": pl.Identity.NativeID})
		selection.Assets = append(selection.Assets, pl, endpoint)
		selection.Relationships = append(selection.Relationships,
			graph.Relationship{SourceAssetID: endpoint.ID, TargetAssetID: vpc.ID, Type: graph.RelationshipMemberOf},
			graph.Relationship{SourceAssetID: pl.ID, TargetAssetID: vpc.ID, Type: graph.RelationshipMemberOf},
			graph.Relationship{SourceAssetID: app.ID, TargetAssetID: endpoint.ID, Type: graph.RelationshipUses, Source: "es-serverless:GetApp", Evidence: map[string]any{"pvl_endpoint_id": pl.Identity.NativeID, "access_types": types}},
			graph.Relationship{SourceAssetID: app.ID, TargetAssetID: pl.ID, Type: graph.RelationshipConnectedTo, Source: "es-serverless:GetApp"},
		)
		bindings = append(bindings, graph.LifecycleBinding{ControllerAssetID: endpoint.ID, ManagedAssetID: pl.ID, Authority: graph.AuthorityAuthoritative, Ownership: graph.OwnershipExclusive, CleanupPolicy: graph.CleanupDelegate, EvidenceSource: "es-serverless:ListEndpoints", Confidence: 1, Evidence: map[string]any{"delete_by_default": true, graph.LifecycleEvidenceControllerDeleteGuaranteed: true, graph.LifecycleEvidenceWaitUntilAbsentBeforeDependents: true}})
	}
	resolved, err := ExpandSelectors(selection)
	if err != nil || len(resolved.AssetIDs) != 5 || slices.Contains(resolved.AssetIDs, app.ID) {
		t.Fatalf("selection=%v err=%v", resolved.AssetIDs, err)
	}
	assets, rels, bindings := lifecycleComponentFromSnapshot(resolved.AssetIDs, selection.Assets, selection.Relationships, bindings)
	return plan.Input{CleanupTaskID: "cleanup-es", Selectors: resolved.Selectors, ResolvedAssetIDs: resolved.AssetIDs, Assets: assets, Relationships: rels, LifecycleBindings: bindings, Coverage: plan.ScanCoverage{Status: "complete"}}
}

func TestESServerlessVPCDisconnectPlan(t *testing.T) {
	input := esCleanupInput(t)
	solved, err := solveCleanupPlan(input)
	if err != nil {
		t.Fatal(err)
	}
	if blockers := appendSelectionBlockers(solved.Blockers, input, solved); len(blockers) != 0 {
		t.Fatalf("blockers: %v", blockers)
	}
	var first plan.StepID
	var count int
	for _, step := range solved.Steps {
		if step.AssetID == "search-abc" {
			t.Fatal("application selected for deletion")
		}
		if step.AssetID != "essep-a" && step.AssetID != "essep-b" {
			continue
		}
		count++
		if len(step.DisconnectAccess) != 1 || step.DisconnectAccess[0].AppName != "search" || !slices.Equal(step.DisconnectAccess[0].Types, []string{"PRIVATE_ES", "PRIVATE_KIBANA"}) {
			t.Fatalf("unreviewed access: %+v", step.DisconnectAccess)
		}
		if first != "" && !slices.Contains(step.DependsOn, first) {
			t.Fatal("same application can be updated in parallel")
		}
		first = step.ID
	}
	if count != 2 || len(solved.Warnings) != 2 || solved.Warnings[0].Code != plan.WarningPrivateEndpointDisconnect || solved.Warnings[0].Evidence["access"] != "Elasticsearch / Kibana" {
		t.Fatalf("steps=%d warnings=%v", count, solved.Warnings)
	}
	ctx := t.Context()
	repo, err := sqlite.Open(filepath.Join(t.TempDir(), "es.db"), "../../../migrations")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	task := plan.CleanupTask{ID: input.CleanupTaskID, ConnectionID: "connection", Status: plan.StatusExecuting, CreatedAt: now}
	if err = repo.CleanupTasks().CreateTask(ctx, task, solved.Steps, solved.ImpactItems); err != nil {
		t.Fatal(err)
	}
	loaded, err := repo.CleanupTasks().GetTask(ctx, task.ID)
	if err != nil || !slices.Contains(plannedExecutionAssetIDs(loaded), asset.AssetID("search-abc")) {
		t.Fatalf("lost reviewed application: %v", err)
	}
	attempt := execution.ExecutionAttempt{ID: "execution-es", ConnectionID: task.ConnectionID, CleanupTaskID: string(task.ID), Status: execution.ExecutionRunning, CreatedAt: now}
	if err = repo.Executions().CreateExecution(ctx, attempt); err != nil {
		t.Fatal(err)
	}
	current := persistence.CleanupTaskAggregate{Task: plan.CleanupTask{ID: "other", ConnectionID: "connection"}, Steps: solved.Steps}
	if err = guardSharedConfiguration(ctx, repo, current, nil, ""); !errors.Is(err, persistence.ErrConflict) {
		t.Fatalf("concurrent application write: %v", err)
	}
	if err = guardSharedConfiguration(ctx, repo, loaded, nil, attempt.ID); err != nil {
		t.Fatal(err)
	}
}

func TestESServerlessDisconnectRequiresReviewedOwnership(t *testing.T) {
	for name, change := range map[string]func(*plan.Input){
		"asset selections": func(p *plan.Input) {
			p.Selectors = []plan.CleanupSelector{{Kind: plan.SelectorAsset, AssetID: "essep-a"}}
		},
		"other VPC":     func(p *plan.Input) { p.Selectors[0].GroupKey = topology.VPCFocusKey("cn-beijing", "vpc-other") },
		"wrong region":  func(p *plan.Input) { p.Selectors[0].GroupKey = topology.VPCFocusKey("cn-shanghai", "vpc-a") },
		"no ownership":  func(p *plan.Input) { p.LifecycleBindings = nil },
		"protected app": func(p *plan.Input) { p.Protections = []plan.ProtectionPolicy{{AssetID: "search-abc", Protected: true}} },
		"foreign app": func(p *plan.Input) {
			for i := range p.Assets {
				if p.Assets[i].ID == "search-abc" {
					p.Assets[i].Identity.ConnectionID = "other"
				}
			}
		},
		"unverified use": func(p *plan.Input) {
			for _, r := range p.Relationships {
				if esAccessRelationship(r) {
					r.Evidence["pvl_endpoint_id"] = "other"
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			input := esCleanupInput(t)
			change(&input)
			result, err := solveCleanupPlan(input)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range result.Steps {
				if len(s.DisconnectAccess) > 0 {
					t.Fatal("unexpected disconnection")
				}
			}
			if !slices.ContainsFunc(appendSelectionBlockers(result.Blockers, input, result), func(b plan.Blocker) bool { return b.Code == plan.BlockCrossScopeDependency && b.AssetID == "essep-a" }) {
				t.Fatal("expected dependency blocker")
			}
		})
	}
}
