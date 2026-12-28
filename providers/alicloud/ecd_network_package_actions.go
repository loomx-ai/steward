package alicloud

import (
	"context"
	"strings"

	"github.com/loomx-ai/steward/internal/core/asset"
	"github.com/loomx-ai/steward/internal/core/execution"
	"github.com/loomx-ai/steward/internal/provider/contracts"
)

const (
	ECDNetworkPackageNativeType      = "ACS::ECD::NetworkPackage"
	ecdDissociateNetworkPackage      = "AlibabaCloud.ECD.DissociateNetworkPackage"
	ecdNetworkPackageDissociatePhase = "dissociate_office_network"
)

func ecdOfficeSiteID(resource map[string]any) string {
	return strings.TrimSpace(stringValue(resource["OfficeSiteId"]))
}

func ecdNetworkPackageCleanupBlockReason(reviewed asset.Asset, live map[string]any) string {
	if !strings.EqualFold(stringValue(live["PayType"]), "PostPaid") {
		return "Only pay-as-you-go Wuying bandwidth packages can be deleted. Unsubscribe from subscription packages in Alibaba Cloud."
	}
	if officeSite := ecdOfficeSiteID(live); officeSite != "" &&
		(officeSite != normalizedActionValue(reviewed.Normalized, "officeSiteId") ||
			!strings.EqualFold(normalizedActionValue(reviewed.Normalized, "chargeType"), "PostPaid")) {
		return "The bandwidth package is bound to an office network that was not reviewed for dissociation. Rescan and review cleanup again."
	}
	return ""
}

func (h *ResourceAction) advanceECDNetworkPackageDeletion(ctx context.Context, request contracts.ActionRequest, dissociationRequested bool) (contracts.ActionResult, error) {
	readback, read, live, err := h.readbackDetails(ctx, request)
	if err != nil {
		return contracts.ActionResult{}, err
	}
	if !readback.Exists || h.terminalState(readback.State) {
		return contracts.ActionResult{Data: map[string]any{"phase": "absent"}}, nil
	}
	if strings.EqualFold(readback.State, "Releasing") {
		return deletionInProgressResult(readback.State, read.RequestID), nil
	}
	if reason := ecdNetworkPackageCleanupBlockReason(request.Asset, live); reason != "" {
		return contracts.ActionResult{}, &contracts.ProviderCallError{Provider: execution.ProviderError{
			Category: execution.ErrorProtected, Code: "NetworkPackageCleanupBlocked", Message: reason,
			RequestID: read.RequestID, Summary: map[string]any{
				"native_id": request.Asset.Identity.NativeID, "office_site_id": ecdOfficeSiteID(live), "pay_type": live["PayType"],
			},
		}}
	}
	officeSite := ecdOfficeSiteID(live)
	if dissociationRequested && (officeSite != "" || strings.EqualFold(readback.State, "Updating")) {
		return contracts.ActionResult{Data: map[string]any{"phase": ecdNetworkPackageDissociatePhase}}, nil
	}
	if officeSite != "" {
		result, err := h.provider.Invoke(ctx, contracts.Invocation{
			ConnectionID: h.connectionID,
			Operation:    ecdDissociateNetworkPackage,
			Scope:        map[string]string{"region": h.region},
			Parameters:   map[string]any{"RegionId": h.region, "NetworkPackageId": request.Asset.Identity.NativeID},
		})
		if err != nil {
			return contracts.ActionResult{}, err
		}
		return contracts.ActionResult{
			ProviderRequestID: result.RequestID,
			Data: map[string]any{
				"phase": ecdNetworkPackageDissociatePhase, "office_site_id": officeSite,
				"dissociation_request_id": result.RequestID,
			},
			RetryAfter: h.pollInterval(),
		}, nil
	}
	operation, parameters, err := h.deleteInvocation(request)
	if err != nil {
		return contracts.ActionResult{}, err
	}
	result, err := h.provider.Invoke(ctx, contracts.Invocation{
		ConnectionID: h.connectionID, Operation: operation, Scope: map[string]string{"region": h.region},
		Parameters: parameters, IdempotencyKey: request.IdempotencyKey,
	})
	if err != nil {
		return contracts.ActionResult{}, err
	}
	return contracts.ActionResult{
		ProviderRequestID: result.RequestID,
		Data:              map[string]any{"phase": "delete_requested", "delete_request_id": result.RequestID},
		RetryAfter:        h.pollInterval(),
	}, nil
}

func (h *ResourceAction) waitECDNetworkPackageDissociation(ctx context.Context, request contracts.ActionRequest, result contracts.ActionResult) (contracts.WaitResult, error) {
	next, err := h.advanceECDNetworkPackageDeletion(ctx, request, true)
	if err != nil {
		return contracts.WaitResult{}, err
	}
	phase := stringValue(next.Data["phase"])
	if phase == ecdNetworkPackageDissociatePhase {
		delay, data := h.waitBackoff(result)
		return contracts.WaitResult{RetryAfter: delay, State: phase, Data: data}, nil
	}
	data := cloneTopologyMap(result.Data)
	for key, value := range next.Data {
		data[key] = value
	}
	return contracts.WaitResult{Done: true, State: phase, Data: data}, nil
}
