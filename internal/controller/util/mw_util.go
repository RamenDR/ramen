// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"

	csiaddonsv1alpha1 "github.com/csi-addons/kubernetes-csi-addons/api/csiaddons/v1alpha1"
	"github.com/go-logr/logr"
	recipev1 "github.com/ramendr/recipe/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ocmworkv1 "open-cluster-management.io/api/work/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlutil "sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/yaml"

	rmn "github.com/ramendr/ramen/api/v1alpha1"
)

const (
	DrClusterManifestWorkName = "ramen-dr-cluster"
	ClusterRoleAggregateLabel = "open-cluster-management.io/aggregate-to-work"

	// ManifestWorkNameFormat is a formated a string used to generate the manifest name
	// The format is name-namespace-type-mw where:
	// - name is the DRPC name
	// - namespace is the DRPC namespace
	// - type is "vrg"
	ManifestWorkNameFormat             string = "%s-%s-%s-mw"
	ManifestWorkNameFormatClusterScope string = "%s-%s-mw"
	ManifestWorkNameTypeFormat         string = "%s-mw"

	// ManifestWork Types
	MWTypeVRG       string = "vrg"
	MWTypeNS        string = "ns"
	MWTypeNF        string = "nf"
	MWTypeMMode     string = "mmode"
	MWTypeSClass    string = "sc"
	MWTypeNFClass   string = "nfc"
	MWTypeVSClass   string = "vsc"
	MWTypeVGSClass  string = "vgsc"
	MWTypeVRClass   string = "vrc"
	MWTypeVGRClass  string = "vgrc"
	MWTypeDRCConfig string = "drcconfig"
	MWTypeRecipe    string = "recipe"
)

type MWUtil struct {
	client.Client
	APIReader       client.Reader
	Ctx             context.Context
	Log             logr.Logger
	InstName        string
	TargetNamespace string
}

func ManifestWorkName(name, namespace, mwType string) string {
	return fmt.Sprintf(ManifestWorkNameFormat, name, namespace, mwType)
}

func (mwu *MWUtil) BuildManifestWorkName(mwType string) string {
	if mwType == MWTypeDRCConfig {
		return fmt.Sprintf(ManifestWorkNameTypeFormat, MWTypeDRCConfig)
	}

	return ManifestWorkName(mwu.InstName, mwu.TargetNamespace, mwType)
}

func (mwu *MWUtil) FindManifestWorkByType(mwType, managedCluster string) (*ocmworkv1.ManifestWork, error) {
	mwName := mwu.BuildManifestWorkName(mwType)

	return mwu.FindManifestWork(mwName, managedCluster)
}

func (mwu *MWUtil) FindManifestWork(mwName, managedCluster string) (*ocmworkv1.ManifestWork, error) {
	if managedCluster == "" {
		return nil, fmt.Errorf("invalid cluster for MW %s", mwName)
	}

	mw := &ocmworkv1.ManifestWork{}

	err := mwu.Client.Get(mwu.Ctx, types.NamespacedName{Name: mwName, Namespace: managedCluster}, mw)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil, fmt.Errorf("%w", err)
		}

		return nil, fmt.Errorf("failed to retrieve manifestwork (%w)", err)
	}

	return mw, nil
}

func IsManifestInAppliedState(mw *ocmworkv1.ManifestWork) bool {
	applied := false
	available := false
	degraded := false
	conditions := mw.Status.Conditions

	if len(conditions) > 0 {
		for _, condition := range conditions {
			if condition.Status == metav1.ConditionTrue {
				switch {
				case condition.Type == ocmworkv1.WorkApplied:
					applied = true
				case condition.Type == ocmworkv1.WorkAvailable:
					available = true
				case condition.Type == ocmworkv1.WorkDegraded:
					degraded = true
				}
			}
		}
	}

	return applied && available && !degraded
}

func (mwu *MWUtil) CreateOrUpdateVRGManifestWork(
	name, namespace, homeCluster string,
	vrg rmn.VolumeReplicationGroup, annotations map[string]string,
) (ctrlutil.OperationResult, error) {
	manifestWork, err := mwu.generateVRGManifestWork(name, namespace, homeCluster, vrg, annotations)
	if err != nil {
		return ctrlutil.OperationResultNone, err
	}

	return mwu.createOrUpdateManifestWork(manifestWork, homeCluster)
}

