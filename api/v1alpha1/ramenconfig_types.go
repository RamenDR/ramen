// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	configv1alpha1 "k8s.io/component-base/config/v1alpha1"
)

// ControllerType is the type of controller to run
// +kubebuilder:validation:Enum=dr-hub;dr-cluster
type ControllerType string

const (
	// DRClusterType operates as the DR cluster controller on a peer cluster
	DRClusterType ControllerType = "dr-cluster"

	// DRHubType operates as the DR hub controller on a cluster managing DR across peer clusters
	DRHubType ControllerType = "dr-hub"
)

// When naming a S3 bucket, follow the bucket naming rules at:
// https://docs.aws.amazon.com/AmazonS3/latest/userguide/bucketnamingrules.html
// - Bucket names must be between 3 and 63 characters long.
// - Bucket names can consist only of lowercase letters, numbers, dots (.), and hyphens (-).
// - Bucket names must begin and end with a letter or number.
// - Bucket names must not be formatted as an IP address (for example, 192.168.5.4).
// - Bucket names must be unique within a partition. A partition is a grouping of Regions.
// - Buckets used with Amazon S3 Transfer Acceleration can't have dots (.) in their names.

// Profile of a S3 compatible store to replicate the relevant Kubernetes cluster
// state (in etcd), such as PV state, across clusters protected by Ramen.
//   - DRProtectionControl and VolumeReplicationGroup objects specify the S3
//     profile that should be used to protect the cluster state of the relevant
//     PVs.
//   - A single S3 store profile can be used by multiple DRProtectionControl and
//     VolumeReplicationGroup objects.
//   - See DRPolicy type for additional details about S3 configuration options
type S3StoreProfile struct {
	// Name of this S3 profile
	S3ProfileName string `json:"s3ProfileName"`

	// Name of the S3 bucket to protect and recover PV related cluster-data of
	// subscriptions protected by this DR policy.  This S3 bucket name is used
	// across all DR policies that use this S3 profile. Objects deposited in
	// this bucket are prefixed with the namespace-qualified name of the VRG to
	// uniquely identify objects of a particular subscription (an instance of an
	// application).  A single S3 bucket at a given endpoint may be shared by
	// multiple DR placements that are concurrently active in a given hub.
	// However, sharing an S3 bucket across multiple hub clusters can cause
	// object key name conflicts of cluster data uploaded to the bucket,
	// resulting in undefined and undesired side-effects. Hence, do not share an
	// S3 bucket at a given S3 endpoint across multiple hub clusters.  Bucket
	// name should follow AWS bucket naming rules:
	// https://docs.aws.amazon.com/AmazonS3/latest/userguide/bucketnamingrules.html
	S3Bucket string `json:"s3Bucket"`

	// S3CompatibleEndpoint is the object store endpoint for this S3 profile.
	// If the scheme is not specified, "https://" is assumed. Using "http://"
	// is insecure and should be used for testing purposes only.
	S3CompatibleEndpoint string `json:"s3CompatibleEndpoint"`

	// S3 Region; the AWS go client SDK does not have a default region; hence,
	// this is a mandatory field.
	// https://docs.aws.amazon.com/sdk-for-go/v1/developer-guide/configuring-sdk.html
	S3Region string `json:"s3Region"`

	// Reference to the secret that contains the S3 access key id and s3 secret
	// access key with the keys AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY
	// respectively.
	S3SecretRef v1.SecretReference `json:"s3SecretRef"`
	//+optional
	VeleroNamespaceSecretKeyRef *v1.SecretKeySelector `json:"veleroNamespaceSecretKeyRef,omitempty"`
	// A CA bundle to use when verifying TLS connections to the provider
	//+optional
	CACertificates []byte `json:"caCertificates,omitempty"`
}

// ControllerMetrics defines the controller metrics configuration
type ControllerMetrics struct {
	// BindAddress is the TCP address that the controller should bind to
	// for serving prometheus metrics.
	// It can be set to "0" to disable the metrics serving.
	// +optional
	BindAddress string `json:"bindAddress,omitempty"`
}

// ControllerHealth defines the health configs.
type ControllerHealth struct {
	// HealthProbeBindAddress is the TCP address that the controller should bind to
	// for serving health probes
	// It can be set to "0" or "" to disable serving the health probe.
	// +optional
	HealthProbeBindAddress string `json:"healthProbeBindAddress,omitempty"`

	// ReadinessEndpointName, defaults to "readyz"
	// +optional
	ReadinessEndpointName string `json:"readinessEndpointName,omitempty"`

	// LivenessEndpointName, defaults to "healthz"
	// +optional
	LivenessEndpointName string `json:"livenessEndpointName,omitempty"`
}

//+kubebuilder:object:root=true

