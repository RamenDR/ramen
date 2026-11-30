// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/go-logr/logr"
	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	configv1alpha1 "k8s.io/component-base/config/v1alpha1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/yaml"

	ramendrv1alpha1 "github.com/ramendr/ramen/api/v1alpha1"
	rameninternalconfig "github.com/ramendr/ramen/internal/config"
	rmnutil "github.com/ramendr/ramen/internal/controller/util"
)

const (
	hubName                                            = "hub"
	drClusterName                                      = "dr-cluster"
	operatorNamePrefix                                 = "ramen-"
	operatorNameSuffix                                 = "-operator"
	hubOperatorNameDefault                             = operatorNamePrefix + hubName + operatorNameSuffix
	drClusterOperatorNameDefault                       = operatorNamePrefix + drClusterName + operatorNameSuffix
	configMapNameSuffix                                = "-config"
	HubOperatorConfigMapName                           = hubOperatorNameDefault + configMapNameSuffix
	DrClusterOperatorConfigMapName                     = drClusterOperatorNameDefault + configMapNameSuffix
	leaderElectionResourceNameSuffix                   = ".ramendr.openshift.io"
	HubLeaderElectionResourceName                      = hubName + leaderElectionResourceNameSuffix
	drClusterLeaderElectionResourceName                = drClusterName + leaderElectionResourceNameSuffix
	ConfigMapRamenConfigKeyName                        = "ramen_manager_config.yaml"
	drClusterOperatorPackageNameDefault                = drClusterOperatorNameDefault
	drClusterOperatorChannelNameDefault                = "alpha"
	drClusterOperatorCatalogSourceNameDefault          = "ramen-catalog"
	drClusterOperatorClusterServiceVersionNameDefault  = drClusterOperatorPackageNameDefault + ".v0.0.1"
	recipeSubscriptionPackageNameDefault               = "recipe"
	recipeSubscriptionChannelNameDefault               = "alpha"
	recipeSubscriptionClusterServiceVersionNameDefault = recipeSubscriptionPackageNameDefault + ".v0.0.1"
	recipeSubscriptionName                             = "recipe-subscription"
	drClusterSubscriptionName                          = "ramen-dr-cluster-subscription"
	DefaultCephFSCSIDriverName                         = "openshift-storage.cephfs.csi.ceph.com"
	VeleroNamespaceNameDefault                         = "velero"
	veleroNamespaceNameDefaultOCP                      = "openshift-adp"
	DefaultVolSyncCopyMethod                           = "Snapshot"
	DefaultAppliedManifestWorkEvictionGracePeriod      = "24h"
	defaultMaxConcurrentReconciles                     = 50
	openshiftOperatorsNamespace                        = "openshift-operators"
	openshiftDRSystemNamespace                         = "openshift-dr-system"
	openshiftDROpsNamespace                            = "openshift-dr-ops"
)

// FIXME
const NoS3StoreAvailable = "NoS3"

var ControllerType ramendrv1alpha1.ControllerType

// LeaderElectionResourceName returns the leader election lease name for the
// given controller type.
func LeaderElectionResourceName(controllerType ramendrv1alpha1.ControllerType) string {
	switch controllerType {
	case ramendrv1alpha1.DRHubType:
		return HubLeaderElectionResourceName
	case ramendrv1alpha1.DRClusterType:
		return drClusterLeaderElectionResourceName
	default:
		panic(fmt.Sprintf("unknown controller type %q", controllerType))
	}
}