func (mwu *MWUtil) generateVRGManifestWork(name, namespace, homeCluster string,
	vrg rmn.VolumeReplicationGroup, annotations map[string]string,
) (*ocmworkv1.ManifestWork, error) {
	vrgClientManifest, err := mwu.generateVRGManifest(vrg)
	if err != nil {
		mwu.Log.Error(err, "failed to generate VolumeReplicationGroup manifest")

		return nil, err
	}

	manifests := []ocmworkv1.Manifest{*vrgClientManifest}

	return mwu.newManifestWork(
		fmt.Sprintf(ManifestWorkNameFormat, name, namespace, MWTypeVRG),
		homeCluster,
		map[string]string{},
		manifests, annotations), nil
}

func (mwu *MWUtil) generateVRGManifest(vrg rmn.VolumeReplicationGroup) (*ocmworkv1.Manifest, error) {
	return mwu.GenerateManifest(vrg)
}

// MaintenanceMode ManifestWork creation
func (mwu *MWUtil) CreateOrUpdateMModeManifestWork(
	name, cluster string,
	mMode rmn.MaintenanceMode, annotations map[string]string,
) error {
	manifestWork, err := mwu.generateMModeManifestWork(name, cluster, mMode, annotations)
	if err != nil {
		return err
	}

	_, err = mwu.createOrUpdateManifestWork(manifestWork, cluster)

	return err
}

func (mwu *MWUtil) generateMModeManifestWork(name, cluster string,
	mMode rmn.MaintenanceMode, annotations map[string]string,
) (*ocmworkv1.ManifestWork, error) {
	mModeManifest, err := mwu.generateMModeManifest(mMode)
	if err != nil {
		mwu.Log.Error(err, "failed to generate MaintenanceMode manifest")

		return nil, err
	}

	manifests := []ocmworkv1.Manifest{*mModeManifest}

	return mwu.newManifestWork(
		fmt.Sprintf(ManifestWorkNameFormatClusterScope, name, MWTypeMMode),
		cluster,
		map[string]string{
			MModesLabel: "",
		},
		manifests, annotations), nil
}

func (mwu *MWUtil) generateMModeManifest(mMode rmn.MaintenanceMode) (*ocmworkv1.Manifest, error) {
	return mwu.GenerateManifest(mMode)
}

func (mwu *MWUtil) ListMModeManifests(cluster string) (*ocmworkv1.ManifestWorkList, error) {
	matchLabels := map[string]string{
		MModesLabel: "",
	}
	listOptions := []client.ListOption{
		client.InNamespace(cluster),
		client.MatchingLabels(matchLabels),
	}

	mModeMWs := &ocmworkv1.ManifestWorkList{}
	err := mwu.APIReader.List(context.TODO(), mModeMWs, listOptions...)

	return mModeMWs, err
}

func ExtractMModeFromManifestWork(mw *ocmworkv1.ManifestWork) (*rmn.MaintenanceMode, error) {
	gvk := schema.GroupVersionKind{
		Group:   rmn.GroupVersion.Group,
		Version: rmn.GroupVersion.Version,
		Kind:    "MaintenanceMode",
	}

	rawObject, err := GetRawExtension(mw.Spec.Workload.Manifests, gvk)
	if err != nil {
		return nil, fmt.Errorf("failed fetching MaintenanceMode from manifest %w", err)
	}

	if rawObject == nil {
		return nil, nil
	}

	mMode := &rmn.MaintenanceMode{}

	err = json.Unmarshal(rawObject.Raw, mMode)
	if err != nil {
		return nil, fmt.Errorf("failed unmarshaling MaintenanceMode from manifest %w", err)
	}

	return mMode, nil
}

// NetworkFence MW creation
func (mwu *MWUtil) CreateOrUpdateNFManifestWork(
	name, homeCluster string,
	nf csiaddonsv1alpha1.NetworkFence, annotations map[string]string,
) error {
	// Append ManifestWork name with NetworkFenceClassName when NetworkFenceClass is available
	if nf.Spec.NetworkFenceClassName != "" {
		name += "-" + nf.Spec.NetworkFenceClassName
	}

	manifestWork, err := mwu.generateNFManifestWork(name, homeCluster, nf, annotations)
	if err != nil {
		return err
	}

	_, err = mwu.createOrUpdateManifestWork(manifestWork, homeCluster)

	return err
}

