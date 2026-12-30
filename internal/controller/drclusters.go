// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"encoding/json"
	"fmt"

	"github.com/go-logr/logr"
	operatorsv1 "github.com/operator-framework/api/pkg/operators/v1"
	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"
	rbacv1 "k8s.io/api/rbac/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	ocmworkv1 "open-cluster-management.io/api/work/v1"

	rmn "github.com/ramendr/ramen/api/v1alpha1"
	"github.com/ramendr/ramen/internal/controller/util"
	"github.com/ramendr/ramen/internal/controller/volsync"
)

const (
	externalSubscriptionNamespace = "openshift-storage"
	externalRecipeCleanupMWName   = "recipe-subscription-openshift-storage"
	recipeCRDName                 = "recipes.ramendr.openshift.io"
	ownershipReleasedLabel        = "odf.openshift.io/ownership-released"
	// legacyRecipeStartingCSV was the former default Recipe starting CSV.
	legacyRecipeStartingCSV = "recipe.v0.0.1"
)

func drClusterDeploy(drClusterInstance *drclusterInstance, ramenConfig *rmn.RamenConfig) error {
	drcluster := drClusterInstance.object
	mwu := drClusterInstance.mwUtil

	objects := []interface{}{}

	if ramenConfig.DrClusterOperator.DeploymentAutomationEnabled {
		var err error

		objects, err = objectsToDeploy(ramenConfig)
		if err != nil {
			return err
		}

		objects, err = appendSubscriptionObject(drcluster, mwu, ramenConfig, objects)
		if err != nil {
			return err
		}

		objects, err = appendRecipeSubscriptionObject(
			drcluster, mwu, ramenConfig, drClusterInstance.reconciler.MCVGetter, objects,
			&drClusterInstance.requeue)
		if err != nil {
			return err
		}

		// Deploy volsync to dr cluster
		err = volsync.DeployVolSyncToCluster(drClusterInstance.ctx, drClusterInstance.client, drcluster.GetName(),
			drClusterInstance.log)
		if err != nil {
			return fmt.Errorf("unable to deploy volsync to drcluster: %w", err)
		}
	}

	annotations := make(map[string]string)

	annotations[DRClusterNameAnnotation] = mwu.InstName

	return mwu.CreateOrUpdateDrClusterManifestWork(drcluster.Name, objects, annotations)
}

func appendSubscriptionObject(
	drcluster *rmn.DRCluster,
	mwu *util.MWUtil,
	ramenConfig *rmn.RamenConfig,
	objects []interface{},
) ([]interface{}, error) {
	mwSub, err := SubscriptionFromDrClusterManifestWork(mwu, drcluster.Name, drClusterSubscriptionName)
	if err != nil {
		return nil, err
	}

	if mwSub != nil {
		// If Subscription spec, other than CSV version is the same, use existing Subscription object to allow
		// upgrades to later CSV versions as they appear on the managed clusters (instead of forcing it to
		// a later CSV version as the channel may not yet be up to date on the managed cluster).
		// As we create Subscriptions with automatic install plans, when a later version is available it would
		// automatically update to the same.
		if mwSub.Spec.Channel == drClusterOperatorChannelNameOrDefault(ramenConfig) &&
			mwSub.Spec.CatalogSource == drClusterOperatorCatalogSourceNameOrDefault(ramenConfig) &&
			mwSub.Spec.CatalogSourceNamespace == drClusterOperatorCatalogSourceNamespaceNameOrDefault(ramenConfig) &&
			mwSub.Spec.Package == drClusterOperatorPackageNameOrDefault(ramenConfig) {
			return append(objects, mwSub), nil
		}
	}

	return append(objects,
		subscription(
			drClusterSubscriptionName,
			drClusterOperatorNamespaceNameOrDefault(ramenConfig),
			drClusterOperatorChannelNameOrDefault(ramenConfig),
			drClusterOperatorPackageNameOrDefault(ramenConfig),
			drClusterOperatorCatalogSourceNameOrDefault(ramenConfig),
			drClusterOperatorCatalogSourceNamespaceNameOrDefault(ramenConfig),
			drClusterOperatorClusterServiceVersionNameOrDefault(ramenConfig),
		)), nil
}

