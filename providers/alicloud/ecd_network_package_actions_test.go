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

func ecdPackageWorkflowRead(state, payType, officeSite string) contracts.InvocationResult {
	return contracts.InvocationResult{
		RequestID: "read-package",
		Data: map[string]any{"NetworkPackages": []any{map[string]any{
			"NetworkPackageId": "np-a", "NetworkPackageStatus": state, "PayType": payType, "OfficeSiteId": officeSite,
		}}},
	}
}

func ecdPackageCleanupRequest(officeSite string) contracts.ActionRequest {
	return contracts.ActionRequest{
		Asset: asset.Asset{
			Identity: asset.Identity{
				Provider: asset.ProviderAliCloud, NativeType: alicloud.ECDNetworkPackageNativeType, NativeID: "np-a",
			},
			Normalized: map[string]any{"officeSiteId": officeSite, "chargeType": "PostPaid"},
		},
		Action: "delete", IdempotencyKey: "delete-np-a",
	}
}

func TestECDNetworkPackageConfirmsDissociationAndRelease(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	bound := ecdPackageWorkflowRead("InUse", "PostPaid", "cn-hangzhou+dir-a")
	provider := &invocationProvider{results: []contracts.InvocationResult{
		bound, bound, {RequestID: "dissociate"},
		bound, ecdPackageWorkflowRead("InUse", "PostPaid", ""), {RequestID: "delete"},
		ecdPackageWorkflowRead("Releasing", "PostPaid", ""), ecdPackageWorkflowRead("Released", "PostPaid", ""),
	}}
	hook, err := alicloud.NewActionHook(provider, "connection-a", "cn-hangzhou", alicloud.ECDNetworkPackageNativeType)
	if err != nil {
		t.Fatal(err)
	}
	request := ecdPackageCleanupRequest("cn-hangzhou+dir-a")
	preflight, err := hook.Preflight(ctx, request)
	if err != nil || !preflight.Allowed || preflight.Evidence["office_site_id"] != "cn-hangzhou+dir-a" {
		t.Fatalf("preflight=%+v err=%v", preflight, err)
	}
	result, err := hook.Execute(ctx, request)
	if err != nil || result.ProviderRequestID != "dissociate" {
		t.Fatalf("execute=%+v err=%v", result, err)
	}
	wait, err := hook.Wait(ctx, request, result)
	if err != nil || wait.Done || len(provider.invocations) != 4 {
		t.Fatalf("pending dissociation=%+v err=%v calls=%+v", wait, err, provider.invocations)
	}
	result.Data = wait.Data
	wait, err = hook.Wait(ctx, request, result)
	if err != nil || !wait.Done || wait.Data["delete_request_id"] != "delete" || wait.Data["dissociation_request_id"] != "dissociate" {
		t.Fatalf("delete after dissociation=%+v err=%v", wait, err)
	}
	readback, err := hook.Readback(ctx, request)
	if err != nil || !readback.Exists || readback.State != "Releasing" {
		t.Fatalf("release still in progress=%+v err=%v", readback, err)
	}
	readback, err = hook.Readback(ctx, request)
	if err != nil || readback.Exists || readback.State != "Released" {
		t.Fatalf("confirmed release=%+v err=%v", readback, err)
	}
	if len(provider.invocations) != 8 {
		t.Fatalf("calls=%+v", provider.invocations)
	}
	for index, call := range provider.invocations {
		operation, idKey := "AlibabaCloud.ECD.DescribeNetworkPackages", "NetworkPackageId.1"
		switch index {
		case 2:
			operation, idKey = "AlibabaCloud.ECD.DissociateNetworkPackage", "NetworkPackageId"
		case 5:
			operation = "AlibabaCloud.ECD.DeleteNetworkPackages"
		}
		if call.Operation != operation || call.Scope["region"] != "cn-hangzhou" ||
			!reflect.DeepEqual(call.Parameters, map[string]any{"RegionId": "cn-hangzhou", idKey: "np-a"}) {
			t.Fatalf("call[%d]=%+v", index, call)
		}
	}
}

func TestECDNetworkPackageChecksLiveBillingAndReviewedBinding(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, payType, officeSite string
	}{
		{name: "subscription", payType: "PrePaid", officeSite: "cn-hangzhou+dir-a"},
		{name: "binding changed", payType: "PostPaid", officeSite: "cn-hangzhou+dir-b"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			live := ecdPackageWorkflowRead("InUse", test.payType, test.officeSite)
			provider := &invocationProvider{results: []contracts.InvocationResult{live, live}}
			hook, err := alicloud.NewActionHook(provider, "connection-a", "cn-hangzhou", alicloud.ECDNetworkPackageNativeType)
			if err != nil {
				t.Fatal(err)
			}
			request := ecdPackageCleanupRequest("cn-hangzhou+dir-a")
			preflight, err := hook.Preflight(ctx, request)
			if err != nil || preflight.Allowed || preflight.Absent || preflight.Reason == "" {
				t.Fatalf("preflight=%+v err=%v", preflight, err)
			}
			_, err = hook.Execute(ctx, request)
			var providerError *contracts.ProviderCallError
			if !errors.As(err, &providerError) || providerError.Provider.Category != execution.ErrorProtected || len(provider.invocations) != 2 {
				t.Fatalf("execute err=%v calls=%+v", err, provider.invocations)
			}
		})
	}
}