func (mwu *MWUtil) generateNFManifestWork(name, homeCluster string,
	nf csiaddonsv1alpha1.NetworkFence, annotations map[string]string,
) (*ocmworkv1.ManifestWork, error) {
	nfClientManifest, err := mwu.generateNFManifest(nf)
	if err != nil {
		mwu.Log.Error(err, "failed to generate NetworkFence manifest")

		return nil, err
	}

	manifests := []ocmworkv1.Manifest{*nfClientManifest}

	// manifest work name for NetworkFence resource is
	// "name-type-mw"
	// name: name of the resource received from higher layer
	//       that wants to create the csiaddonsv1alpha1.NetworkFence resource
	// type: type of the resource for this ManifestWork
	return mwu.newManifestWork(
		fmt.Sprintf(ManifestWorkNameFormat, name, homeCluster, MWTypeNF),
		homeCluster,
		map[string]string{"app": "NF"},
		manifests, annotations), nil
}

func (mwu *MWUtil) generateNFManifest(nf csiaddonsv1alpha1.NetworkFence) (*ocmworkv1.Manifest, error) {
	return mwu.GenerateManifest(nf)
}

// DRClusterConfig ManifestWork creation
func (mwu *MWUtil) CreateOrUpdateDRCConfigManifestWork(cluster string, cConfig rmn.DRClusterConfig) error {
	manifestWork, err := mwu.generateDRCConfigManifestWork(cluster, cConfig)
	if err != nil {
		return err
	}

	_, err = mwu.createOrUpdateManifestWork(manifestWork, cluster)

	return err
}

func (mwu *MWUtil) generateDRCConfigManifestWork(
	cluster string,
	cConfig rmn.DRClusterConfig,
) (*ocmworkv1.ManifestWork, error) {
	cConfigManifest, err := mwu.generateDRCConfigManifest(cConfig)
	if err != nil {
		mwu.Log.Error(err, "failed to generate DRClusterConfig manifest")

		return nil, err
	}

	manifests := []ocmworkv1.Manifest{*cConfigManifest}

	return mwu.newManifestWork(
		mwu.BuildManifestWorkName(MWTypeDRCConfig),
		cluster,
		map[string]string{},
		manifests, nil), nil
}

func (mwu *MWUtil) generateDRCConfigManifest(cConfig rmn.DRClusterConfig) (*ocmworkv1.Manifest, error) {
	return mwu.GenerateManifest(cConfig)
}

func ExtractDRCConfigFromManifestWork(mw *ocmworkv1.ManifestWork) (*rmn.DRClusterConfig, error) {
	gvk := schema.GroupVersionKind{
		Group:   rmn.GroupVersion.Group,
		Version: rmn.GroupVersion.Version,
		Kind:    "DRClusterConfig",
	}

	drcConfig := &rmn.DRClusterConfig{}

	err := ExtractResourceFromManifestWork(mw, drcConfig, gvk)

	return drcConfig, err
}

func (mwu *MWUtil) IsManifestApplied(cluster, mwType string) bool {
	mw, err := mwu.FindManifestWork(mwu.BuildManifestWorkName(mwType), cluster)
	if err != nil {
		return false
	}

	deployed := IsManifestInAppliedState(mw)

	return deployed
}

// Namespace MW creation
func (mwu *MWUtil) CreateOrUpdateNamespaceManifestWork(
	name string, namespaceName string, managedClusterNamespace string,
	annotations map[string]string, labels map[string]string,
) error {
	ns := Namespace(namespaceName)
	// Set labels and annotations on the namespace object itself
	ns.Labels = labels
	ns.Annotations = annotations

	manifest, err := mwu.GenerateManifest(ns)
	if err != nil {
		return err
	}

	manifests := []ocmworkv1.Manifest{
		*manifest,
	}

	mwName := fmt.Sprintf(ManifestWorkNameFormat, name, namespaceName, MWTypeNS)
	manifestWork := mwu.newManifestWork(
		mwName,
		managedClusterNamespace,
		labels,
		manifests,
		annotations)

	manifestWork.Spec.DeleteOption = &ocmworkv1.DeleteOption{
		PropagationPolicy: ocmworkv1.DeletePropagationPolicyTypeOrphan,
	}

	_, err = mwu.createOrUpdateManifestWork(manifestWork, managedClusterNamespace)

	return err
}