func appendRecipeSubscriptionObject(
	drcluster *rmn.DRCluster,
	mwu *util.MWUtil,
	ramenConfig *rmn.RamenConfig,
	mcv util.ManagedClusterViewGetter,
	objects []interface{},
	requeue *bool,
) ([]interface{}, error) {
	if !ramenConfig.DrClusterOperator.RecipeSubscription.Enabled {
		return objects, nil
	}

	proceed, skipCRDGate, err := reconcileExternalRecipeSubscription(drcluster, mwu, mcv, requeue)
	if err != nil {
		return nil, err
	}

	mwSub, err := SubscriptionFromDrClusterManifestWork(mwu, drcluster.Name, recipeSubscriptionName)
	if err != nil {
		return nil, err
	}

	if !proceed && mwSub == nil {
		// Leave the external Sub alone; do not Create a Ramen Sub.
		return objects, nil
	}

	return appendRecipeSubscriptionManageOrCreate(objects, mwu, mcv, drcluster, ramenConfig, mwSub, skipCRDGate)
}

func appendRecipeSubscriptionManageOrCreate(
	objects []interface{},
	mwu *util.MWUtil,
	mcv util.ManagedClusterViewGetter,
	drcluster *rmn.DRCluster,
	ramenConfig *rmn.RamenConfig,
	mwSub *operatorsv1alpha1.Subscription,
	skipCRDGate bool,
) ([]interface{}, error) {
	if mwSub != nil {
		if recipeSubscriptionSpecMatches(mwSub, ramenConfig) {
			migrateLegacyRecipeStartingCSV(mwSub, ramenConfig)

			return append(objects, mwSub), nil
		}

		return append(objects, recipeSubscription(ramenConfig)), nil
	}

	if !skipCRDGate {
		ignore, err := ignoreCreateWhenRecipeCRDPresent(mcv, mwu, drcluster.Name)
		if err != nil {
			return nil, err
		}

		if ignore {
			return objects, nil
		}
	}

	return append(objects, recipeSubscription(ramenConfig)), nil
}

// Migrate Subscriptions created with the former placeholder starting CSV, which
// does not exist in any catalog. Explicitly configured values are preserved.
func migrateLegacyRecipeStartingCSV(mwSub *operatorsv1alpha1.Subscription, ramenConfig *rmn.RamenConfig) {
	if mwSub.Spec.StartingCSV == legacyRecipeStartingCSV &&
		recipeSubscriptionClusterServiceVersionName(ramenConfig) == "" {
		mwSub.Spec.StartingCSV = ""
	}
}

func recipeSubscription(ramenConfig *rmn.RamenConfig) *operatorsv1alpha1.Subscription {
	return subscription(
		recipeSubscriptionName,
		recipeSubscriptionNamespaceNameOrDefault(ramenConfig),
		recipeSubscriptionChannelNameOrDefault(ramenConfig),
		recipeSubscriptionPackageNameOrDefault(ramenConfig),
		recipeSubscriptionCatalogSourceNameOrDefault(ramenConfig),
		recipeSubscriptionCatalogSourceNamespaceNameOrDefault(ramenConfig),
		recipeSubscriptionClusterServiceVersionName(ramenConfig),
	)
}

func recipeSubscriptionSpecMatches(sub *operatorsv1alpha1.Subscription, ramenConfig *rmn.RamenConfig) bool {
	return sub.Spec.Channel == recipeSubscriptionChannelNameOrDefault(ramenConfig) &&
		sub.Spec.CatalogSource == recipeSubscriptionCatalogSourceNameOrDefault(ramenConfig) &&
		sub.Spec.CatalogSourceNamespace == recipeSubscriptionCatalogSourceNamespaceNameOrDefault(ramenConfig) &&
		sub.Spec.Package == recipeSubscriptionPackageNameOrDefault(ramenConfig)
}

