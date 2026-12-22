package alicloud

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/loomx-ai/steward/internal/core/asset"
	"github.com/loomx-ai/steward/internal/provider/contracts"
)

const (
	ESServerlessAppNativeType      = "ACS::ElasticsearchServerless::App"
	ESServerlessEndpointNativeType = "ACS::ElasticsearchServerless::Endpoint"
)

func normalizeESServerlessEndpoint(normalized map[string]any) {
	if created, ok := integerValue(normalized["createdAt"]); ok && created > 0 {
		normalized["createdAt"] = time.Unix(int64(created), 0).UTC().Format(time.RFC3339)
	}
	if ids := stringValues(valueAtPath(normalized, "endpointZones.*.vSwitchId")); len(ids) > 0 {
		normalized["vSwitchIds"] = uniqueSortedStrings(ids)
	}
}

// An app can use different endpoints for Elasticsearch and Kibana, possibly in
// several VPCs. Keep the associations without assigning the app to any VPC or
// copying access lists and domains from GetApp into the topology.
func enrichESServerlessAppTopology(items []contracts.InventoryItem, details map[string]map[string]any) []contracts.InventoryItem {
	return enrichTopologyItems(items, ESServerlessAppNativeType, details, func(detail map[string]any) map[string]any {
		accesses := map[string][]string{}
		for _, raw := range anySlice(detail["privateNetwork"]) {
			entry, _ := raw.(map[string]any)
			id := strings.TrimSpace(stringValue(entry["pvlEndpointId"]))
			kind := stringValue(entry["type"])
			if id == "" || (kind != "PRIVATE_ES" && kind != "PRIVATE_KIBANA") {
				continue
			}
			if enabled, present := entry["enabled"]; present && !boolValue(enabled) {
				continue
			}
			accesses[id] = appendUniqueString(accesses[id], kind)
		}
		normalized := map[string]any{}
		if len(accesses) > 0 {
			refs := map[string]any{}
			for id, kinds := range accesses {
				refs[id] = uniqueSortedStrings(kinds)
			}
			normalized["privateEndpointAccess"] = refs
			normalized["privateLinkEndpointIds"] = slices.Sorted(maps.Keys(refs))
		}
		return normalized
	})
}

// A missing or partial response is not evidence that an object disappeared.
// The normal action reader also checks appId / endpointId against the scan.
func verifyESServerlessRead(value asset.Asset, data map[string]any) error {
	switch value.Identity.NativeType {
	case ESServerlessAppNativeType:
		app, ok := data["result"].(map[string]any)
		if !ok || stringValue(app["appName"]) != stringValue(value.Normalized["name"]) || stringValue(app["appName"]) == "" {
			return fmt.Errorf("Elasticsearch Serverless GetApp did not return the requested application")
		}
		if expected := stringValue(value.Normalized["instanceId"]); expected != "" && stringValue(app["instanceId"]) != expected {
			return fmt.Errorf("Elasticsearch Serverless application instance changed since inventory")
		}
	case ESServerlessEndpointNativeType:
		total, ok := integerValue(data["totalCount"])
		entries, list := productAPIListValue(data["result"])
		if !ok || total < 0 || total > 1 || total != len(entries) || (!list && data["result"] != nil) {
			return fmt.Errorf("incomplete Elasticsearch Serverless endpoint lookup")
		}
		if total == 1 {
			ep, _ := entries[0].(map[string]any)
			expected := stringValue(value.Normalized["privateLinkEndpointId"])
			if expected == "" || stringValue(ep["resourceId"]) != expected {
				return fmt.Errorf("Elasticsearch Serverless endpoint PrivateLink resource changed since inventory")
			}
			if vpc := stringValue(value.Normalized["vpcId"]); vpc != "" && stringValue(ep["vpcId"]) != vpc {
				return fmt.Errorf("Elasticsearch Serverless endpoint VPC changed since inventory")
			}
		}
	}
	return nil
}