func Namespace(name string) *corev1.Namespace {
	return &corev1.Namespace{
		TypeMeta: metav1.TypeMeta{Kind: "Namespace", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				CreatedByRamenLabel: "true",
			},
		},
	}
}

// Recipe MW creation
func (mwu *MWUtil) CreateOrUpdateRecipeManifestWork(
	recipe *recipev1.Recipe, managedClusterNamespace string,
) error {
	manifest, err := mwu.GenerateManifest(prepareRecipeForMW(recipe))
	if err != nil {
		return err
	}

	manifests := []ocmworkv1.Manifest{*manifest}
	mwName := fmt.Sprintf(ManifestWorkNameFormat, mwu.InstName, mwu.TargetNamespace, MWTypeRecipe)
	manifestWork := mwu.newManifestWork(
		mwName,
		managedClusterNamespace,
		map[string]string{
			"recipe": recipe.Name,
		},
		manifests,
		map[string]string{},
	)
	manifestWork.Spec.DeleteOption = &ocmworkv1.DeleteOption{
		PropagationPolicy: ocmworkv1.DeletePropagationPolicyTypeOrphan,
	}
	_, err = mwu.createOrUpdateManifestWork(manifestWork, managedClusterNamespace)

	return err
}

func prepareRecipeForMW(recipe *recipev1.Recipe) *recipev1.Recipe {
	recipeCopy := &recipev1.Recipe{
		TypeMeta:   metav1.TypeMeta{Kind: "Recipe", APIVersion: recipev1.GroupVersion.String()},
		ObjectMeta: ObjectMetaEmbedded(&recipe.ObjectMeta),
	}
	recipeCopy.Spec = recipe.Spec

	AddLabel(recipeCopy, CreatedByRamenLabel, "true")

	return recipeCopy
}

func ExtractResourceFromManifestWork(
	mw *ocmworkv1.ManifestWork,
	object client.Object,
	gvk schema.GroupVersionKind,
) error {
	rawObject, err := GetRawExtension(mw.Spec.Workload.Manifests, gvk)
	if err != nil {
		return fmt.Errorf("failed fetching %s Kind from manifest %w", gvk.Kind, err)
	}

	if rawObject == nil {
		return nil
	}

	err = json.Unmarshal(rawObject.Raw, object)
	if err != nil {
		return fmt.Errorf("failed to unmarshal %s Kind from manifest %w", gvk.Kind, err)
	}

	return nil
}

func GetRawExtension(
	manifests []ocmworkv1.Manifest,
	gvk schema.GroupVersionKind,
) (*runtime.RawExtension, error) {
	return GetRawExtensionByName(manifests, gvk, "")
}

// GetRawExtensionByName returns the first manifest matching gvk. When name is
// non-empty, the object's metadata.name must also match.
func GetRawExtensionByName(
	manifests []ocmworkv1.Manifest,
	gvk schema.GroupVersionKind,
	name string,
) (*runtime.RawExtension, error) {
	for _, manifest := range manifests {
		obj := &unstructured.Unstructured{}

		err := json.Unmarshal(manifest.Raw, obj)
		if err != nil {
			return nil, fmt.Errorf("failed to unmarshal JSON. Error %w", err)
		}

		objgvk := obj.GroupVersionKind()
		if objgvk != gvk {
			continue
		}

		if name != "" && obj.GetName() != name {
			continue
		}

		return &manifest.RawExtension, nil
	}

	return nil, nil
}

func (mwu *MWUtil) GetDrClusterManifestWork(clusterName string) (*ocmworkv1.ManifestWork, error) {
	mw, err := mwu.FindManifestWork(DrClusterManifestWorkName, clusterName)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil, nil
		}

		return nil, err
	}

	return mw, nil
}