// ignoreCreateWhenRecipeCRDPresent is true when the Recipe CRD already exists and
// Ramen should not Create a Subscription.
func ignoreCreateWhenRecipeCRDPresent(
	mcv util.ManagedClusterViewGetter,
	mwu *util.MWUtil,
	clusterName string,
) (bool, error) {
	_, err := mcv.GetCRDFromManagedCluster(recipeCRDName, clusterName)
	if err == nil {
		mwu.Log.Info("Recipe CRD present without Ramen-managed Subscription; ignoring",
			"cluster", clusterName, "crd", recipeCRDName)

		return true, nil
	}

	if !k8serrors.IsNotFound(err) {
		return false, fmt.Errorf("failed to get Recipe CRD %s on %s: %w", recipeCRDName, clusterName, err)
	}

	return false, nil
}

// reconcileExternalRecipeSubscription handles a Recipe Subscription outside the
// Ramen namespace. Returns:
//   - proceed=false, err!=nil: failed (MCV/cleanup MW)
//   - proceed=false, err==nil: leave alone (prior owner still holds it)
//   - proceed=true, skipCRDGate=false: no external Sub (caller Create only if CRD absent)
//   - proceed=true, skipCRDGate=true: ownership released - Create/Manage in Ramen NS
//     first; external Sub deletion is progressed asynchronously (no wait)
func reconcileExternalRecipeSubscription(
	drcluster *rmn.DRCluster,
	mwu *util.MWUtil,
	mcv util.ManagedClusterViewGetter,
	requeue *bool,
) (proceed bool, skipCRDGate bool, err error) {
	existing, err := mcv.GetSubscriptionFromManagedCluster(
		recipeSubscriptionName, externalSubscriptionNamespace, drcluster.Name,
		map[string]string{DRClusterNameAnnotation: drcluster.Name})
	if err != nil && !k8serrors.IsNotFound(err) {
		return false, false, fmt.Errorf("failed to get recipe subscription from %s on %s: %w",
			externalSubscriptionNamespace, drcluster.Name, err)
	}

	if k8serrors.IsNotFound(err) || existing == nil {
		mwu.Log.Info("no Recipe Subscription in external namespace; evaluating Ramen namespace path",
			"cluster", drcluster.Name, "namespace", externalSubscriptionNamespace)

		if err := mwu.DeleteManifestWork(externalRecipeCleanupMWName, drcluster.Name); err != nil {
			return false, false, err
		}

		return true, false, nil
	}

	if existing.GetLabels()[ownershipReleasedLabel] != "true" {
		mwu.Log.Info("Recipe Subscription found in external namespace without ownership-released label; leaving it",
			"cluster", drcluster.Name, "namespace", externalSubscriptionNamespace,
			"subscription", existing.Name, "label", ownershipReleasedLabel)

		err := mwu.EnsureOrphanDeleteOption(externalRecipeCleanupMWName, drcluster.Name)
		if err == nil || k8serrors.IsNotFound(err) {
			err = mwu.DeleteManifestWork(externalRecipeCleanupMWName, drcluster.Name)
		}

		return false, false, err
	}

	// Create in Ramen NS first; delete the released external Sub in the background.
	mwu.Log.Info("Recipe Subscription ownership released; creating in Ramen namespace then deleting external Sub",
		"cluster", drcluster.Name, "namespace", externalSubscriptionNamespace,
		"subscription", existing.Name, "label", ownershipReleasedLabel)

	if err := migrateExternalRecipeSubscription(mwu, drcluster.Name, existing, requeue); err != nil {
		return false, false, err
	}

	return true, true, nil
}

