package cleanup

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/loomx-ai/steward/internal/core/asset"
	"github.com/loomx-ai/steward/internal/core/graph"
	"github.com/loomx-ai/steward/internal/core/plan"
	"github.com/loomx-ai/steward/internal/core/topology"
	"github.com/loomx-ai/steward/internal/persistence"
)

const (
	esServerlessApp      = "ACS::ElasticsearchServerless::App"
	esServerlessEndpoint = "ACS::ElasticsearchServerless::Endpoint"
)

func esAccessRelationship(r graph.Relationship) bool {
	return r.ClosedAt == nil && r.Type == graph.RelationshipUses && r.Source == "es-serverless:GetApp"
}

func sameESRegion(a, b asset.Asset) bool {
	return a.Identity.Provider == asset.ProviderAliCloud && b.Identity.Provider == a.Identity.Provider &&
		a.Identity.ConnectionID == b.Identity.ConnectionID && a.Identity.Partition == b.Identity.Partition &&
		a.Identity.ScopeKey == b.Identity.ScopeKey && a.ScopeID == b.ScopeID && a.Location == b.Location
}

// Once the endpoint is gone, remove just that reference from the retained
// application's inventory. A later graph rebuild must not recreate the link.
func removeClosedESAccess(ctx context.Context, inventory persistence.InventoryRepository, endpoint asset.Asset, refs []asset.PrivateEndpointAccess) error {
	id := normalizedAssetString(endpoint.Normalized, "privateLinkEndpointId")
	for _, ref := range refs {
		app, err := inventory.GetAsset(ctx, ref.AppAssetID)
		if err != nil {
			return err
		}
		if app.ClosedAt != nil || app.Identity.NativeID != ref.AppID || normalizedAssetString(app.Normalized, "instanceId") != ref.InstanceID {
			continue
		}
		access, _ := app.Normalized["privateEndpointAccess"].(map[string]any)
		if _, exists := access[id]; !exists {
			continue
		}
		delete(access, id)
		ids := normalizedStrings(app.Normalized["privateLinkEndpointIds"])
		app.Normalized["privateLinkEndpointIds"] = slices.DeleteFunc(ids, func(v string) bool { return v == id })
		if len(access) == 0 {
			delete(app.Normalized, "privateEndpointAccess")
			delete(app.Normalized, "privateLinkEndpointIds")
		}
		if err := inventory.PutAsset(ctx, app); err != nil {
			return err
		}
	}
	return nil
}