func (mwu *MWUtil) CreateOrUpdateDrClusterManifestWork(
	clusterName string,
	objectsToAppend []interface{}, annotations map[string]string,
) error {
	objects := append(
		[]interface{}{
			vrgClusterRole,
			mModeClusterRole,
			drClusterConfigRole,
			networkFenceClusterRole,
			recipeClusterRole,
		},
		objectsToAppend...,
	)

	manifests := make([]ocmworkv1.Manifest, len(objects))

	for i, object := range objects {
		manifest, err := mwu.GenerateManifest(object)
		if err != nil {
			mwu.Log.Error(err, "failed to generate manifest", "object", object)

			return err
		}

		manifests[i] = *manifest
	}

	_, err := mwu.createOrUpdateManifestWork(
		mwu.newManifestWork(
			DrClusterManifestWorkName,
			clusterName,
			map[string]string{},
			manifests, annotations,
		),
		clusterName,
	)

	return err
}

var (
	vrgClusterRole = &rbacv1.ClusterRole{
		TypeMeta: metav1.TypeMeta{Kind: "ClusterRole", APIVersion: "rbac.authorization.k8s.io/v1"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "open-cluster-management:klusterlet-work-sa:agent:volrepgroup-edit",
			Labels: map[string]string{
				ClusterRoleAggregateLabel: "true",
				CreatedByRamenLabel:       "true",
			},
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{"ramendr.openshift.io"},
				Resources: []string{"volumereplicationgroups"},
				Verbs:     []string{"create", "get", "list", "update", "delete"},
			},
		},
	}

	mModeClusterRole = &rbacv1.ClusterRole{
		TypeMeta: metav1.TypeMeta{Kind: "ClusterRole", APIVersion: "rbac.authorization.k8s.io/v1"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "open-cluster-management:klusterlet-work-sa:agent:mmode-edit",
			Labels: map[string]string{
				ClusterRoleAggregateLabel: "true",
				CreatedByRamenLabel:       "true",
			},
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{"ramendr.openshift.io"},
				Resources: []string{"maintenancemodes"},
				Verbs:     []string{"create", "get", "list", "update", "delete"},
			},
		},
	}

	drClusterConfigRole = &rbacv1.ClusterRole{
		TypeMeta: metav1.TypeMeta{Kind: "ClusterRole", APIVersion: "rbac.authorization.k8s.io/v1"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "open-cluster-management:klusterlet-work-sa:agent:drclusterconfig-edit",
			Labels: map[string]string{
				ClusterRoleAggregateLabel: "true",
				CreatedByRamenLabel:       "true",
			},
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{"ramendr.openshift.io"},
				Resources: []string{"drclusterconfigs"},
				Verbs:     []string{"create", "get", "list", "update", "delete"},
			},
		},
	}

	networkFenceClusterRole = &rbacv1.ClusterRole{
		TypeMeta: metav1.TypeMeta{Kind: "ClusterRole", APIVersion: "rbac.authorization.k8s.io/v1"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "open-cluster-management:klusterlet-work-sa:agent:networkfence-edit",
			Labels: map[string]string{
				ClusterRoleAggregateLabel: "true",
				CreatedByRamenLabel:       "true",
			},
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{csiaddonsv1alpha1.GroupVersion.Group},
				Resources: []string{"networkfences"},
				Verbs:     []string{"create", "get", "list", "update", "delete", "watch"},
			},
		},
	}

	recipeClusterRole = &rbacv1.ClusterRole{
		TypeMeta: metav1.TypeMeta{Kind: "ClusterRole", APIVersion: "rbac.authorization.k8s.io/v1"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "open-cluster-management:klusterlet-work-sa:agent:recipe-edit",
			Labels: map[string]string{
				ClusterRoleAggregateLabel: "true",
				CreatedByRamenLabel:       "true",
			},
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{recipev1.GroupVersion.Group},
				Resources: []string{"recipes"},
				Verbs:     []string{"create", "get", "list", "update"},
			},
		},
	}
)