// migrateExternalRecipeSubscription advances async deletion of a released
// external Subscription (create cleanup MW -> Applied -> delete MW).
// Incomplete steps and retryable cleanup failures return nil so the caller can
// still Create/Manage in Ramen NS. Create/delete failures set *requeue so the
// controller retries (MW/MCV watches alone may not fire).
func migrateExternalRecipeSubscription(
	mwu *util.MWUtil,
	clusterName string,
	sub *operatorsv1alpha1.Subscription,
	requeue *bool,
) error {
	if sub.GetDeletionTimestamp() != nil {
		mwu.Log.Info("external Recipe Subscription already deleting",
			"cluster", clusterName, "namespace", externalSubscriptionNamespace,
			"subscription", sub.Name)

		return nil
	}

	foundMW := &ocmworkv1.ManifestWork{}

	err := mwu.Client.Get(mwu.Ctx, types.NamespacedName{
		Name:      externalRecipeCleanupMWName,
		Namespace: clusterName,
	}, foundMW)
	if k8serrors.IsNotFound(err) {
		mwu.Log.Info("creating cleanup ManifestWork to delete Recipe Subscription in external namespace",
			"cluster", clusterName, "namespace", externalSubscriptionNamespace,
			"manifestwork", externalRecipeCleanupMWName)

		if err := createExternalRecipeCleanupMW(mwu, clusterName, sub); err != nil {
			mwu.Log.Error(err, "failed to create cleanup ManifestWork; will retry",
				"cluster", clusterName, "manifestwork", externalRecipeCleanupMWName)

			*requeue = true
		}

		return nil
	}

	if err != nil {
		return fmt.Errorf("failed to get recipe external cleanup ManifestWork: %w", err)
	}

	if !util.IsManifestInAppliedState(foundMW) {
		mwu.Log.Info("cleanup ManifestWork not Applied yet; will retry when Applied",
			"cluster", clusterName, "manifestwork", externalRecipeCleanupMWName)

		return nil
	}

	mwu.Log.Info("deleting Applied cleanup ManifestWork to remove Recipe Subscription from external namespace",
		"cluster", clusterName, "namespace", externalSubscriptionNamespace,
		"manifestwork", externalRecipeCleanupMWName)

	if err := mwu.DeleteManifestWork(externalRecipeCleanupMWName, clusterName); err != nil {
		mwu.Log.Error(err, "failed to delete cleanup ManifestWork; will retry",
			"cluster", clusterName, "manifestwork", externalRecipeCleanupMWName)

		*requeue = true
	}

	return nil
}

func createExternalRecipeCleanupMW(
	mwu *util.MWUtil,
	clusterName string,
	sub *operatorsv1alpha1.Subscription,
) error {
	subCopy := sub.DeepCopy()
	subCopy.TypeMeta = metav1.TypeMeta{
		Kind:       "Subscription",
		APIVersion: "operators.coreos.com/v1alpha1",
	}
	subCopy.Namespace = externalSubscriptionNamespace

	manifest, err := mwu.GenerateManifest(subCopy)
	if err != nil {
		return fmt.Errorf("failed to generate recipe external cleanup manifest: %w", err)
	}

	return mwu.CreateOrUpdateManifestWorkWithDeleteOption(
		externalRecipeCleanupMWName,
		clusterName,
		[]ocmworkv1.Manifest{*manifest},
		&ocmworkv1.DeleteOption{
			PropagationPolicy: ocmworkv1.DeletePropagationPolicyTypeForeground,
		},
		map[string]string{DRClusterNameAnnotation: clusterName},
		[]ocmworkv1.ManifestConfigOption{{
			ResourceIdentifier: ocmworkv1.ResourceIdentifier{
				Group:     operatorsv1alpha1.GroupName,
				Resource:  "subscriptions",
				Name:      subCopy.Name,
				Namespace: externalSubscriptionNamespace,
			},
			UpdateStrategy: &ocmworkv1.UpdateStrategy{
				Type: ocmworkv1.UpdateStrategyTypeCreateOnly,
			},
		}},
	)
}