// RamenConfig is the Schema for the ramenconfig API
type RamenConfig struct {
	metav1.TypeMeta `json:",inline"`

	// LeaderElection is the LeaderElection config to be used when configuring
	// the manager.Manager leader election
	// +optional
	LeaderElection *configv1alpha1.LeaderElectionConfiguration `json:"leaderElection,omitempty"`

	// Metrics contains the controller metrics configuration
	// +optional
	Metrics ControllerMetrics `json:"metrics,omitempty"`

	// Health contains the controller health configuration
	// +optional
	Health ControllerHealth `json:"health,omitempty"`
	// RamenControllerType defines the type of controller to run
	RamenControllerType ControllerType `json:"ramenControllerType"`

	// Map of S3 store profiles
	S3StoreProfiles []S3StoreProfile `json:"s3StoreProfiles,omitempty"`

	// MaxConcurrentReconciles is the maximum number of concurrent Reconciles which can be run.
	// Defaults to 1.
	MaxConcurrentReconciles int `json:"maxConcurrentReconciles,omitempty"`

	// dr-cluster operator deployment/undeployment automation configuration
	DrClusterOperator struct {
		// dr-cluster operator deployment/undeployment automation enabled
		DeploymentAutomationEnabled bool `json:"deploymentAutomationEnabled,omitempty"`

		// Enable s3 secret distribution and management across dr-clusters
		S3SecretDistributionEnabled bool `json:"s3SecretDistributionEnabled,omitempty"`

		// recipe operator (Recipe CRD) Subscription deployment automation. Only takes
		// effect when DeploymentAutomationEnabled is also true, since the Recipe
		// Subscription relies on the same dr-cluster namespace and OperatorGroup that
		// dr-cluster operator automation provisions.
		RecipeSubscription struct {
			// recipe Subscription deployment automation enabled
			Enabled bool `json:"enabled,omitempty"`

			// channel name
			ChannelName string `json:"channelName,omitempty"`

			// package name
			PackageName string `json:"packageName,omitempty"`

			// namespace name
			NamespaceName string `json:"namespaceName,omitempty"`

			// catalog source name
			CatalogSourceName string `json:"catalogSourceName,omitempty"`

			// catalog source namespace name
			CatalogSourceNamespaceName string `json:"catalogSourceNamespaceName,omitempty"`

			// cluster service version name
			ClusterServiceVersionName string `json:"clusterServiceVersionName,omitempty"`
		} `json:"recipeSubscription,omitempty"`

		// channel name
		ChannelName string `json:"channelName,omitempty"`

		// package name
		PackageName string `json:"packageName,omitempty"`

		// namespace name
		NamespaceName string `json:"namespaceName,omitempty"`

		// catalog source name
		CatalogSourceName string `json:"catalogSourceName,omitempty"`

		// catalog source namespace name
		CatalogSourceNamespaceName string `json:"catalogSourceNamespaceName,omitempty"`

		// cluster service version name
		ClusterServiceVersionName string `json:"clusterServiceVersionName,omitempty"`
	} `json:"drClusterOperator,omitempty"`

	// VolSync configuration
	VolSync struct {
		// Disabled is used to disable VolSync usage in Ramen. Defaults to false.
		Disabled bool `json:"disabled,omitempty"`

		// Default cephFS CSIDriver name used to enable ROX volumes. If this name matches
		// the PVC's storageclass provisioner, a new storageclass will be created and the
		// name of it passed to VolSync alongside the readOnly flag access mode.
		CephFSCSIDriverName string `json:"cephFSCSIDriverName,omitempty"`

		// destinationCopyMethod indicates the method that should be used when syncing
		// from source to destination. Should be Snapshot/Direct
		// default: Snapshot
		DestinationCopyMethod string `json:"destinationCopyMethod,omitempty"`
	} `json:"volSync,omitempty"`

	KubeObjectProtection struct {
		// Disabled is used to disable KubeObjectProtection usage in Ramen.
		Disabled bool `json:"disabled,omitempty"`
		// Velero namespace input
		VeleroNamespaceName string `json:"veleroNamespaceName,omitempty"`

		// KubeVirtVeleroPluginImage is the kubevirt-velero-plugin image Ramen uses when
		// patching a standalone (non-OADP) Velero Deployment to enable the plugin for
		// VM workload protection. There is no built-in default: if the plugin isn't
		// already installed and this is unset, Ramen reports an error instead of
		// guessing an image/tag. Not needed when Velero is managed by OADP, which
		// installs the plugin itself once "kubevirt" is added to its defaultPlugins.
		KubeVirtVeleroPluginImage string `json:"kubeVirtVeleroPluginImage,omitempty"`
	} `json:"kubeObjectProtection,omitempty"`

	// AdmissionPolicy configures the ValidatingAdmissionPolicies that Ramen
	// installs to restrict who can write Ramen custom resources.
	AdmissionPolicy struct {
		// Disabled removes the admission policies and stops Ramen from
		// re-creating them. Use it only to recover when a policy blocks
		// legitimate writes. Defaults to false.
		Disabled bool `json:"disabled,omitempty"`
	} `json:"admissionPolicy,omitempty"`

	MultiNamespace struct {
		// Enables feature to protect resources in namespaces other than VRG's
		FeatureEnabled   bool `json:"FeatureEnabled,omitempty"`
		VolsyncSupported bool `json:"volsyncSupported,omitempty"`
	} `json:"multiNamespace,omitempty"`

	// HubRecovery configuration
	HubRecovery struct {
		// AppliedManifestWorkEvictionGracePeriod is the value set on the global
		// KlusterletConfig while an ACM Restore of managed clusters is in progress.
		// Same format as the KlusterletConfig field: a duration such as "24h" or
		// "90m", or "INFINITE". Defaults to 24h.
		AppliedManifestWorkEvictionGracePeriod string `json:"appliedManifestWorkEvictionGracePeriod,omitempty"`
	} `json:"hubRecovery,omitempty"`

	// Unprotect deleted or deselected PVCs
	VolumeUnprotectionEnabled bool `json:"volumeUnprotectionEnabled,omitempty"`

	// RamenOpsNamespace is the namespace where resources for unmanaged apps are created
	RamenOpsNamespace string `json:"ramenOpsNamespace,omitempty"`

	// RetainNamespaceSCCAcrossPeers controls whether Security Context Constraints (SCC) annotations
	// should be retained when creating namespaces on secondary clusters during DR enablement.
	// +optional
	RetainNamespaceSCCAcrossPeers bool `json:"retainNamespaceSCCAcrossPeers,omitempty"`
}

func init() {
	SchemeBuilder.Register(&RamenConfig{})
}
