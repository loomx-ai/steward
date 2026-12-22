package alicloud_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/loomx-ai/steward/internal/core/asset"
	"github.com/loomx-ai/steward/internal/core/execution"
	"github.com/loomx-ai/steward/internal/provider/contracts"
	"github.com/loomx-ai/steward/providers/alicloud"
)

func esDeleteRequest(kind, id string, fields map[string]any) contracts.ActionRequest {
	return contracts.ActionRequest{Asset: asset.Asset{Identity: asset.Identity{Provider: asset.ProviderAliCloud, NativeType: kind, NativeID: id}, Normalized: fields}, Action: "delete", IdempotencyKey: "step"}
}

func TestESServerlessDeleteAndVerifyAbsence(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		request                  contracts.ActionRequest
		live, deleted, absent    map[string]any
		absentErr                error
		read, remove, key, value string
	}{
		{
			request:   esDeleteRequest(alicloud.ESServerlessAppNativeType, "search-abc", map[string]any{"name": "search", "instanceId": "i-search"}),
			live:      map[string]any{"result": map[string]any{"appName": "search", "appId": "search-abc", "instanceId": "i-search", "status": "ACTIVE"}},
			deleted:   map[string]any{"result": map[string]any{"instanceId": "i-search"}},
			absentErr: &contracts.ProviderCallError{Provider: execution.ProviderError{Category: execution.ErrorNotFound}},
			read:      "GetApp", remove: "DeleteApp", key: "appName", value: "search",
		},
		{
			request: esDeleteRequest(alicloud.ESServerlessEndpointNativeType, "essep-a", map[string]any{"privateLinkEndpointId": "ep-a"}),
			live:    map[string]any{"totalCount": 1, "result": []any{map[string]any{"endpointId": "essep-a", "resourceId": "ep-a"}}},
			deleted: map[string]any{"result": true}, absent: map[string]any{"totalCount": 0, "result": []any{}},
			read: "ListEndpoints", remove: "DeleteEndpoint", key: "endpointId", value: "essep-a",
		},
	} {
		t.Run(tt.remove, func(t *testing.T) {
			ctx := context.Background()
			live := contracts.InvocationResult{Data: tt.live}
			p := &invocationProvider{results: []contracts.InvocationResult{live, live, {Data: tt.deleted, RequestID: "delete"}, live, {Data: tt.absent}}, errors: []error{nil, nil, nil, nil, tt.absentErr}}
			h, err := alicloud.NewActionHook(p, "connection-a", "cn-beijing", tt.request.Asset.Identity.NativeType)
			if err != nil {
				t.Fatal(err)
			}
			pre, err := h.Preflight(ctx, tt.request)
			if err != nil || pre.Absent {
				t.Fatalf("preflight=%v err=%v", pre, err)
			}
			result, err := h.Execute(ctx, tt.request)
			if err != nil || result.ProviderRequestID != "delete" {
				t.Fatalf("delete=%v err=%v", result, err)
			}
			wait, err := h.Wait(ctx, tt.request, result)
			if err != nil || wait.Done {
				t.Fatalf("pending=%v err=%v", wait, err)
			}
			wait, err = h.Wait(ctx, tt.request, result)
			if err != nil || !wait.Done {
				t.Fatalf("absent=%v err=%v", wait, err)
			}
			for i, call := range p.invocations {
				op := tt.read
				if i == 2 {
					op = tt.remove
				}
				if call.Operation != "AlibabaCloud.ElasticsearchServerless."+op || call.Scope["region"] != "cn-beijing" {
					t.Fatalf("call %d: %+v", i, call)
				}
				if op == "ListEndpoints" {
					if call.Parameters["resourceId"] != "ep-a" || call.Parameters["type"] != "VPC" {
						t.Fatalf("unfiltered read: %+v", call)
					}
				} else if call.Parameters[tt.key] != tt.value {
					t.Fatalf("wrong selector: %+v", call)
				}
			}
		})
	}
}

