package alicloud

import (
	"context"
	"reflect"
	"testing"

	"github.com/loomx-ai/steward/internal/app/inventory"
	"github.com/loomx-ai/steward/internal/core/asset"
	"github.com/loomx-ai/steward/internal/core/execution"
	"github.com/loomx-ai/steward/internal/provider/contracts"
)

func TestESServerlessInventoryAndPrivateAccess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	factory := &runtimeFactory{}
	runtime, err := newRuntime(&credentialSource{wantConnection: "connection-a", value: contracts.Credential{Values: map[string]string{"access_key_id": "id", "access_key_secret": "secret"}}}, factory)
	if err != nil {
		t.Fatal(err)
	}
	app := runtime.resourceKind(ESServerlessAppNativeType)
	endpoint := runtime.resourceKind(ESServerlessEndpointNativeType)
	target := asset.ScanTarget{Kind: asset.ScanTargetVPC, RegionID: "cn-beijing", NativeID: "vpc-a"}
	request := contracts.InventoryRequest{ConnectionID: "connection-a", Scope: asset.Scope{Kind: asset.ScopeRegion, NativeID: target.RegionID}, NetworkTarget: &target, ResourceKind: &app, Limit: 100}
	factory.invokeResult = contracts.InvocationResult{Data: map[string]any{"totalCount": 1, "result": []any{
		map[string]any{"appName": "search", "appId": "search-abc", "instanceId": "i-search", "status": "ACTIVE"},
	}}}
	apps, err := runtime.List(ctx, request)
	if err != nil || !apps.Complete || len(apps.Items) != 1 || apps.Items[0].NativeID != "search-abc" || apps.Items[0].Name != "search" ||
		factory.invocation.Operation != "AlibabaCloud.ElasticsearchServerless.ListApps" || factory.invocation.Parameters["pageSize"] != 10 || factory.invocation.Parameters["pageNumber"] != 1 {
		t.Fatalf("app query=%+v count=%d error=%v", factory.invocation, len(apps.Items), err)
	}
	detail := map[string]any{"appId": "search-abc", "privateNetwork": []any{
		map[string]any{"pvlEndpointId": "ep-a", "type": "PRIVATE_KIBANA", "enabled": true, "vpcId": "vpc-a"},
		map[string]any{"pvlEndpointId": "ep-a", "type": "PRIVATE_ES", "enabled": true},
		map[string]any{"pvlEndpointId": "ep-a", "type": "PRIVATE_ES", "enabled": true},
		map[string]any{"pvlEndpointId": "ep-b", "type": "PRIVATE_ES", "enabled": true},
		map[string]any{"pvlEndpointId": "ep-c", "type": "PRIVATE_ES", "enabled": false},
		map[string]any{"type": "PRIVATE_ES", "enabled": true},
	}}
	factory.invokeResult = contracts.InvocationResult{Data: map[string]any{"result": detail}}
	enriched, err := runtime.EnrichInventoryBatch(ctx, request, apps.Items)
	if err != nil {
		t.Fatal(err)
	}
	fields := enriched[0].Normalized
	if factory.invocation.Operation != "AlibabaCloud.ElasticsearchServerless.GetApp" || factory.invocation.Parameters["appName"] != "search" || factory.invocation.Parameters["detailed"] != true ||
		fields["vpcId"] != nil || fields["privateNetwork"] != nil || !reflect.DeepEqual(fields["privateLinkEndpointIds"], []string{"ep-a", "ep-b"}) ||
		!reflect.DeepEqual(fields["privateEndpointAccess"], map[string]any{"ep-a": []string{"PRIVATE_ES", "PRIVATE_KIBANA"}, "ep-b": []string{"PRIVATE_ES"}}) {
		t.Fatalf("detail query=%+v normalized=%+v", factory.invocation, fields)
	}
	detail["appId"] = "search-recreated"
	if _, err = runtime.EnrichInventoryBatch(ctx, request, apps.Items); err == nil {
		t.Fatal("accepted detail for a different app")
	}

	request.ResourceKind = &endpoint
	factory.invokeResult = contracts.InvocationResult{Data: map[string]any{"totalCount": 1, "result": []any{
		map[string]any{"type": "VPC", "endpointId": "essep-a", "name": "access", "resourceId": "ep-a", "vpcId": "vpc-a", "created": 1701259721,
			"endpointZones": []any{map[string]any{"vSwitchId": "vsw-a"}, map[string]any{"vSwitchId": "vsw-b"}}},
	}}}
	endpoints, err := runtime.List(ctx, request)
	if err != nil || len(endpoints.Items) != 1 {
		t.Fatalf("endpoint count=%d err=%v", len(endpoints.Items), err)
	}
	ep := endpoints.Items[0]
	if factory.invocation.Operation != "AlibabaCloud.ElasticsearchServerless.ListEndpoints" || factory.invocation.Parameters["vpcId"] != "vpc-a" || factory.invocation.Parameters["type"] != "VPC" ||
		ep.NativeID != "essep-a" || ep.Normalized["privateLinkEndpointId"] != "ep-a" || ep.Normalized["createdAt"] != "2023-11-29T12:08:41Z" || !reflect.DeepEqual(ep.Normalized["vSwitchIds"], []string{"vsw-a", "vsw-b"}) {
		t.Fatalf("endpoint query=%+v normalized=%+v", factory.invocation, ep.Normalized)
	}
	pl := contracts.InventoryItem{NativeID: "ep-a", NativeType: endpointNativeType, Normalized: map[string]any{"vpcId": "vpc-a", "vSwitchIds": []string{"vsw-a"}}}
	for _, scope := range []asset.ScanTarget{target, {Kind: asset.ScanTargetVSwitch, NativeID: "vsw-a"}} {
		matched := inventory.FilterNetworkClosure(scope, []contracts.InventoryItem{enriched[0], ep, pl, {NativeID: "unrelated"}})
		if len(matched) != 3 || matched[0].NativeID != "search-abc" {
			t.Errorf("network target %s got %d items", scope.NativeID, len(matched))
		}
	}
	request.Scope.NativeID = "us-west-1"
	request.NetworkTarget = nil
	for _, kind := range []asset.ResourceKind{app, endpoint} {
		request.ResourceKind = &kind
		if _, err = runtime.List(ctx, request); err == nil {
			t.Fatalf("unexpected listing in unsupported region for %s", kind.NativeType)
		}
	}
}