var olmClusterRole = &rbacv1.ClusterRole{
	TypeMeta: metav1.TypeMeta{Kind: "ClusterRole", APIVersion: "rbac.authorization.k8s.io/v1"},
	ObjectMeta: metav1.ObjectMeta{
		Name: "open-cluster-management:klusterlet-work-sa:agent:olm-edit",
		Labels: map[string]string{
			util.ClusterRoleAggregateLabel: "true",
			util.CreatedByRamenLabel:       "true",
		},
	},
	Rules: []rbacv1.PolicyRule{
		{
			APIGroups: []string{"operators.coreos.com"},
			Resources: []string{"operatorgroups"},
			Verbs:     []string{"create", "get", "list", "update", "delete"},
		},
	},
}

func objectsToDeploy(hubOperatorRamenConfig *rmn.RamenConfig) ([]interface{}, error) {
	objects := []interface{}{}

	drClusterOperatorRamenConfig := *hubOperatorRamenConfig
	ramenConfig := &drClusterOperatorRamenConfig
	drClusterOperatorNamespaceName := drClusterOperatorNamespaceNameOrDefault(ramenConfig)

	// leaderElection is deprecated and ignored by the operator and may be
	// absent from the hub ConfigMap. When present, rewrite the resource name
	// for the dr-cluster operator on a copy: the shallow config copy above
	// shares the LeaderElection pointer with the hub's config.
	if ramenConfig.LeaderElection != nil {
		leaderElection := *ramenConfig.LeaderElection
		leaderElection.ResourceName = drClusterLeaderElectionResourceName
		ramenConfig.LeaderElection = &leaderElection
	}

	drClusterOperatorConfigMap, err := ConfigMapNew(
		drClusterOperatorNamespaceName,
		DrClusterOperatorConfigMapName,
		ramenConfig,
	)
	if err != nil {
		return nil, err
	}

	if drClusterOperatorRamenConfig.RamenOpsNamespace != "" {
		objects = append(objects,
			util.Namespace(drClusterOperatorRamenConfig.RamenOpsNamespace),
		)
	}

	return append(objects,
		util.Namespace(drClusterOperatorNamespaceName),
		olmClusterRole,
		operatorGroup(drClusterOperatorNamespaceName),
		drClusterOperatorConfigMap,
	), nil
}

func operatorGroup(namespaceName string) *operatorsv1.OperatorGroup {
	return &operatorsv1.OperatorGroup{
		TypeMeta: metav1.TypeMeta{Kind: "OperatorGroup", APIVersion: "operators.coreos.com/v1"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "ramen-operator-group",
			Namespace: namespaceName,
			Labels: map[string]string{
				util.CreatedByRamenLabel: "true",
			},
		},
	}
}

func subscription(
	name string,
	namespaceName string,
	channelName string,
	packageName string,
	catalogSourceName string,
	catalogSourceNamespaceName string,
	clusterServiceVersionName string,
) *operatorsv1alpha1.Subscription {
	return &operatorsv1alpha1.Subscription{
		TypeMeta: metav1.TypeMeta{Kind: "Subscription", APIVersion: "operators.coreos.com/v1alpha1"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespaceName,
			Labels: map[string]string{
				util.CreatedByRamenLabel: "true",
			},
		},
		Spec: &operatorsv1alpha1.SubscriptionSpec{
			CatalogSource:          catalogSourceName,
			CatalogSourceNamespace: catalogSourceNamespaceName,
			Package:                packageName,
			Channel:                channelName,
			StartingCSV:            clusterServiceVersionName,
			InstallPlanApproval:    "Automatic",
		},
	}
}

