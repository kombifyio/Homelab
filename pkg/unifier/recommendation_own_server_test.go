package unifier

import (
	"testing"
	"time"

	"github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

func TestRecommendOwnServerDoesNotRecommendCloudKitOnSaaS(t *testing.T) {
	authority := NewWizardRecommendationAuthority(nil)
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	ownedWorker := core.Worker{
		ID:               "srv-home-1",
		ServerID:         "srv-home-1",
		Name:             "home-box",
		Provider:         "local",
		Status:           "online",
		UsageObserved:    true,
		EnvironmentClass: "local",
		Capabilities:     core.WorkerCapabilities{CPU: 4, RAM: 8192, Disk: 250},
	}
	managedWorker := core.Worker{
		ID:               "srv-managed-1",
		ServerID:         "srv-managed-1",
		Name:             "cloud-box",
		Provider:         "ionos-managed",
		Status:           "online",
		UsageObserved:    true,
		EnvironmentClass: "cloud",
		Tags:             map[string]string{"source": "managed-runtime", "lease_id": "lease-1"},
		Capabilities:     core.WorkerCapabilities{CPU: 4, RAM: 8192, Disk: 160},
	}

	cases := []struct {
		name             string
		req              core.WizardRecommendationRequest
		inventory        WizardRecommendationInventory
		wantKit          string
		wantSafeStandard bool
	}{
		{
			name: "existing own guard server on hosted saas",
			req: core.WizardRecommendationRequest{
				DeploymentLane:   "saas",
				Surface:          "easy",
				Goals:            []string{"files"},
				ExistingServerID: "srv-home-1",
				ServerFit:        &core.WizardServerFitRequest{ServerID: "srv-home-1", Source: "guard"},
			},
			inventory: WizardRecommendationInventory{State: "fresh", Workers: []core.Worker{ownedWorker}},
			wantKit:   StackKitBasement,
		},
		{
			name: "managed server selected via guard source still recommends cloud-kit",
			req: core.WizardRecommendationRequest{
				DeploymentLane:  "saas",
				Surface:         "easy",
				Goals:           []string{"files"},
				ServerFit:       &core.WizardServerFitRequest{ServerID: "srv-managed-1", Source: "guard"},
				OwnServerTarget: true,
			},
			inventory:        WizardRecommendationInventory{State: "fresh", Workers: []core.Worker{managedWorker}},
			wantKit:          StackKitCloud,
			wantSafeStandard: true,
		},
		{
			name: "hosted saas request with empty kit_slug and no server still recommends cloud-kit with safe_standard",
			req: core.WizardRecommendationRequest{
				DeploymentLane: "saas",
				Surface:        "easy",
				Goals:          []string{"files"},
				KitSlug:        "",
			},
			inventory:        WizardRecommendationInventory{State: "fresh"},
			wantKit:          StackKitCloud,
			wantSafeStandard: true,
		},
		{
			name: "ssh own server even when hardware fit flag stripped ServerFit",
			req: core.WizardRecommendationRequest{
				DeploymentLane:  "saas",
				Surface:         "easy",
				Goals:           []string{"files"},
				OwnServerTarget: true,
			},
			inventory: WizardRecommendationInventory{State: "fresh"},
			wantKit:   StackKitBasement,
		},
		{
			name: "install-command own server via server_fit",
			req: core.WizardRecommendationRequest{
				DeploymentLane: "saas",
				Surface:        "easy",
				Goals:          []string{"files"},
				ServerFit:      &core.WizardServerFitRequest{Source: "install-command"},
			},
			inventory: WizardRecommendationInventory{State: "fresh"},
			wantKit:   StackKitBasement,
		},
		{
			name: "hypervisor vm via server_capacity and kit_slug",
			req: core.WizardRecommendationRequest{
				DeploymentLane: "saas",
				Surface:        "easy",
				Goals:          []string{"files"},
				KitSlug:        StackKitBasement,
				ServerCapacity: &core.WizardServerCapacity{RAMMB: 4096},
			},
			inventory: WizardRecommendationInventory{State: "fresh"},
			wantKit:   StackKitBasement,
		},
		{
			name: "own server with explicit cloud-kit keeps chosen kit",
			req: core.WizardRecommendationRequest{
				DeploymentLane:  "saas",
				Surface:         "easy",
				Goals:           []string{"files"},
				OwnServerTarget: true,
				KitSlug:         StackKitCloud,
			},
			inventory: WizardRecommendationInventory{State: "fresh"},
			wantKit:   StackKitCloud,
		},
		{
			name: "managed cloud server still recommends cloud-kit",
			req: core.WizardRecommendationRequest{
				DeploymentLane:    "saas",
				Surface:           "easy",
				Goals:             []string{"files"},
				ProviderID:        monthlyruntime.DefaultProviderOrder("")[0],
				RuntimeOfferingID: string(monthlyruntime.DefaultOfferingID()),
			},
			inventory: WizardRecommendationInventory{State: "fresh"},
			wantKit:   StackKitCloud,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := authority.Recommend(WizardRecommendationEvaluation{
				Request:   tc.req,
				TenantID:  "tenant-1",
				OwnerID:   "owner-1",
				Inventory: tc.inventory,
				Now:       now,
			})
			if len(resp.Recommendations) == 0 {
				t.Fatalf("expected recommendations, got none (status=%s)", resp.Status)
			}
			primary := resp.Recommendations[0]
			if !primary.Recommended || primary.StackKit != tc.wantKit {
				t.Fatalf("got primary=%q (recommended=%v), want %q", primary.StackKit, primary.Recommended, tc.wantKit)
			}
			hasSafeStandard := false
			for _, reason := range primary.Reasons {
				if reason.Code == "safe_standard" {
					hasSafeStandard = true
					break
				}
			}
			if hasSafeStandard != tc.wantSafeStandard {
				t.Fatalf("safe_standard reason=%v, want %v (reasons=%+v)", hasSafeStandard, tc.wantSafeStandard, primary.Reasons)
			}
		})
	}
}