func TestESServerlessPrivateNetworkTransport(t *testing.T) {
	t.Parallel()
	c, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	operation, ok := c.Operation(esUpdatePrivateNetwork)
	if !ok || !operation.Destructive || operation.Call.RequestBodyType != "json" {
		t.Fatal("missing private network operation")
	}
	caller := &roaCaller{responses: []map[string]any{{"body": map[string]any{"result": []any{}}}}}
	body := []any{map[string]any{"pvlEndpointId": "ep-a", "enabled": false, "type": "PRIVATE_ES", "vpcId": "vpc-a"}}
	_, err = invokeProductAPICaller(t.Context(), caller, operation, contracts.Invocation{Operation: esUpdatePrivateNetwork, Parameters: map[string]any{"appName": "search", "body": body}})
	if err != nil || len(caller.calls) != 1 {
		t.Fatalf("private network request: %v", err)
	}
	call := caller.calls[0]
	if call.action != "UpdatePrivateNetwrok" || call.method != "PUT" || call.path != "/openapi/es-serverless/instances/search/private-networks" || !reflect.DeepEqual(call.body, body) || len(call.query) != 0 {
		t.Fatalf("unexpected request: %+v", call)
	}
}

func TestESServerlessAccessListsStayOutOfJobLogs(t *testing.T) {
	t.Parallel()
	networks := []any{map[string]any{"whiteIpGroup": []any{map[string]any{"groupName": "private", "ips": []any{"10.0.0.1"}}}}}
	factory := &runtimeFactory{}
	runtime, err := newRuntime(&credentialSource{wantConnection: "connection-a", value: contracts.Credential{Values: map[string]string{"access_key_id": "id", "access_key_secret": "secret"}}}, factory)
	if err != nil {
		t.Fatal(err)
	}
	var logs []execution.JobLogEntry
	ctx := execution.WithJobLogSink(t.Context(), execution.JobLogSinkFunc(func(_ context.Context, entry execution.JobLogEntry) { logs = append(logs, entry) }))
	for _, op := range []string{esGetApp, esUpdatePrivateNetwork} {
		params := map[string]any{"appName": "search"}
		data := map[string]any{"result": map[string]any{"privateNetwork": networks}}
		if op == esUpdatePrivateNetwork {
			params["body"] = networks
			data["result"] = networks
		}
		factory.invokeResult = contracts.InvocationResult{RequestID: "request", Data: data}
		result, err := runtime.Invoke(ctx, contracts.Invocation{ConnectionID: "connection-a", Scope: map[string]string{"region": "cn-beijing"}, Operation: op, Parameters: params})
		if err != nil || !reflect.DeepEqual(result.Data, data) {
			t.Fatalf("invoke %s: %v", op, err)
		}
	}
	if len(logs) != 4 {
		t.Fatalf("log count %d", len(logs))
	}
	for i := 0; i < len(logs); i += 2 {
		if logs[i].Payload["appName"] != "search" || logs[i].Payload["body"] != nil || logs[i+1].Payload["result"] != nil || logs[i+1].Payload["RequestId"] != "request" {
			t.Fatal("private network log was not reduced to call metadata")
		}
	}
}