func DefaultRamenConfig(controllerType ramendrv1alpha1.ControllerType) *ramendrv1alpha1.RamenConfig {
	leaderElectionResourceName := LeaderElectionResourceName(controllerType)

	leaderElect := true

	cfg := &ramendrv1alpha1.RamenConfig{
		TypeMeta: metav1.TypeMeta{
			APIVersion: ramendrv1alpha1.GroupVersion.String(),
			Kind:       "RamenConfig",
		},
		MaxConcurrentReconciles: defaultMaxConcurrentReconciles,
		Health: ramendrv1alpha1.ControllerHealth{
			HealthProbeBindAddress: ":8081",
		},
		Metrics: ramendrv1alpha1.ControllerMetrics{
			BindAddress: "0.0.0.0:9289",
		},
		LeaderElection: &configv1alpha1.LeaderElectionConfiguration{
			LeaderElect:  &leaderElect,
			ResourceName: leaderElectionResourceName,
		},
		RamenOpsNamespace:             "ramen-ops",
		VolumeUnprotectionEnabled:     true,
		RetainNamespaceSCCAcrossPeers: true,
	}

	cfg.DrClusterOperator.DeploymentAutomationEnabled = true
	cfg.DrClusterOperator.S3SecretDistributionEnabled = true
	cfg.DrClusterOperator.RecipeSubscription.Enabled = true

	cfg.KubeObjectProtection.VeleroNamespaceName = VeleroNamespaceNameDefault
	cfg.VolSync.DestinationCopyMethod = "Direct"
	cfg.VolSync.Disabled = false

	cfg.MultiNamespace.FeatureEnabled = true
	cfg.MultiNamespace.VolsyncSupported = true

	return cfg
}

func LoadControllerConfig(log logr.Logger) (ramenConfig *ramendrv1alpha1.RamenConfig) {
	controllerType := os.Getenv("RAMEN_CONTROLLER_TYPE")
	if controllerType == "" {
		panic(fmt.Errorf("RAMEN_CONTROLLER_TYPE environment variable must be set"))
	}

	ct := ramendrv1alpha1.ControllerType(controllerType)
	if ct != ramendrv1alpha1.DRHubType && ct != ramendrv1alpha1.DRClusterType {
		panic(fmt.Errorf("invalid controller type specified (%s), should be one of [%s|%s]",
			ct, ramendrv1alpha1.DRHubType, ramendrv1alpha1.DRClusterType))
	}

	ControllerType = ct

	log.Info("loading Ramen configuration from defaults", "controllerType", ct)

	return DefaultRamenConfig(ct)
}

// DeprecatedManagerOptionWarnings returns a warning for each manager option
// still present in the RamenConfig that differs from the effective manager
// options. These RamenConfig fields are deprecated and ignored: the manager
// options are set only via command line flags.
func DeprecatedManagerOptionWarnings(ramenConfig *ramendrv1alpha1.RamenConfig, options *ctrl.Options) []string {
	var warnings []string

	deprecated := func(field, configValue, effectiveValue, flag string) {
		warnings = append(warnings, fmt.Sprintf(
			"RamenConfig %s %q is deprecated and ignored; the manager uses %q from the %s flag",
			field, configValue, effectiveValue, flag))
	}

	if address := ramenConfig.Health.HealthProbeBindAddress; address != "" &&
		address != options.HealthProbeBindAddress {
		deprecated("health.healthProbeBindAddress", address,
			options.HealthProbeBindAddress, "--health-probe-bind-address")
	}

	if address := ramenConfig.Metrics.BindAddress; address != "" &&
		address != options.Metrics.BindAddress {
		deprecated("metrics.bindAddress", address,
			options.Metrics.BindAddress, "--metrics-bind-address")
	}

	if ramenConfig.LeaderElection != nil {
		if leaderElect := ramenConfig.LeaderElection.LeaderElect; leaderElect != nil &&
			*leaderElect != options.LeaderElection {
			deprecated("leaderElection.leaderElect", fmt.Sprintf("%t", *leaderElect),
				fmt.Sprintf("%t", options.LeaderElection), "--leader-elect")
		}

		if name := ramenConfig.LeaderElection.ResourceName; name != "" &&
			name != options.LeaderElectionID {
			warnings = append(warnings, fmt.Sprintf(
				"RamenConfig leaderElection.resourceName %q is deprecated and ignored; "+
					"the manager uses %q derived from the controller type",
				name, options.LeaderElectionID))
		}
	}

	return warnings
}

// MetricsServerOptions returns the manager metrics server options for the
// given bind address. A bind address of "0" disables the metrics server.
func MetricsServerOptions(bindAddress string) metricsserver.Options {
	if bindAddress == "0" {
		return metricsserver.Options{BindAddress: "0"}
	}

	// Use /etc/metrics-certs for OpenShift Service CA or
	// cert-manager certs. Falls back to auto-generated certs if
	// directory doesn't exist
	return metricsserver.Options{
		BindAddress:    bindAddress,
		SecureServing:  true,
		CertDir:        "/etc/metrics-certs",
		FilterProvider: filters.WithAuthenticationAndAuthorization,
	}
}

