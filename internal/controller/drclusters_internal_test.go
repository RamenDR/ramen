// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"testing"

	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"
	configv1alpha1 "k8s.io/component-base/config/v1alpha1"

	ramendrv1alpha1 "github.com/ramendr/ramen/api/v1alpha1"
)

func TestObjectsToDeployWithoutLeaderElection(t *testing.T) {
	// A hub ConfigMap without the deprecated leaderElection field must not
	// panic the dr-cluster deploy path.
	cfg := &ramendrv1alpha1.RamenConfig{}

	objects, err := objectsToDeploy(cfg)
	if err != nil {
		t.Fatalf("objectsToDeploy failed: %v", err)
	}

	if len(objects) == 0 {
		t.Error("expected objects to deploy")
	}
}

func TestObjectsToDeployKeepsHubLeaderElection(t *testing.T) {
	// The hub's in-memory config must not be mutated when deriving the
	// dr-cluster config: the copied config shares the LeaderElection pointer.
	cfg := &ramendrv1alpha1.RamenConfig{
		LeaderElection: &configv1alpha1.LeaderElectionConfiguration{
			ResourceName: HubLeaderElectionResourceName,
		},
	}

	if _, err := objectsToDeploy(cfg); err != nil {
		t.Fatalf("objectsToDeploy failed: %v", err)
	}

	if cfg.LeaderElection.ResourceName != HubLeaderElectionResourceName {
		t.Errorf("hub config leader election resource name mutated to %q",
			cfg.LeaderElection.ResourceName)
	}
}

func TestRecipeSubscriptionLegacyStartingCSV(t *testing.T) {
	tests := []struct {
		name          string
		existingCSV   string
		configuredCSV string
		wantCSV       string
	}{
		{
			name:          "legacy placeholder cleared",
			existingCSV:   legacyRecipeStartingCSV,
			configuredCSV: "",
			wantCSV:       "",
		},
		{
			name:          "legacy placeholder kept when explicitly configured",
			existingCSV:   legacyRecipeStartingCSV,
			configuredCSV: legacyRecipeStartingCSV,
			wantCSV:       legacyRecipeStartingCSV,
		},
		{
			name:          "other existing value kept",
			existingCSV:   "recipe.v5.1.0",
			configuredCSV: "",
			wantCSV:       "recipe.v5.1.0",
		},
		{
			name:          "empty stays empty",
			existingCSV:   "",
			configuredCSV: "",
			wantCSV:       "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &ramendrv1alpha1.RamenConfig{}
			cfg.DrClusterOperator.RecipeSubscription.ClusterServiceVersionName = tt.configuredCSV

			sub := subscription(
				recipeSubscriptionName,
				recipeSubscriptionNamespaceNameOrDefault(cfg),
				recipeSubscriptionChannelNameOrDefault(cfg),
				recipeSubscriptionPackageNameOrDefault(cfg),
				recipeSubscriptionCatalogSourceNameOrDefault(cfg),
				recipeSubscriptionCatalogSourceNamespaceNameOrDefault(cfg),
				tt.existingCSV,
			)

			objects, err := appendRecipeSubscriptionManageOrCreate(nil, nil, nil, nil, cfg, sub, false)
			if err != nil {
				t.Fatalf("appendRecipeSubscriptionManageOrCreate failed: %v", err)
			}

			if len(objects) != 1 {
				t.Fatalf("got %d objects, want 1", len(objects))
			}

			subObj, ok := objects[0].(*operatorsv1alpha1.Subscription)
			if !ok {
				t.Fatalf("expected *operatorsv1alpha1.Subscription, got %T", objects[0])
			}

			got := subObj.Spec.StartingCSV
			if got != tt.wantCSV {
				t.Errorf("StartingCSV = %q, want %q", got, tt.wantCSV)
			}
		})
	}
}