// CreateOrUpdateManifestWorkWithDeleteOption creates or updates a ManifestWork
// with the given manifests, delete option (may be nil), and optional
// ManifestConfigs (may be nil).
func (mwu *MWUtil) CreateOrUpdateManifestWorkWithDeleteOption(
	name, managedClusterNamespace string,
	manifests []ocmworkv1.Manifest,
	deleteOption *ocmworkv1.DeleteOption,
	annotations map[string]string,
	manifestConfigs []ocmworkv1.ManifestConfigOption,
) error {
	mw := mwu.newManifestWork(
		name,
		managedClusterNamespace,
		map[string]string{CreatedByRamenLabel: "true"},
		manifests,
		annotations,
	)
	mw.Spec.DeleteOption = deleteOption
	mw.Spec.ManifestConfigs = manifestConfigs

	_, err := mwu.createOrUpdateManifestWork(mw, managedClusterNamespace)

	return err
}

func (mwu *MWUtil) GenerateManifest(obj interface{}) (*ocmworkv1.Manifest, error) {
	objJSON, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal %v to JSON, error %w", obj, err)
	}

	manifest := &ocmworkv1.Manifest{}
	manifest.RawExtension = runtime.RawExtension{Raw: objJSON}

	return manifest, nil
}

func (mwu *MWUtil) newManifestWork(name string, mcNamespace string,
	labels map[string]string, manifests []ocmworkv1.Manifest, annotations map[string]string,
) *ocmworkv1.ManifestWork {
	mw := &ocmworkv1.ManifestWork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: mcNamespace,
			Labels:    labels,
		},
		Spec: ocmworkv1.ManifestWorkSpec{
			Workload: ocmworkv1.ManifestsTemplate{
				Manifests: manifests,
			},
		},
	}

	AddLabel(mw, CreatedByRamenLabel, "true")

	if annotations != nil {
		mw.ObjectMeta.Annotations = annotations
	}

	return mw
}

func (mwu *MWUtil) createOrUpdateManifestWork(
	mw *ocmworkv1.ManifestWork,
	managedClusternamespace string,
) (ctrlutil.OperationResult, error) {
	key := types.NamespacedName{Name: mw.Name, Namespace: managedClusternamespace}
	foundMW := &ocmworkv1.ManifestWork{}

	err := mwu.Client.Get(mwu.Ctx, key, foundMW)
	if err != nil {
		if !k8serrors.IsNotFound(err) {
			return ctrlutil.OperationResultNone, fmt.Errorf("failed to fetch ManifestWork %s: %w", key, err)
		}

		if err := mwu.Create(mwu.Ctx, mw); err != nil {
			return ctrlutil.OperationResultNone, err
		}

		mwu.Log.Info("Created ManifestWork", "name", mw.Name, "namespace", managedClusternamespace)

		return ctrlutil.OperationResultCreated, nil
	}

	if !reflect.DeepEqual(foundMW.Spec, mw.Spec) {
		err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
			if err := mwu.Client.Get(mwu.Ctx, key, foundMW); err != nil {
				return err
			}

			mw.Spec.DeepCopyInto(&foundMW.Spec)

			return mwu.Client.Update(mwu.Ctx, foundMW)
		})
		if err != nil {
			return ctrlutil.OperationResultNone,
				fmt.Errorf("failed to update ManifestWork %s: %w", key, err)
		}

		mwu.Log.Info("Updated ManifestWork", "name", mw.Name, "namespace", foundMW.Namespace)

		return ctrlutil.OperationResultUpdated, nil
	}

	return ctrlutil.OperationResultNone, nil
}

func (mwu *MWUtil) DeleteNamespaceManifestWork(mwName string, clusterName string) error {
	mw := &ocmworkv1.ManifestWork{}

	err := mwu.Client.Get(mwu.Ctx, types.NamespacedName{Name: mwName, Namespace: clusterName}, mw)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}

		return fmt.Errorf("failed to retrieve manifestwork for type: %s. Error: %w", mwName, err)
	}

	// check if the mw already has a delete Timestamp, the mw is already deleted.
	if ResourceIsDeleted(mw) {
		return nil
	}

	if mw.Spec.DeleteOption == nil {
		if err := mwu.EnsureOrphanDeleteOption(mwName, clusterName); err != nil {
			if k8serrors.IsNotFound(err) {
				// The MW was deleted without the orphan delete option, so the managed
				// resource (user namespace) may have been deleted on the managed cluster.
				// This should not happen but we must log it clearly for diagnosis.
				mwu.Log.Error(nil, "ManifestWork deleted without orphan delete option",
					"name", mwName, "namespace", clusterName)

				return nil
			}

			return err
		}
	}

	err = mwu.DeleteManifestWork(mwName, clusterName)
	if err != nil {
		return fmt.Errorf("%w", err)
	}

	return nil
}