func GetRamenConfigS3StoreProfile(ctx context.Context, apiReader client.Reader, profileName string) (
	s3StoreProfile ramendrv1alpha1.S3StoreProfile, err error,
) {
	_, ramenConfig, err := ConfigMapGet(ctx, apiReader)
	if err != nil {
		return s3StoreProfile, err
	}

	s3StoreProfilePointer := RamenConfigS3StoreProfilePointerGet(ramenConfig, profileName)

	if s3StoreProfilePointer == nil {
		err = fmt.Errorf("s3 profile %s not found in RamenConfig", profileName)

		return s3StoreProfile, err
	}

	s3StoreProfile = *s3StoreProfilePointer

	err = s3StoreProfileFormatCheck(&s3StoreProfile)

	return
}

func RamenConfigS3StoreProfilePointerGet(ramenConfig *ramendrv1alpha1.RamenConfig, profileName string,
) *ramendrv1alpha1.S3StoreProfile {
	for i := range ramenConfig.S3StoreProfiles {
		s3Profile := &ramenConfig.S3StoreProfiles[i]
		if s3Profile.S3ProfileName == profileName {
			return s3Profile
		}
	}

	return nil
}

func s3StoreProfileFormatCheck(s3StoreProfile *ramendrv1alpha1.S3StoreProfile) (err error) {
	s3Endpoint := s3StoreProfile.S3CompatibleEndpoint
	if s3Endpoint == "" {
		err = fmt.Errorf("s3 endpoint has not been configured in s3 profile %s",
			s3StoreProfile.S3ProfileName)

		return err
	}

	_, err = url.ParseRequestURI(s3Endpoint)
	if err != nil {
		err = fmt.Errorf("invalid s3 endpoint <%s> in "+
			"profile %s, reason: %w", s3Endpoint, s3StoreProfile.S3ProfileName, err)

		return err
	}

	s3Bucket := s3StoreProfile.S3Bucket
	if s3Bucket == "" {
		err = fmt.Errorf("s3 bucket has not been configured in s3 profile %s",
			s3StoreProfile.S3ProfileName)

		return err
	}

	return nil
}

func getMaxConcurrentReconciles(ramenConfig *ramendrv1alpha1.RamenConfig) int {
	const defaultMaxConcurrentReconciles = 1

	if ramenConfig == nil {
		return defaultMaxConcurrentReconciles
	}

	if ramenConfig.MaxConcurrentReconciles == 0 {
		return defaultMaxConcurrentReconciles
	}

	return ramenConfig.MaxConcurrentReconciles
}

func ramenOperatorConfigMapName() string {
	switch ControllerType {
	case ramendrv1alpha1.DRHubType:
		return HubOperatorConfigMapName
	case ramendrv1alpha1.DRClusterType:
		return DrClusterOperatorConfigMapName
	default:
		panic(fmt.Errorf("invalid controller type specified (%s), should be one of [%s|%s]",
			ControllerType, ramendrv1alpha1.DRHubType, ramendrv1alpha1.DRClusterType))
	}
}

func copyDrClusterOperatorSubscriptionFields(dst, src *ramendrv1alpha1.RamenConfig) {
	// In-memory src carries the hub subscription overlay (or compiled defaults).
	// Re-apply onto dst after user YAML merge. DR-cluster controllers skip this:
	// ConfigMap content comes from the hub via ManifestWork and must not be
	// replaced with local defaults.
	if ControllerType != ramendrv1alpha1.DRHubType || dst == nil || src == nil {
		return
	}

	s := src.DrClusterOperator
	d := &dst.DrClusterOperator

	d.ChannelName = s.ChannelName
	d.PackageName = s.PackageName
	d.NamespaceName = s.NamespaceName
	d.CatalogSourceName = s.CatalogSourceName
	d.CatalogSourceNamespaceName = s.CatalogSourceNamespaceName
	d.ClusterServiceVersionName = s.ClusterServiceVersionName
}

// copyRecipeSubscriptionFields re-applies hub Subscription overlay fields
// for RecipeSubscription after user YAML merge (channel and catalog only).
func copyRecipeSubscriptionFields(dst, src *ramendrv1alpha1.RamenConfig) {
	if ControllerType != ramendrv1alpha1.DRHubType || dst == nil || src == nil {
		return
	}

	s := src.DrClusterOperator.RecipeSubscription
	d := &dst.DrClusterOperator.RecipeSubscription

	d.ChannelName = s.ChannelName
	d.CatalogSourceName = s.CatalogSourceName
	d.CatalogSourceNamespaceName = s.CatalogSourceNamespaceName
}