func TestESServerlessRejectsReplacedOrUnverifiedTargets(t *testing.T) {
	t.Parallel()
	app := esDeleteRequest(alicloud.ESServerlessAppNativeType, "search-abc", map[string]any{"name": "search", "instanceId": "i-search"})
	endpoint := esDeleteRequest(alicloud.ESServerlessEndpointNativeType, "essep-a", map[string]any{"privateLinkEndpointId": "ep-a"})
	for _, tt := range []struct {
		request contracts.ActionRequest
		data    map[string]any
	}{
		{app, map[string]any{"result": map[string]any{"appName": "search", "appId": "search-other", "instanceId": "i-search"}}},
		{app, map[string]any{"result": map[string]any{"appName": "search", "appId": "search-abc", "instanceId": "i-other"}}},
		{app, map[string]any{}},
		{endpoint, map[string]any{"totalCount": 1, "result": []any{map[string]any{"endpointId": "essep-a", "resourceId": "ep-other"}}}},
		{endpoint, map[string]any{"totalCount": 1, "result": []any{map[string]any{"endpointId": "essep-other", "resourceId": "ep-a"}}}},
		{endpoint, map[string]any{"totalCount": 1, "result": []any{}}},
		{endpoint, map[string]any{}},
	} {
		p := &invocationProvider{results: []contracts.InvocationResult{{Data: tt.data}}}
		h, err := alicloud.NewActionHook(p, "connection-a", "cn-beijing", tt.request.Asset.Identity.NativeType)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = h.Execute(context.Background(), tt.request); err == nil || len(p.invocations) != 1 {
			t.Errorf("accepted invalid response: %v", tt.data)
		}
	}
}

func TestESServerlessEndpointDeleteReceipts(t *testing.T) {
	t.Parallel()
	endpoint := esDeleteRequest(alicloud.ESServerlessEndpointNativeType, "essep-a", map[string]any{"privateLinkEndpointId": "ep-a"})
	for _, tc := range []struct {
		result   any
		accepted bool
	}{{"essep-a", true}, {"essep-other", false}, {"ep-a", false}, {false, false}, {nil, false}} {
		p := &invocationProvider{results: []contracts.InvocationResult{
			{Data: map[string]any{"totalCount": 1, "result": []any{map[string]any{"endpointId": "essep-a", "resourceId": "ep-a"}}}},
			{Data: map[string]any{"result": tc.result}},
		}}
		h, err := alicloud.NewActionHook(p, "connection-a", "cn-beijing", alicloud.ESServerlessEndpointNativeType)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = h.Execute(context.Background(), endpoint); (err == nil) != tc.accepted {
			t.Errorf("DeleteEndpoint result=%v, accepted=%v, error=%v", tc.result, tc.accepted, err)
		}
	}
}

func TestProtectedPrivateLinkEndpointOnlyAllowsReadback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	live := contracts.InvocationResult{Data: map[string]any{"Endpoints": []any{map[string]any{"EndpointId": "ep-a", "ProtectedEnabled": true, "EndpointStatus": "Active"}}}}
	p := &invocationProvider{results: []contracts.InvocationResult{live, live, live}}
	h, err := alicloud.NewPrivateLinkEndpointHook(p, "connection-a", "cn-beijing")
	if err != nil {
		t.Fatal(err)
	}
	request := esDeleteRequest("ACS::PrivateLink::VpcEndpoint", "ep-a", nil)
	_, preflight := h.Preflight(ctx, request)
	_, execute := h.Execute(ctx, request)
	for _, err := range []error{preflight, execute} {
		var providerErr *contracts.ProviderCallError
		if !errors.As(err, &providerErr) || providerErr.Provider.Category != execution.ErrorProtected || providerErr.Provider.Code != "EndpointProtected" {
			t.Fatalf("expected protection error: %v", err)
		}
	}
	if rb, err := h.Readback(ctx, request); err != nil || !rb.Exists {
		t.Fatalf("readback=%+v err=%v", rb, err)
	}
	for _, call := range p.invocations {
		if call.Operation != "AlibabaCloud.PrivateLink.ListVpcEndpoints" {
			t.Fatalf("unexpected operation: %s", call.Operation)
		}
	}
}