// ensureOrphanDeleteOption sets the orphan delete option on a ManifestWork.  This is typically not needed since
// CreateOrUpdateNamespaceManifestWork always sets the delete option, but is needed for MWs created by older versions.
func (mwu *MWUtil) EnsureOrphanDeleteOption(mwName string, clusterName string) error {
	mw := &ocmworkv1.ManifestWork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      mwName,
			Namespace: clusterName,
		},
	}

	// Using a merge patch to update only the deleteOption field. The patch is applied server-side, avoiding conflicts
	// with concurrent updates to other fields.
	patch := client.RawPatch(types.MergePatchType,
		[]byte(`{"spec":{"deleteOption":{"propagationPolicy":"Orphan"}}}`))

	if err := mwu.Client.Patch(mwu.Ctx, mw, patch); err != nil {
		return fmt.Errorf("failed to set orphan delete option on ManifestWork %s/%s: %w", clusterName, mwName, err)
	}

	mwu.Log.Info("Patched ManifestWork delete option", "name", mwName, "namespace", clusterName)

	return nil
}

func (mwu *MWUtil) DeleteRecipeManifestWork(clusterName string) error {
	mwName := mwu.BuildManifestWorkName(MWTypeRecipe)
	mw := &ocmworkv1.ManifestWork{}

	err := mwu.Client.Get(mwu.Ctx, types.NamespacedName{Name: mwName, Namespace: clusterName}, mw)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}

		return fmt.Errorf("failed to retrieve manifestwork for type: %s. Error: %w", mwName, err)
	}

	if ResourceIsDeleted(mw) {
		return nil
	}

	err = mwu.DeleteManifestWork(mwName, clusterName)
	if err != nil {
		return fmt.Errorf("%w", err)
	}

	return nil
}

func (mwu *MWUtil) DeleteManifestWork(mwName, mwNamespace string) error {
	mw := &ocmworkv1.ManifestWork{}

	err := mwu.Client.Get(mwu.Ctx, types.NamespacedName{Name: mwName, Namespace: mwNamespace}, mw)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}

		return fmt.Errorf("failed to retrieve manifestwork for type: %s. Error: %w", mwName, err)
	}

	err = mwu.Client.Delete(mwu.Ctx, mw)
	if err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete MW. Error %w", err)
	}

	mwu.Log.Info("Deleted ManifestWork", "name", mwName, "namespace", mwNamespace)

	return nil
}

func (mwu *MWUtil) UpdateVRGManifestWork(vrg *rmn.VolumeReplicationGroup, mw *ocmworkv1.ManifestWork) error {
	vrgClientManifest, err := mwu.GenerateManifest(vrg)
	if err != nil {
		mwu.Log.Error(err, "failed to generate manifest")

		return fmt.Errorf("failed to generate VRG manifest (%w)", err)
	}

	mw.Spec.Workload.Manifests[0] = *vrgClientManifest

	err = mwu.Client.Update(mwu.Ctx, mw)
	if err != nil {
		return fmt.Errorf("failed to update MW (%w)", err)
	}

	mwu.Log.Info(fmt.Sprintf("Added VRG %s to MW %s for cluster %s", vrg.GetName(), mw.GetName(), mw.GetNamespace()))

	return nil
}

func ExtractVRGFromManifestWork(mw *ocmworkv1.ManifestWork) (*rmn.VolumeReplicationGroup, error) {
	if len(mw.Spec.Workload.Manifests) == 0 {
		return nil, fmt.Errorf("invalid VRG ManifestWork for type: %s", mw.Name)
	}

	vrgClientManifest := &mw.Spec.Workload.Manifests[0]
	vrg := &rmn.VolumeReplicationGroup{}

	err := yaml.Unmarshal(vrgClientManifest.RawExtension.Raw, &vrg)
	if err != nil {
		return nil, fmt.Errorf("unable to unmarshal VRG object (%w)", err)
	}

	return vrg, nil
}