func CreateOrUpdateConfigMap(
	ctx context.Context,
	c client.Client,
	r client.Reader,
	defaultRamenConfig *ramendrv1alpha1.RamenConfig,
	log logr.Logger,
) (*ramendrv1alpha1.RamenConfig, error) {
	if defaultRamenConfig == nil {
		return nil, fmt.Errorf("defaultRamenConfig must not be nil")
	}

	configMapName := ramenOperatorConfigMapName()

	configMap := &corev1.ConfigMap{}
	key := types.NamespacedName{
		Namespace: RamenOperatorNamespace(),
		Name:      configMapName,
	}

	updateDrClusterOperatorFromSubscription(ctx, r, defaultRamenConfig, log)

	if err := r.Get(ctx, key, configMap); err != nil {
		if !k8serrors.IsNotFound(err) {
			return nil, err
		}

		return configMapCreate(ctx, c, key.Name, defaultRamenConfig, log)
	}

	defaultYAML, err := yaml.Marshal(defaultRamenConfig)
	if err != nil {
		return nil, err
	}

	userYAML := []byte(configMap.Data[ConfigMapRamenConfigKeyName])

	merged, err := rameninternalconfig.Merge(defaultYAML, userYAML)
	if err != nil {
		return nil, err
	}

	copyDrClusterOperatorSubscriptionFields(&merged, defaultRamenConfig)
	copyRecipeSubscriptionFields(&merged, defaultRamenConfig)

	return configMapUpdate(ctx, c, configMap, &merged, log)
}

func configMapCreate(
	ctx context.Context,
	c client.Client,
	configMapName string,
	desiredRamenConfig *ramendrv1alpha1.RamenConfig,
	log logr.Logger,
) (*ramendrv1alpha1.RamenConfig, error) {
	userKey := types.NamespacedName{
		Namespace: RamenOperatorNamespace(),
		Name:      configMapName,
	}

	newConfigMap, err := ConfigMapNew(userKey.Namespace, userKey.Name, desiredRamenConfig)
	if err != nil {
		return nil, err
	}

	if err = c.Create(ctx, newConfigMap); err != nil {
		return nil, err
	}

	log.Info("created configmap", "namespace", newConfigMap.Namespace, "name", newConfigMap.Name)

	return desiredRamenConfig, nil
}

func disownOLMManagedConfigMap(cm *corev1.ConfigMap, log logr.Logger) {
	// Older OLM installs created this ConfigMap from the CSV bundle.
	// When upgrading to a non-OLM-owned ConfigMap, remove ownership metadata so
	// the ConfigMap is not garbage collected when the old CSV is deleted.
	if len(cm.OwnerReferences) > 0 {
		log.Info("Removing ramen configmap owner references",
			"name", cm.Name,
			"namespace", cm.Namespace,
			"ownerReferences", cm.OwnerReferences)
		cm.OwnerReferences = nil
	}

	// OLM adds these labels so it can track and reconcile bundle-owned objects.
	// Remove them when taking ownership of the ConfigMap so OLM no longer treats
	// it as part of the Subscription/CSV lifecycle.
	for _, key := range []string{
		"olm.managed",
		"operators.coreos.com/odr-hub-operator.openshift-operators",
	} {
		if v, ok := cm.Labels[key]; ok {
			log.Info("Remove ramen config map label",
				"key", key,
				"value", v,
				"name", cm.Name,
				"namespace", cm.Namespace)
			delete(cm.Labels, key)
		}
	}
}

func configMapUpdate(
	ctx context.Context,
	c client.Client,
	userConfigMap *corev1.ConfigMap,
	desiredRamenConfig *ramendrv1alpha1.RamenConfig,
	log logr.Logger,
) (*ramendrv1alpha1.RamenConfig, error) {
	disownOLMManagedConfigMap(userConfigMap, log)

	desiredBytes, err := yaml.Marshal(desiredRamenConfig)
	if err != nil {
		return nil, err
	}

	if userConfigMap.Data == nil {
		userConfigMap.Data = map[string]string{}
	}

	userConfigMap.Data[ConfigMapRamenConfigKeyName] = string(desiredBytes)
	if err := c.Update(ctx, userConfigMap); err != nil {
		return nil, err
	}

	log.Info("updated configmap (merged onto defaults)",
		"namespace", userConfigMap.Namespace, "name", userConfigMap.Name)

	return desiredRamenConfig, nil
}

