package alicloud

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/loomx-ai/steward/internal/core/asset"
	"github.com/loomx-ai/steward/internal/provider/contracts"
)

const (
	esGetApp = "AlibabaCloud.ElasticsearchServerless.GetApp"
	// The OpenAPI operation is spelled differently from the RAM action.
	esUpdatePrivateNetwork = "AlibabaCloud.ElasticsearchServerless.UpdatePrivateNetwrok"
)

func (h *ResourceAction) disconnectESAccess(ctx context.Context, request contracts.ActionRequest) error {
	endpoint := stringValue(request.Asset.Normalized["privateLinkEndpointId"])
	vpc := stringValue(request.Asset.Normalized["vpcId"])
	if h.nativeType != ESServerlessEndpointNativeType || endpoint == "" || vpc == "" {
		return fmt.Errorf("missing reviewed Elasticsearch Serverless endpoint or VPC")
	}
	for _, ref := range request.DisconnectAccess {
		if err := h.disconnectESApp(ctx, ref, endpoint, vpc); err != nil {
			// The worker treats a not-found result on a delete as absence of the
			// endpoint. Failure to read or update an application cannot prove that.
			if isNotFound(err) {
				return fmt.Errorf("Elasticsearch Serverless application %q no longer matches inventory, rescan before cleanup", ref.AppName)
			}
			return fmt.Errorf("disconnect private access for application %q: %w", ref.AppName, err)
		}
	}
	return nil
}

func (h *ResourceAction) disconnectESApp(ctx context.Context, ref asset.PrivateEndpointAccess, endpoint, vpc string) error {
	if ref.AppAssetID == "" || ref.AppName == "" || ref.AppID == "" || ref.InstanceID == "" || len(ref.Types) == 0 {
		return fmt.Errorf("incomplete reviewed application identity")
	}
	invoke := func(operation string, parameters map[string]any) (contracts.InvocationResult, error) {
		return h.provider.Invoke(ctx, contracts.Invocation{
			ConnectionID: h.connectionID, Operation: operation, Scope: map[string]string{"region": h.region}, Parameters: parameters,
		})
	}
	read := func() (map[string]any, error) {
		response, err := invoke(esGetApp, map[string]any{"appName": ref.AppName, "detailed": true})
		if err != nil {
			return nil, err
		}
		app, _ := response.Data["result"].(map[string]any)
		if app["appName"] != ref.AppName || app["appId"] != ref.AppID || app["instanceId"] != ref.InstanceID {
			return nil, fmt.Errorf("application identity changed since inventory")
		}
		return app, nil
	}
	app, err := read()
	if err != nil {
		return err
	}
	if app["status"] != "ACTIVE" {
		return fmt.Errorf("application is not active")
	}
	body, unchanged, err := esPrivateNetworkUpdate(app, ref.Types, endpoint, vpc)
	if err != nil || len(body) == 0 {
		return err
	}
	if _, err = invoke(esUpdatePrivateNetwork, map[string]any{"appName": ref.AppName, "body": body}); err != nil {
		return err
	}

	// A successful update can still be converging. Never delete the endpoint
	// until GetApp confirms both disconnection and preservation of other access.
	for attempt := 0; attempt < 8; attempt++ {
		if attempt != 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		}
		app, err = read()
		if err != nil {
			return err
		}
		if app["status"] != "ACTIVE" {
			continue
		}
		pending, current, err := esPrivateNetworkUpdate(app, ref.Types, endpoint, vpc)
		if err != nil {
			return err
		}
		if current != unchanged {
			return fmt.Errorf("other private or public access changed during disconnection, check the application before retrying")
		}
		if len(pending) == 0 {
			return nil
		}
	}
	return fmt.Errorf("application has not confirmed removal of private access through %s", endpoint)
}

// UpdatePrivateNetwrok replaces the private network list. Project only writable
// fields and preserve all other endpoints, including their current allowlists.
func esPrivateNetworkUpdate(app map[string]any, types []string, endpoint, vpc string) ([]any, string, error) {
	entries, ok := productAPIListValue(app["privateNetwork"])
	if !ok {
		return nil, "", fmt.Errorf("incomplete application private network list")
	}
	var disable, keep, retained []any
	seen := map[[2]string]bool{}
	for _, raw := range entries {
		entry, _ := raw.(map[string]any)
		id, _ := entry["pvlEndpointId"].(string)
		network, _ := entry["vpcId"].(string)
		kind, _ := entry["type"].(string)
		key := [2]string{id, kind}
		enabled := stringValue(entry["enabled"])
		if id == "" || network == "" || (kind != "PRIVATE_ES" && kind != "PRIVATE_KIBANA") || seen[key] || (enabled != "true" && enabled != "false") {
			return nil, "", fmt.Errorf("unrecognized or duplicate private network configuration")
		}
		seen[key] = true
		item := map[string]any{"type": kind, "pvlEndpointId": id, "vpcId": network, "enabled": enabled == "true"}
		if id == endpoint {
			if network != vpc || (enabled == "true" && !slices.Contains(types, kind)) {
				return nil, "", fmt.Errorf("endpoint access changed since inventory, rescan before cleanup")
			}
			if enabled == "true" {
				item["enabled"] = false
				disable = append(disable, item)
			}
			continue
		}
		if groups, exists := entry["whiteIpGroup"]; exists {
			list, valid := productAPIListValue(groups)
			if !valid {
				return nil, "", fmt.Errorf("invalid private access list")
			}
			writable := make([]any, 0, len(list))
			for _, rawGroup := range list {
				group, _ := rawGroup.(map[string]any)
				ips, valid := productAPIListValue(group["ips"])
				name, _ := group["groupName"].(string)
				if name == "" || !valid || slices.ContainsFunc(ips, func(ip any) bool { s, ok := ip.(string); return !ok || s == "" }) {
					return nil, "", fmt.Errorf("incomplete private access list")
				}
				writable = append(writable, map[string]any{"groupName": name, "ips": ips})
			}
			item["whiteIpGroup"] = writable
		} else if enabled == "true" {
			return nil, "", fmt.Errorf("missing private access list for retained endpoint")
		}
		keep = append(keep, item)
		retained = append(retained, entry)
	}
	state, err := esNetworkState(map[string]any{"network": app["network"], "privateNetwork": retained})
	if err != nil || len(disable) == 0 {
		return nil, string(state), err
	}
	return append(disable, keep...), string(state), nil
}

// GetApp can reorder networks, allowlist groups and addresses after a write.
// Compare their content without storing it in the cleanup task or logs.
func esNetworkState(value any) (json.RawMessage, error) {
	switch v := value.(type) {
	case map[string]any:
		fields := make(map[string]json.RawMessage, len(v))
		for key, item := range v {
			part, err := esNetworkState(item)
			if err != nil {
				return nil, err
			}
			fields[key] = part
		}
		value = fields
	case []any:
		entries := make([]json.RawMessage, 0, len(v))
		for _, item := range v {
			part, err := esNetworkState(item)
			if err != nil {
				return nil, err
			}
			entries = append(entries, part)
		}
		slices.SortFunc(entries, func(a, b json.RawMessage) int { return bytes.Compare(a, b) })
		value = entries
	}
	return json.Marshal(value)
}
