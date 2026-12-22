package hooks_test

import (
	"context"
	"slices"
	"testing"

	"github.com/loomx-ai/steward/internal/core/asset"
	"github.com/loomx-ai/steward/internal/core/graph"
	"github.com/loomx-ai/steward/internal/core/plan"
	"github.com/loomx-ai/steward/providers/alicloud"
	"github.com/loomx-ai/steward/providers/alicloud/hooks"
)

func TestESServerlessOrdersAppAndManagedPrivateLinkCleanup(t *testing.T) {
	t.Parallel()
	endpoint := privateLinkAsset("endpoint", alicloud.ESServerlessEndpointNativeType, "essep-a", map[string]any{"privateLinkEndpointId": "ep-a", "vpcId": "vpc-a"})
	pl := privateLinkAsset("pl", "ACS::PrivateLink::VpcEndpoint", "ep-a", map[string]any{alicloud.NormalizedPrivateLinkENIIDsField: []any{"eni-a"}})
	eni := privateLinkAsset("eni", "ACS::ECS::NetworkInterface", "eni-a", nil)
	vpc := privateLinkAsset("vpc", "ACS::VPC::VPC", "vpc-a", nil)
	app := privateLinkAsset("app", alicloud.ESServerlessAppNativeType, "app-abc", map[string]any{
		"privateLinkEndpointIds": []any{"ep-a", "ep-a"}, "privateEndpointAccess": map[string]any{"ep-a": []any{"PRIVATE_ES", "PRIVATE_KIBANA"}},
	})
	second := privateLinkAsset("second", alicloud.ESServerlessAppNativeType, "other-abc", map[string]any{"privateLinkEndpointIds": []string{"ep-a"}})
	assets := []asset.Asset{app, second, endpoint, pl, eni, vpc}
	g, err := hooks.NewPrivateLinkEndpoints().Contribute(context.Background(), pl.ScopeID, assets)
	if err != nil || len(g.Unresolved) != 0 || len(g.Bindings) != 2 || len(g.Relationships) != 6 {
		t.Fatalf("graph=%+v err=%v", g, err)
	}
	var found bool
	for _, b := range g.Bindings {
		if b.ManagedAssetID == pl.ID && b.ControllerAssetID == endpoint.ID && !b.DirectCleanupAllowed && b.CleanupPolicy == graph.CleanupDelegate && b.Authority == graph.AuthorityAuthoritative {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing PL delegation: %v", g.Bindings)
	}
	for _, a := range []asset.Asset{app, second} {
		for target, want := range map[asset.AssetID]graph.RelationshipType{pl.ID: graph.RelationshipConnectedTo, endpoint.ID: graph.RelationshipUses} {
			if !slices.ContainsFunc(g.Relationships, func(r graph.Relationship) bool {
				return r.SourceAssetID == a.ID && r.TargetAssetID == target && r.Type == want
			}) {
				t.Fatalf("missing %s -> %s: %+v", a.ID, target, g.Relationships)
			}
		}
	}
	for _, from := range []asset.Asset{endpoint, pl, eni} {
		g.Relationships = append(g.Relationships, graph.Relationship{SourceAssetID: from.ID, TargetAssetID: vpc.ID, Type: graph.RelationshipMemberOf, Source: "product-api", Confidence: 1})
	}
	input := plan.Input{CleanupTaskID: "cleanup-es", Assets: assets, Relationships: g.Relationships, LifecycleBindings: g.Bindings, ResolvedAssetIDs: []asset.AssetID{pl.ID}}
	direct, err := plan.Solve(input)
	if err != nil || len(direct.Steps) != 0 || len(direct.Blockers) != 1 || direct.Blockers[0].Code != plan.BlockManagedByController || direct.Blockers[0].ControllerID != endpoint.ID {
		t.Fatalf("direct PrivateLink cleanup=%+v err=%v", direct, err)
	}
	input.ResolvedAssetIDs = []asset.AssetID{app.ID}
	only, err := plan.Solve(input)
	if err != nil || len(only.Steps) != 1 || only.Steps[0].AssetID != app.ID || len(only.ImpactItems) != 0 {
		t.Fatalf("app deletion included network resources: %+v err=%v", only, err)
	}
	input.ResolvedAssetIDs = []asset.AssetID{app.ID, second.ID, endpoint.ID, pl.ID, eni.ID, vpc.ID}
	all, err := plan.Solve(input)
	if err != nil || len(all.Blockers) != 0 || len(all.Steps) != 6 {
		t.Fatalf("steps=%d blockers=%v err=%v", len(all.Steps), all.Blockers, err)
	}
	managed := requireCleanupStepForAsset(t, all.Steps, endpoint.ID)
	network := requireCleanupStepForAsset(t, all.Steps, vpc.ID)
	for _, a := range []asset.Asset{app, second} {
		if !slices.Contains(managed.DependsOn, requireCleanupStepForAsset(t, all.Steps, a.ID).ID) {
			t.Errorf("missing app dependency for %s", a.ID)
		}
	}
	for _, child := range []asset.Asset{pl, eni} {
		verify := requireCleanupStepForAsset(t, all.Steps, child.ID)
		if verify.Action != plan.ActionVerifyManagedAbsent || !slices.Contains(verify.DependsOn, managed.ID) || !slices.Contains(network.DependsOn, verify.ID) {
			t.Errorf("verification=%+v network dependencies=%v", verify, network.DependsOn)
		}
	}
}

func TestESServerlessRequiresUniqueScopedEndpointOwnership(t *testing.T) {
	t.Parallel()
	owner := privateLinkAsset("owner", alicloud.ESServerlessEndpointNativeType, "essep-a", map[string]any{"privateLinkEndpointId": "ep-a"})
	pl := privateLinkAsset("pl", "ACS::PrivateLink::VpcEndpoint", "ep-a", map[string]any{"description": "essep-a"})
	app := privateLinkAsset("app", alicloud.ESServerlessAppNativeType, "app-abc", map[string]any{"privateLinkEndpointIds": []any{"ep-a"}})
	other := owner
	other.ID = "other"
	other.Identity.NativeID = "essep-b"
	other.Identity.ConnectionID = "connection-b"
	remote := pl
	remote.ID = "remote"
	remote.Identity.ScopeKey = "region:cn-beijing"
	remote.Location = "cn-beijing"
	g, err := hooks.NewPrivateLinkEndpoints().Contribute(context.Background(), pl.ScopeID, []asset.Asset{app, owner, other, remote})
	if err != nil || len(g.Bindings) != 0 || len(g.Relationships) != 1 || g.Relationships[0].TargetAssetID != owner.ID || len(g.Unresolved) != 3 {
		t.Fatalf("scope mismatch: %+v err=%v", g, err)
	}
	other.Identity.ConnectionID = owner.Identity.ConnectionID
	g, err = hooks.NewPrivateLinkEndpoints().Contribute(context.Background(), pl.ScopeID, []asset.Asset{app, owner, other, pl})
	if err != nil || len(g.Bindings) != 0 || len(g.Unresolved) != 4 || len(g.Relationships) != 1 || g.Relationships[0].TargetAssetID != pl.ID {
		t.Fatalf("ambiguous owner: %+v err=%v", g, err)
	}
	for _, target := range []asset.Asset{pl, owner, other} {
		if !slices.ContainsFunc(g.Unresolved, func(r graph.UnresolvedReference) bool { return r.ControllerID == target.ID && r.BlocksCleanup }) {
			t.Errorf("ambiguous claim did not block %s", target.ID)
		}
	}
}