// Only VPC group deletion authorizes removing a retained application's access.
// Unproven uses remain ordinary cross-scope blockers.
func planESDisconnects(input plan.Input, result *plan.Result) {
	type vpcKey struct {
		connection asset.ConnectionID
		region, id string
	}
	selected := map[vpcKey]bool{}
	for _, selector := range input.Selectors {
		if selector.Kind != plan.SelectorGroup {
			continue
		}
		focus, err := topology.ParseFocusKey(selector.GroupKey)
		if err == nil && focus.Kind == topology.FocusVPC {
			selected[vpcKey{selector.ConnectionID, focus.RegionID, focus.VPCID}] = true
		}
	}
	if len(selected) == 0 {
		return
	}
	byID := make(map[asset.AssetID]asset.Asset, len(input.Assets))
	for _, value := range input.Assets {
		byID[value.ID] = value
	}
	exclude := map[asset.AssetID]bool{}
	for _, id := range input.ResolvedAssetIDs {
		exclude[id] = true
	}
	for _, policy := range input.Protections {
		if policy.Protected {
			exclude[policy.AssetID] = true
		}
	}
	deletingVPC := map[vpcKey]bool{}
	for _, step := range result.Steps {
		if step.Action != "delete" {
			continue
		}
		exclude[step.AssetID] = true
		value := byID[step.AssetID]
		key := vpcKey{value.Identity.ConnectionID, value.Location, value.Identity.NativeID}
		if value.Identity.NativeType == "ACS::VPC::VPC" && selected[key] {
			deletingVPC[key] = true
		}
	}
	managed := map[asset.AssetID]string{}
	for _, b := range input.LifecycleBindings {
		if b.ClosedAt != nil || b.EvidenceSource != "es-serverless:ListEndpoints" || b.Authority != graph.AuthorityAuthoritative ||
			b.Ownership != graph.OwnershipExclusive || b.CleanupPolicy != graph.CleanupDelegate {
			continue
		}
		ep, pl := byID[b.ControllerAssetID], byID[b.ManagedAssetID]
		vpc := normalizedAssetString(ep.Normalized, "vpcId")
		if ep.Identity.NativeType == esServerlessEndpoint && deletingVPC[vpcKey{ep.Identity.ConnectionID, ep.Location, vpc}] &&
			pl.Identity.NativeType == "ACS::PrivateLink::VpcEndpoint" && sameESRegion(ep, pl) && pl.ClosedAt == nil &&
			pl.Identity.NativeID == normalizedAssetString(ep.Normalized, "privateLinkEndpointId") && normalizedAssetString(pl.Normalized, "vpcId") == vpc {
			managed[ep.ID] = pl.Identity.NativeID
		}
	}
	if len(managed) == 0 {
		return
	}
	uses := map[asset.AssetID][]asset.PrivateEndpointAccess{}
	for _, r := range input.Relationships {
		pl := managed[r.TargetAssetID]
		if pl == "" || !esAccessRelationship(r) || exclude[r.SourceAssetID] || r.Evidence["pvl_endpoint_id"] != pl {
			continue
		}
		app := byID[r.SourceAssetID]
		if !sameESRegion(byID[r.TargetAssetID], app) || app.Identity.NativeType != esServerlessApp || app.ClosedAt != nil || app.Dirty {
			continue
		}
		access, _ := app.Normalized["privateEndpointAccess"].(map[string]any)
		types := normalizedStrings(access[pl])
		if len(types) == 0 || !slices.Equal(types, normalizedStrings(r.Evidence["access_types"])) ||
			slices.ContainsFunc(types, func(t string) bool { return t != "PRIVATE_ES" && t != "PRIVATE_KIBANA" }) {
			continue
		}
		ref := asset.PrivateEndpointAccess{AppAssetID: app.ID, AppID: app.Identity.NativeID, AppName: normalizedAssetString(app.Normalized, "name"), InstanceID: normalizedAssetString(app.Normalized, "instanceId"), Types: types}
		if ref.AppID == "" || ref.InstanceID == "" || ref.AppName == "" {
			continue
		}
		uses[r.TargetAssetID] = append(uses[r.TargetAssetID], ref)
	}
	// The solver emits topological order. Only serialize steps that rewrite
	// the same application's full private network list.
	previous := map[asset.AssetID]plan.StepID{}
	for i := range result.Steps {
		step := &result.Steps[i]
		if step.Action != "delete" {
			continue
		}
		for _, ref := range uses[step.AssetID] {
			if prior := previous[ref.AppAssetID]; prior == step.ID {
				continue
			} else if prior != "" && !slices.Contains(step.DependsOn, prior) {
				step.DependsOn = append(step.DependsOn, prior)
			}
			previous[ref.AppAssetID] = step.ID
			step.DisconnectAccess = append(step.DisconnectAccess, ref)
			var names []string
			if slices.Contains(ref.Types, "PRIVATE_ES") {
				names = append(names, "Elasticsearch")
			}
			if slices.Contains(ref.Types, "PRIVATE_KIBANA") {
				names = append(names, "Kibana")
			}
			access := strings.Join(names, " / ")
			epID := byID[step.AssetID].Identity.NativeID
			result.Warnings = append(result.Warnings, plan.Warning{
				Code: plan.WarningPrivateEndpointDisconnect, AssetID: step.AssetID,
				Message:  fmt.Sprintf("Keep application %s and disconnect its private %s access through endpoint %s.", ref.AppName, access, epID),
				Evidence: map[string]any{"app_name": ref.AppName, "app_id": ref.AppID, "endpoint_id": epID, "private_link_endpoint_id": managed[step.AssetID], "access": access},
			})
		}
	}
}