func esAccessRequest() contracts.ActionRequest {
	req := esDeleteRequest(alicloud.ESServerlessEndpointNativeType, "essep-a", map[string]any{"privateLinkEndpointId": "ep-a", "vpcId": "vpc-a"})
	req.DisconnectAccess = []asset.PrivateEndpointAccess{{AppAssetID: "app", AppID: "search-abc", AppName: "search", InstanceID: "i-search", Types: []string{"PRIVATE_ES", "PRIVATE_KIBANA"}}}
	return req
}

func esEndpointResult() contracts.InvocationResult {
	return contracts.InvocationResult{Data: map[string]any{"totalCount": 1, "result": []any{map[string]any{"endpointId": "essep-a", "resourceId": "ep-a", "vpcId": "vpc-a"}}}}
}

func esAppResult(entries ...any) contracts.InvocationResult {
	return contracts.InvocationResult{Data: map[string]any{"result": map[string]any{"appId": "search-abc", "appName": "search", "instanceId": "i-search", "status": "ACTIVE", "network": []any{map[string]any{"enabled": true, "type": "PUBLIC_ES"}}, "privateNetwork": entries}}}
}

func esAccessEntry(id, vpc, kind string) map[string]any {
	return map[string]any{"type": kind, "enabled": true, "pvlEndpointId": id, "vpcId": vpc, "port": 9200, "domain": "private.example", "ssoEnabled": true, "whiteIpGroup": []any{
		map[string]any{"groupName": "first", "ips": []any{"10.0.0.1", "10.0.0.2"}},
		map[string]any{"groupName": "other", "ips": []any{"10.0.0.3"}},
	}}
}

func TestESServerlessDetachBeforeEndpointDelete(t *testing.T) {
	t.Parallel()
	req := esAccessRequest()
	keep := esAccessEntry("ep-b", "vpc-b", "PRIVATE_ES")
	before := esAppResult(esAccessEntry("ep-a", "vpc-a", "PRIVATE_ES"), keep, esAccessEntry("ep-a", "vpc-a", "PRIVATE_KIBANA"))
	kept := esAccessEntry("ep-b", "vpc-b", "PRIVATE_ES")
	groups := kept["whiteIpGroup"].([]any)
	groups[0].(map[string]any)["ips"] = []any{"10.0.0.2", "10.0.0.1"}
	groups[0], groups[1] = groups[1], groups[0]
	after := esAppResult(kept)
	deleted := contracts.InvocationResult{Data: map[string]any{"result": "essep-a"}, RequestID: "delete"}
	p := &invocationProvider{results: []contracts.InvocationResult{esEndpointResult(), before, after, after, deleted}}
	hook, err := alicloud.NewActionHook(p, "connection-a", "cn-beijing", alicloud.ESServerlessEndpointNativeType)
	if err != nil {
		t.Fatal(err)
	}
	res, err := hook.Execute(t.Context(), req)
	if err != nil || res.ProviderRequestID != "delete" || len(p.invocations) != 5 {
		t.Fatalf("calls=%d result=%+v err=%v", len(p.invocations), res, err)
	}
	for i, op := range []string{"ListEndpoints", "GetApp", "UpdatePrivateNetwrok", "GetApp", "DeleteEndpoint"} {
		call := p.invocations[i]
		if call.Operation != "AlibabaCloud.ElasticsearchServerless."+op || call.ConnectionID != "connection-a" || call.Scope["region"] != "cn-beijing" {
			t.Fatalf("call %d: %v", i, call)
		}
		if op == "GetApp" && (call.Parameters["detailed"] != true || call.Parameters["appName"] != "search") {
			t.Fatal("incomplete lookup")
		}
	}
	want := map[string]any{"appName": "search", "body": []any{
		map[string]any{"pvlEndpointId": "ep-a", "vpcId": "vpc-a", "type": "PRIVATE_ES", "enabled": false},
		map[string]any{"pvlEndpointId": "ep-a", "vpcId": "vpc-a", "type": "PRIVATE_KIBANA", "enabled": false},
		map[string]any{"pvlEndpointId": "ep-b", "vpcId": "vpc-b", "type": "PRIVATE_ES", "enabled": true, "whiteIpGroup": keep["whiteIpGroup"]},
	}}
	if !reflect.DeepEqual(p.invocations[2].Parameters, want) {
		t.Fatalf("unexpected update: %+v", p.invocations[2].Parameters)
	}
	// Retrying after a successful disconnection and a failed delete only reads the application.
	p.invocations = nil
	p.results = []contracts.InvocationResult{esEndpointResult(), after, deleted}
	if _, err := hook.Execute(t.Context(), req); err != nil || len(p.invocations) != 3 || p.invocations[2].Operation != "AlibabaCloud.ElasticsearchServerless.DeleteEndpoint" {
		t.Fatalf("retry err=%v calls=%d", err, len(p.invocations))
	}
}