func ConfigMapNew(
	namespaceName string,
	name string,
	ramenConfig *ramendrv1alpha1.RamenConfig,
) (*corev1.ConfigMap, error) {
	ramenConfigYaml, err := yaml.Marshal(ramenConfig)
	if err != nil {
		return nil, fmt.Errorf("config map yaml marshal %w", err)
	}

	cm := &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{Kind: "ConfigMap", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespaceName,
		},
		Data: map[string]string{
			ConfigMapRamenConfigKeyName: string(ramenConfigYaml),
		},
	}

	rmnutil.AddLabel(cm, rmnutil.CreatedByRamenLabel, "true")

	return cm, nil
}

func ConfigMapGet(
	ctx context.Context,
	apiReader client.Reader,
) (configMap *corev1.ConfigMap, ramenConfig *ramendrv1alpha1.RamenConfig, err error) {
	configMapName := ramenOperatorConfigMapName()

	configMap = &corev1.ConfigMap{}
	if err = apiReader.Get(
		ctx,
		types.NamespacedName{
			Namespace: RamenOperatorNamespace(),
			Name:      configMapName,
		},
		configMap,
	); err != nil {
		return
	}

	ramenConfig = &ramendrv1alpha1.RamenConfig{}
	err = yaml.Unmarshal([]byte(configMap.Data[ConfigMapRamenConfigKeyName]), ramenConfig)

	return
}

func RamenOperatorNamespace() string {
	return os.Getenv("POD_NAMESPACE")
}

func findHubOperatorSubscription(ctx context.Context, apiReader client.Reader,
	log logr.Logger,
) *operatorsv1alpha1.Subscription {
	const hubOperatorSuffix = "-hub-operator"

	ns := RamenOperatorNamespace()

	subList := &operatorsv1alpha1.SubscriptionList{}
	if err := apiReader.List(ctx, subList, client.InNamespace(ns)); err != nil {
		log.Info("list operators.coreos.com subscriptions; continuing without hub subscription",
			"namespace", ns, "error", err)

		return nil
	}

	for i := range subList.Items {
		sub := &subList.Items[i]
		if sub.Spec != nil && strings.HasSuffix(sub.Spec.Package, hubOperatorSuffix) {
			return sub
		}
	}

	return nil
}

func applyDrClusterOperatorFromSubscription(
	sub *operatorsv1alpha1.Subscription,
	cfg *ramendrv1alpha1.RamenConfig,
) {
	const (
		hubSubstring       = "-hub-"
		clusterSubstring   = "-cluster-"
		drClusterSubstring = "-dr-cluster-"
	)

	// On OpenShift the dr-cluster package drops "dr" from its name, since the
	// operator name already contains it (odr-hub-operator and
	// odr-cluster-operator). Elsewhere it is ramen-hub-operator and
	// ramen-dr-cluster-operator.
	drClusterReplacement := drClusterSubstring
	if sub.Namespace == openshiftOperatorsNamespace {
		drClusterReplacement = clusterSubstring
	}

	spec := sub.Spec
	dco := &cfg.DrClusterOperator

	dco.ChannelName = spec.Channel
	dco.PackageName = strings.Replace(spec.Package, hubSubstring, drClusterReplacement, 1)
	dco.CatalogSourceName = spec.CatalogSource
	dco.CatalogSourceNamespaceName = spec.CatalogSourceNamespace
	csvName := sub.Status.CurrentCSV

	if csvName == "" {
		csvName = spec.StartingCSV
	}

	dco.ClusterServiceVersionName = strings.Replace(csvName, hubSubstring, drClusterReplacement, 1)
}

