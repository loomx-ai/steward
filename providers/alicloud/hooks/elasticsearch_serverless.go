package hooks

import (
	"strings"

	"github.com/loomx-ai/steward/internal/app/governance"
	"github.com/loomx-ai/steward/internal/core/asset"
	"github.com/loomx-ai/steward/internal/core/graph"
	"github.com/loomx-ai/steward/providers/alicloud"
)

const (
	esEndpointSource = "es-serverless:ListEndpoints"
	esAppSource      = "es-serverless:GetApp"
)

// GetApp identifies the physical PrivateLink endpoint, not the service endpoint.
// Join on the scoped resourceId returned by ListEndpoints. Names and tags are
// not evidence of ownership, and an app only uses (never owns) an endpoint.
func contributeESServerless(result *governance.Contribution, ordered []asset.Asset, byID assetsByNativeID) {
	owners := assetsByNativeID{}
	for _, endpoint := range ordered {
		if endpoint.Identity.Provider != asset.ProviderAliCloud || endpoint.Identity.NativeType != alicloud.ESServerlessEndpointNativeType || endpoint.ClosedAt != nil {
			continue
		}
		id := strings.TrimSpace(normalizedScalar(endpoint.Normalized["privateLinkEndpointId"]))
		if id != "" {
			owners[id] = append(owners[id], endpoint)
		}
	}
	for _, value := range ordered {
		if value.Identity.Provider != asset.ProviderAliCloud || value.ClosedAt != nil {
			continue
		}
		switch value.Identity.NativeType {
		case alicloud.ESServerlessEndpointNativeType:
			contributeESServerlessEndpoint(result, value, byID, owners)
		case alicloud.ESServerlessAppNativeType:
			contributeESServerlessApp(result, value, byID, owners)
		}
	}
}

func contributeESServerlessEndpoint(result *governance.Contribution, endpoint asset.Asset, byID, owners assetsByNativeID) {
	id := strings.TrimSpace(normalizedScalar(endpoint.Normalized["privateLinkEndpointId"]))
	if id == "" {
		return
	}
	evidence := map[string]any{"source": esEndpointSource, "endpoint_id": endpoint.Identity.NativeID, "resource_id": id}
	pl, found := resolveScopedAsset(endpoint, privateLinkEndpointNativeType, id, byID)
	_, unique := resolveScopedAsset(endpoint, alicloud.ESServerlessEndpointNativeType, id, owners)
	if !unique && found && pl.ClosedAt == nil {
		// Conflicting owners cannot authorize deletion in either direction.
		result.Unresolved = append(result.Unresolved, graph.UnresolvedReference{
			Provider: pl.Identity.Provider, ConnectionID: pl.Identity.ConnectionID,
			NativeType: endpoint.Identity.NativeType, NativeID: endpoint.Identity.NativeID,
			ControllerID: pl.ID, Relationship: graph.RelationshipConnectedTo,
			Evidence: evidence, BlocksCleanup: true,
		})
	}
	if !found || !unique || pl.ClosedAt != nil {
		result.Unresolved = append(result.Unresolved, graph.UnresolvedReference{
			Provider: endpoint.Identity.Provider, ConnectionID: endpoint.Identity.ConnectionID,
			NativeType: privateLinkEndpointNativeType, NativeID: id,
			ControllerID: endpoint.ID, Relationship: graph.RelationshipConnectedTo,
			Evidence: evidence, BlocksCleanup: true,
		})
		return
	}
	evidence["delete_by_default"] = true
	evidence["lifecycle_kind"] = "es_serverless_endpoint"
	evidence[graph.LifecycleEvidenceControllerDeleteGuaranteed] = true
	evidence[graph.LifecycleEvidenceWaitUntilAbsentBeforeDependents] = true
	evidence[graph.LifecycleEvidenceWaitTimeoutSeconds] = 300
	evidence[graph.LifecycleEvidenceWaitPollSeconds] = 2
	result.Relationships = append(result.Relationships, graph.Relationship{
		SourceAssetID: pl.ID, TargetAssetID: endpoint.ID, Type: graph.RelationshipConnectedTo,
		Source: esEndpointSource, Evidence: evidence, Confidence: 1,
	})
	result.Bindings = append(result.Bindings, graph.LifecycleBinding{
		ControllerAssetID: endpoint.ID, ManagedAssetID: pl.ID, Authority: graph.AuthorityAuthoritative,
		Ownership: graph.OwnershipExclusive, CleanupPolicy: graph.CleanupDelegate, DirectCleanupAllowed: false,
		EvidenceSource: esEndpointSource, Evidence: evidence, Confidence: 1,
	})
}

func contributeESServerlessApp(result *governance.Contribution, app asset.Asset, byID, owners assetsByNativeID) {
	access, _ := app.Normalized["privateEndpointAccess"].(map[string]any)
	for _, id := range normalizedStrings(app.Normalized["privateLinkEndpointIds"]) {
		evidence := map[string]any{"source": esAppSource, "pvl_endpoint_id": id, "access_types": normalizedStrings(access[id])}
		owner, found := resolveScopedAsset(app, alicloud.ESServerlessEndpointNativeType, id, owners)
		// Order deletion against the service endpoint. If it was not scanned,
		// retain the dependency on the physical endpoint alone.
		relation := graph.RelationshipUses
		if found {
			result.Relationships = append(result.Relationships, graph.Relationship{
				SourceAssetID: app.ID, TargetAssetID: owner.ID, Type: graph.RelationshipUses,
				Source: esAppSource, Evidence: evidence, Confidence: 1,
			})
			relation = graph.RelationshipConnectedTo
		}
		if pl, ok := resolveScopedAsset(app, privateLinkEndpointNativeType, id, byID); ok && pl.ClosedAt == nil {
			result.Relationships = append(result.Relationships, graph.Relationship{
				SourceAssetID: app.ID, TargetAssetID: pl.ID, Type: relation,
				Source: esAppSource, Evidence: evidence, Confidence: 1,
			})
		} else {
			result.Unresolved = append(result.Unresolved, graph.UnresolvedReference{
				Provider: app.Identity.Provider, ConnectionID: app.Identity.ConnectionID, NativeType: privateLinkEndpointNativeType,
				NativeID: id, ControllerID: app.ID, Relationship: relation, Evidence: evidence,
			})
		}
	}
}