func SubscriptionFromDrClusterManifestWork(
	mwu *util.MWUtil,
	clusterName string,
	subscriptionName string,
) (*operatorsv1alpha1.Subscription, error) {
	mw, err := mwu.GetDrClusterManifestWork(clusterName)
	if err != nil {
		return nil, fmt.Errorf("failed fetching cluster manifest work %w", err)
	}

	if mw == nil {
		return nil, nil
	}

	gvk := schema.GroupVersionKind{
		Group:   operatorsv1alpha1.GroupName,
		Version: operatorsv1alpha1.GroupVersion,
		Kind:    "Subscription",
	}

	subRaw, err := util.GetRawExtensionByName(mw.Spec.Workload.Manifests, gvk, subscriptionName)
	if err != nil {
		return nil, fmt.Errorf("failed fetching subscription from cluster '%v' manifest %w", clusterName, err)
	}

	if subRaw == nil {
		return nil, nil
	}

	subscription := &operatorsv1alpha1.Subscription{}

	err = json.Unmarshal(subRaw.Raw, subscription)
	if err != nil {
		return nil, fmt.Errorf("failed unmarshaling subscription manifest for cluster '%v' %w", clusterName, err)
	}

	return subscription, nil
}

func drClusterUndeploy(
	drcluster *rmn.DRCluster,
	mwu *util.MWUtil,
	mcv util.ManagedClusterViewGetter,
	log logr.Logger,
) error {
	clusterNames := sets.String{}
	drpolicies := rmn.DRPolicyList{}

	if err := mwu.Client.List(mwu.Ctx, &drpolicies); err != nil {
		return fmt.Errorf("drpolicies list: %w", err)
	}

	for i := range drpolicies.Items {
		drpolicy1 := &drpolicies.Items[i]
		clusterNames = clusterNames.Insert(util.DRPolicyClusterNames(drpolicy1)...)
	}

	if clusterNames.Has(drcluster.Name) {
		return fmt.Errorf("drcluster '%v' referenced in one or more existing drPolicy resources", drcluster.Name)
	}

	if err := deleteViewsForClasses(mcv, log, drcluster.GetName()); err != nil {
		return err
	}

	if err := mcv.DeleteDRClusterConfigManagedClusterView(drcluster.GetName()); err != nil {
		return err
	}

	if err := mwu.DeleteManifestWork(mwu.BuildManifestWorkName(util.MWTypeDRCConfig), drcluster.GetName()); err != nil {
		return err
	}

	if _, err := mwu.FindManifestWork(mwu.BuildManifestWorkName(util.MWTypeDRCConfig), drcluster.GetName()); err == nil {
		return fmt.Errorf("waiting for DRClusterConfig resource deletion on cluster (%s)", drcluster.GetName())
	}

	if err := drClusterMModeCleanup(drcluster, mwu, mcv, log); err != nil {
		return err
	}

	if err := mcv.DeleteSubscriptionManagedClusterView(
		recipeSubscriptionName, externalSubscriptionNamespace, drcluster.GetName()); err != nil {
		return err
	}

	return deleteDrClusterManifestWorks(mwu, drcluster.Name)
}

func deleteDrClusterManifestWorks(mwu *util.MWUtil, clusterName string) error {
	// Cleanup MW is Foreground; Orphan so teardown does not delete an external
	// Sub if ownership was withdrawn while the cleanup MW still existed.
	err := mwu.EnsureOrphanDeleteOption(externalRecipeCleanupMWName, clusterName)
	if err == nil || k8serrors.IsNotFound(err) {
		err = mwu.DeleteManifestWork(externalRecipeCleanupMWName, clusterName)
	}

	if err != nil {
		return fmt.Errorf("drcluster '%v' recipe cleanup manifest work delete: %w", clusterName, err)
	}

	if err := mwu.DeleteManifestWork(util.DrClusterManifestWorkName, clusterName); err != nil {
		return fmt.Errorf("drcluster '%v' manifest work delete: %w", clusterName, err)
	}

	return nil
}