func TestESServerlessUnsafeDisconnectStopsEndpointDeletion(t *testing.T) {
	t.Parallel()
	active := esAccessEntry("ep-a", "vpc-a", "PRIVATE_ES")
	other := esAccessEntry("ep-b", "vpc-b", "PRIVATE_ES")
	before := esAppResult(active, other)
	replaced := esAppResult(active)
	replaced.Data["result"].(map[string]any)["instanceId"] = "i-replaced"
	changedPublic := esAppResult(other)
	changedPublic.Data["result"].(map[string]any)["network"] = []any{}
	missing := esAccessEntry("ep-b", "vpc-b", "PRIVATE_ES")
	delete(missing, "whiteIpGroup")
	wrongVPC := esEndpointResult()
	wrongVPC.Data["result"].([]any)[0].(map[string]any)["vpcId"] = "vpc-other"
	absent := &contracts.ProviderCallError{Provider: execution.ProviderError{Category: execution.ErrorNotFound}}
	for _, tt := range []struct {
		name      string
		responses []contracts.InvocationResult
		failure   error
	}{
		{"different endpoint VPC", []contracts.InvocationResult{wrongVPC}, nil},
		{"replaced app", []contracts.InvocationResult{esEndpointResult(), replaced}, nil},
		{"missing app", []contracts.InvocationResult{esEndpointResult(), {}}, absent},
		{"different connection VPC", []contracts.InvocationResult{esEndpointResult(), esAppResult(esAccessEntry("ep-a", "vpc-x", "PRIVATE_ES"))}, nil},
		{"missing retained access list", []contracts.InvocationResult{esEndpointResult(), esAppResult(active, missing)}, nil},
		{"additional access type", []contracts.InvocationResult{esEndpointResult(), esAppResult(active, esAccessEntry("ep-a", "vpc-a", "PRIVATE_KIBANA"))}, nil},
		{"update failed", []contracts.InvocationResult{esEndpointResult(), before, {}}, absent},
		{"missing readback", []contracts.InvocationResult{esEndpointResult(), before, {}, {}}, absent},
		{"lost other endpoint", []contracts.InvocationResult{esEndpointResult(), before, {}, esAppResult()}, nil},
		{"changed public access", []contracts.InvocationResult{esEndpointResult(), before, {}, changedPublic}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := esAccessRequest()
			req.DisconnectAccess[0].Types = []string{"PRIVATE_ES"}
			p := &invocationProvider{results: tt.responses, errors: make([]error, len(tt.responses))}
			p.errors[len(p.errors)-1] = tt.failure
			hook, err := alicloud.NewActionHook(p, "connection-a", "cn-beijing", alicloud.ESServerlessEndpointNativeType)
			if err != nil {
				t.Fatal(err)
			}
			_, err = hook.Execute(t.Context(), req)
			if err == nil || errors.Is(err, absent) || len(p.results) != 0 {
				t.Fatalf("unexpected failure %v, remaining calls %d", err, len(p.results))
			}
			for _, call := range p.invocations {
				if call.Operation == "AlibabaCloud.ElasticsearchServerless.DeleteEndpoint" || call.Operation == "AlibabaCloud.ElasticsearchServerless.DeleteApp" {
					t.Fatal("unexpected delete")
				}
			}
		})
	}
}