// applyRecipeSubscriptionFromSubscription copies channel and catalog settings from
// the hub operator Subscription onto RecipeSubscription. Package and CSV stay at
// Recipe defaults unless already set on the config.
func applyRecipeSubscriptionFromSubscription(
	sub *operatorsv1alpha1.Subscription,
	cfg *ramendrv1alpha1.RamenConfig,
) {
	spec := sub.Spec
	ro := &cfg.DrClusterOperator.RecipeSubscription

	ro.ChannelName = spec.Channel
	ro.CatalogSourceName = spec.CatalogSource
	ro.CatalogSourceNamespaceName = spec.CatalogSourceNamespace
}

func updateDrClusterOperatorFromSubscription(ctx context.Context, apiReader client.Reader,
	cfg *ramendrv1alpha1.RamenConfig,
	log logr.Logger,
) {
	if ControllerType != ramendrv1alpha1.DRHubType || cfg == nil {
		return
	}

	sub := findHubOperatorSubscription(ctx, apiReader, log)

	if sub == nil || sub.Spec == nil {
		return
	}

	applyDrClusterOperatorFromSubscription(sub, cfg)
	applyRecipeSubscriptionFromSubscription(sub, cfg)

	if sub.Namespace == openshiftOperatorsNamespace {
		cfg.DrClusterOperator.NamespaceName = openshiftDRSystemNamespace
		cfg.KubeObjectProtection.VeleroNamespaceName = veleroNamespaceNameDefaultOCP
		cfg.RamenOpsNamespace = openshiftDROpsNamespace
	}
}

func RamenOperandsNamespace(config ramendrv1alpha1.RamenConfig) string {
	return config.RamenOpsNamespace
}

// vrgAdminNamespaceNames returns the namespace names where the vrg objects can
// be created for multi namespace protection.  The list includes the namespace
// where the ramen operator pod is running.  This is to keep backward
// compatibility with existing multi namespace protection.
func vrgAdminNamespaceNames(config ramendrv1alpha1.RamenConfig) []string {
	return []string{RamenOperandsNamespace(config), RamenOperatorNamespace()}
}

// drpcAdminNamespaceName returns the namespace name where the drpc objects can
// be created for multi namespace protection. The DRPC must be created only in
// RamenOperandsNamespace for multi namespace protection.
func drpcAdminNamespaceName(config ramendrv1alpha1.RamenConfig) string {
	return RamenOperandsNamespace(config)
}

func drClusterOperatorChannelNameOrDefault(ramenConfig *ramendrv1alpha1.RamenConfig) string {
	if ramenConfig.DrClusterOperator.ChannelName == "" {
		return drClusterOperatorChannelNameDefault
	}

	return ramenConfig.DrClusterOperator.ChannelName
}

func drClusterOperatorPackageNameOrDefault(ramenConfig *ramendrv1alpha1.RamenConfig) string {
	if ramenConfig.DrClusterOperator.PackageName == "" {
		return drClusterOperatorPackageNameDefault
	}

	return ramenConfig.DrClusterOperator.PackageName
}

func drClusterOperatorNamespaceNameOrDefault(ramenConfig *ramendrv1alpha1.RamenConfig) string {
	if ramenConfig.DrClusterOperator.NamespaceName == "" {
		return RamenOperatorNamespace()
	}

	return ramenConfig.DrClusterOperator.NamespaceName
}

func drClusterOperatorCatalogSourceNameOrDefault(ramenConfig *ramendrv1alpha1.RamenConfig) string {
	if ramenConfig.DrClusterOperator.CatalogSourceName == "" {
		return drClusterOperatorCatalogSourceNameDefault
	}

	return ramenConfig.DrClusterOperator.CatalogSourceName
}

func drClusterOperatorCatalogSourceNamespaceNameOrDefault(ramenConfig *ramendrv1alpha1.RamenConfig) string {
	if ramenConfig.DrClusterOperator.CatalogSourceNamespaceName == "" {
		return RamenOperatorNamespace()
	}

	return ramenConfig.DrClusterOperator.CatalogSourceNamespaceName
}

func drClusterOperatorClusterServiceVersionNameOrDefault(ramenConfig *ramendrv1alpha1.RamenConfig) string {
	if ramenConfig.DrClusterOperator.ClusterServiceVersionName == "" {
		return drClusterOperatorClusterServiceVersionNameDefault
	}

	return ramenConfig.DrClusterOperator.ClusterServiceVersionName
}

func recipeSubscriptionChannelNameOrDefault(ramenConfig *ramendrv1alpha1.RamenConfig) string {
	if ramenConfig.DrClusterOperator.RecipeSubscription.ChannelName == "" {
		return recipeSubscriptionChannelNameDefault
	}

	return ramenConfig.DrClusterOperator.RecipeSubscription.ChannelName
}

func recipeSubscriptionPackageNameOrDefault(ramenConfig *ramendrv1alpha1.RamenConfig) string {
	if ramenConfig.DrClusterOperator.RecipeSubscription.PackageName == "" {
		return recipeSubscriptionPackageNameDefault
	}

	return ramenConfig.DrClusterOperator.RecipeSubscription.PackageName
}

func recipeSubscriptionNamespaceNameOrDefault(ramenConfig *ramendrv1alpha1.RamenConfig) string {
	if ramenConfig.DrClusterOperator.RecipeSubscription.NamespaceName == "" {
		return drClusterOperatorNamespaceNameOrDefault(ramenConfig)
	}

	return ramenConfig.DrClusterOperator.RecipeSubscription.NamespaceName
}

func recipeSubscriptionCatalogSourceNameOrDefault(ramenConfig *ramendrv1alpha1.RamenConfig) string {
	if ramenConfig.DrClusterOperator.RecipeSubscription.CatalogSourceName == "" {
		return drClusterOperatorCatalogSourceNameOrDefault(ramenConfig)
	}

	return ramenConfig.DrClusterOperator.RecipeSubscription.CatalogSourceName
}

func recipeSubscriptionCatalogSourceNamespaceNameOrDefault(ramenConfig *ramendrv1alpha1.RamenConfig) string {
	if ramenConfig.DrClusterOperator.RecipeSubscription.CatalogSourceNamespaceName == "" {
		return drClusterOperatorCatalogSourceNamespaceNameOrDefault(ramenConfig)
	}

	return ramenConfig.DrClusterOperator.RecipeSubscription.CatalogSourceNamespaceName
}

func recipeSubscriptionClusterServiceVersionNameOrDefault(ramenConfig *ramendrv1alpha1.RamenConfig) string {
	if ramenConfig.DrClusterOperator.RecipeSubscription.ClusterServiceVersionName == "" {
		return recipeSubscriptionClusterServiceVersionNameDefault
	}

	return ramenConfig.DrClusterOperator.RecipeSubscription.ClusterServiceVersionName
}

func cephFSCSIDriverNameOrDefault(ramenConfig *ramendrv1alpha1.RamenConfig) string {
	if ramenConfig.VolSync.CephFSCSIDriverName == "" {
		return DefaultCephFSCSIDriverName
	}

	return ramenConfig.VolSync.CephFSCSIDriverName
}

func volSyncDestinationCopyMethodOrDefault(ramenConfig *ramendrv1alpha1.RamenConfig) string {
	if ramenConfig.VolSync.DestinationCopyMethod == "" {
		return DefaultVolSyncCopyMethod
	}

	return ramenConfig.VolSync.DestinationCopyMethod
}

// appliedManifestWorkEvictionGracePeriodPattern is the validation pattern of the KlusterletConfig
// spec.appliedManifestWorkEvictionGracePeriod field. It is case sensitive.
var appliedManifestWorkEvictionGracePeriodPattern = regexp.MustCompile(`^(([0-9]+(s|m|h))+|INFINITE)$`)

// appliedManifestWorkEvictionGracePeriodOrDefault returns the configured AppliedManifestWork eviction
// grace period. The default is returned when the value is not set, or when it does not match the
// KlusterletConfig validation pattern, as the KlusterletConfig would be rejected otherwise.
func appliedManifestWorkEvictionGracePeriodOrDefault(ramenConfig *ramendrv1alpha1.RamenConfig) string {
	period := ramenConfig.HubRecovery.AppliedManifestWorkEvictionGracePeriod
	if period == "" {
		return DefaultAppliedManifestWorkEvictionGracePeriod
	}

	if !appliedManifestWorkEvictionGracePeriodPattern.MatchString(period) {
		ctrl.Log.WithName("ramenconfig").Error(
			fmt.Errorf("invalid appliedManifestWorkEvictionGracePeriod %q", period),
			"Using the default", "default", DefaultAppliedManifestWorkEvictionGracePeriod)

		return DefaultAppliedManifestWorkEvictionGracePeriod
	}

	return period
}
