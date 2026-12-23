// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ramendr/ramen/internal/controller/util"
)

// VRG status condition types.  These condition are applicable at the VRG
// summary level and at the individual PVC level.  The ClusterDataReady
// condition is only applicable at the VRG summary level and is not a condition
// that applies to individual PVCs.
const (
	// PV data is ready. When failing over or relocating an app to a different
	// cluster, app's PVC will be able to access the storage volume only after
	// this condition is true.
	VRGConditionTypeDataReady = "DataReady"

	// PV data is protected. This means that, the PV data from the storage
	// is in complete sync with its remote peer.
	VRGConditionTypeDataProtected = "DataProtected"

	// PV cluster data is ready.  When failing over or relocating an app to a
	// different cluster, deploying the app prior to ClusterDataReady condition
	// could result in the PVCs binding to newly created PVs instead of binding
	// to their corresponding replicated PVs.  App's PVC should be deployed only
	// after this condition is true.
	VRGConditionTypeClusterDataReady = "ClusterDataReady"

	// Kube objects are ready. This condition is used to indicate that all the
	// Kube objects required for the app to be active in the cluster are ready.
	VRGConditionTypeKubeObjectsReady = "KubeObjectsReady"

	// PV cluster data is protected.  This condition indicates whether an app,
	// which is active in a cluster, has all its PV related cluster data
	// protected from a disaster by uploading it to the required S3 store(s).
	VRGConditionTypeClusterDataProtected = "ClusterDataProtected"

	// Adds explicit visibility into the controller’s automatic cleanup workflow for VM/PVC
	// resources after DR operations (e.g., failover/relocate). This condition helps operators
	// and automation understand whether cleanup is in progress, blocked, or completed.
	VRGConditionTypeAutoCleanup = "AutoCleanup"
	// VolSync related conditions. These conditions are only applicable
	// at individual PVCs and not generic VRG conditions.
	VRGConditionTypeVolSyncRepSourceSetup      = "ReplicationSourceSetup"
	VRGConditionTypeVolSyncFinalSyncInProgress = "FinalSyncInProgress"
	VRGConditionTypeVolSyncRepDestinationSetup = "ReplicationDestinationSetup"
	VRGConditionTypeVolSyncPVsRestored         = "PVsRestored"

	// Indicates no conflict in PVC and Kubernetes resource data
	// between primary and secondary clusters.
	VRGConditionTypeNoClusterDataConflict = "NoClusterDataConflict"

	// Indicates whether all VRGs sharing the same global VGR label have
	// reached the desired replication state.
	VRGConditionTypeGlobalState = "GlobalState"

	// Indicates whether this VRG's PVCs are not in use, allowing the shared
	// global VGR to transition to secondary. Only applicable for global VGR VRGs.
	VRGConditionTypeGlobalSecondary = "GlobalSecondary"

	// Indicates the status of hook execution in recipes.
	// This condition helps identify hook failures separately from other kube object protection issues.
	VRGConditionTypeHooksReady = "HooksReady"
	// Indicates destination volume info is available from the VolumeReplication resource.
	// Only set when VRs report this condition; absent means not applicable.
	VRGConditionTypeDestinationInfoAvailable = "DestinationInfoAvailable"

	// Visibility mirror of the VR/VGR Replicating condition (status, reason, CSI message).
	// Left unset when the VR does not report Replicating.
	VRGConditionTypeReplicationHealthy = "ReplicationHealthy"

	// Indicates whether the kubevirt-velero-plugin is detected, enabled and loaded in
	// the target Velero/OADP installation. Only set on VRGs protecting VM workloads;
	// absent means not applicable.
	VRGConditionTypeKubeVirtBackupReady = "KubeVirtBackupReady"
)

// VRG condition reasons
const (
	VRGConditionReasonUnused                      = "Unused"
	VRGConditionReasonInitializing                = "Initializing"
	VRGConditionReasonReplicating                 = "Replicating"
	VRGConditionReasonReplicated                  = "Replicated"
	VRGConditionReasonReady                       = "Ready"
	VRGConditionReasonDataProtected               = "DataProtected"
	VRGConditionReasonProgressing                 = "Progressing"
	VRGConditionReasonClusterDataRestored         = "Restored"
	VRGConditionReasonClusterDataUnused           = "Unused"
	VRGConditionReasonKubeObjectsRestored         = "KubeObjectsRestored"
	VRGConditionReasonKubeObjectsUnused           = "Unused"
	VRGConditionReasonError                       = "Error"
	VRGConditionReasonErrorUnknown                = "UnknownError"
	VRGConditionReasonUploading                   = "Uploading"
	VRGConditionReasonUploaded                    = "Uploaded"
	VRGConditionReasonUploadError                 = "UploadError"
	VRGConditionReasonVolSyncRepSourceInited      = "SourceInitialized"
	VRGConditionReasonVolSyncRepDestInited        = "DestinationInitialized"
	VRGConditionReasonVolSyncPVsRestored          = "Restored"
	VRGConditionReasonVolSyncFinalSyncInProgress  = "Syncing"
	VRGConditionReasonVolSyncFinalSyncComplete    = "Synced"
	VRGConditionReasonClusterDataAnnotationFailed = "AnnotationFailed"
	VRGConditionReasonPeerClassNotFound           = "PeerClassNotFound"
	VRGConditionReasonStorageIDNotFound           = "StorageIDNotFound"
	// Indicates a conflict in cluster data detected on the primary cluster.
	VRGConditionReasonClusterDataConflictPrimary = "ClusterDataConflictPrimary"

	// Indicates a conflict in cluster data detected on the secondary cluster.
	VRGConditionReasonClusterDataConflictSecondary = "ClusterDataConflictSecondary"

	// Indicates no conflict in cluster data detected on both the primary and secondary cluster.
	VRGConditionReasonNoConflictDetected = "NoConflictDetected"

	VRGConditionReasonAutoCleanupProgressing = "Progressing"
	VRGConditionReasonAutoCleanupNotFeasible = "NotFeasible"
	VRGConditionReasonAutoCleanupCompleted   = "Completed"

	// Global consensus reasons for GlobalState condition.
	ConditionReasonConsensusReached    = "ConsensusReached"
	ConditionReasonConsensusNotReached = "ConsensusNotReached"

	// Global secondary transition reasons for GlobalSecondary condition.
	VRGConditionReasonPVCsNotInUse = "PVCsNotInUse"
	VRGConditionReasonPVCsInUse    = "PVCsInUse"

	// Hook-specific condition reasons for better visibility of hook failures
	VRGConditionReasonHookExecuted = "HookExecuted"
	VRGConditionReasonHookFailed   = "HookFailed"

	// KubeVirtBackupReady condition reasons.
	VRGConditionReasonKubeVirtPluginPatching  = "Patching"
	VRGConditionReasonKubeVirtPluginNotLoaded = "NotLoaded"
)

const (
	vrgClusterDataProtectedTrueMessage         = "VRG object protected"
	kubeObjectsClusterDataProtectedTrueMessage = "Kube objects protected"
)

// Just when VRG has been picked up for reconciliation when nothing has been
// figured out yet.
func setVRGInitialCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	time := metav1.NewTime(time.Now())

	for _, conditionType := range []string{
		VRGConditionTypeDataReady,
		VRGConditionTypeDataProtected,
		VRGConditionTypeClusterDataReady,
		VRGConditionTypeKubeObjectsReady,
		VRGConditionTypeClusterDataProtected,
		VRGConditionTypeAutoCleanup,
		VRGConditionTypeNoClusterDataConflict,
		VRGConditionTypeHooksReady,
	} {
		util.SetStatusConditionIfNotFound(conditions, metav1.Condition{
			Type:               conditionType,
			Reason:             VRGConditionReasonInitializing,
			ObservedGeneration: observedGeneration,
			Status:             metav1.ConditionUnknown,
			LastTransitionTime: time,
			Message:            message,
		})
	}
}

// sets conditions when VRG as Secondary is replicating the data with Primary.
func setVRGDataReplicatingCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions,
		*newVRGDataReplicatingCondition(observedGeneration, VRGConditionReasonReplicating, message))
}

func newVRGDataReplicatingCondition(observedGeneration int64, reason, message string) *metav1.Condition {
	return &metav1.Condition{
		Type:               VRGConditionTypeDataReady,
		Reason:             reason,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionTrue,
		Message:            message,
	}
}

// sets conditions when VRG as Secondary has completed its data sync with Primary.
func setVRGDataReplicatedCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, *newVRGDataReplicatedCondition(observedGeneration, message))
}

func newVRGDataReplicatedCondition(observedGeneration int64, message string) *metav1.Condition {
	return &metav1.Condition{
		Type:               VRGConditionTypeDataReady,
		Reason:             VRGConditionReasonReplicated,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionTrue,
		Message:            message,
	}
}

// sets conditions when VRG DataProtected is correct which means
// VR reports: Degraded: True and Resync: True
// This is useful when there is a known Primary, for example post failover,
// or even post relocate before VRG deletion on old secondary (as the
// condition may change based on VR catching up to a new primary elsewhere)
// VR reports: Degraded: False and Resync: False
// This is useful when there are no known primaries and a final sync of
// data is complete across secondaries
func setVRGAsDataProtectedCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	// This means, for this VRG (as secondary) data sync has happened
	// with a remote peer. Hence DataProtected is true
	util.SetStatusCondition(conditions, *newVRGAsDataProtectedCondition(observedGeneration, message))
}

func newVRGAsDataProtectedCondition(observedGeneration int64, message string) *metav1.Condition {
	return &metav1.Condition{
		Type:               VRGConditionTypeDataProtected,
		Reason:             VRGConditionReasonDataProtected,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionTrue,
		Message:            message,
	}
}

func newVRGAsDataProtectedUnusedCondition(observedGeneration int64, message string) *metav1.Condition {
	return &metav1.Condition{
		Type:               VRGConditionTypeDataProtected,
		Reason:             VRGConditionReasonUnused,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionTrue,
		Message:            message,
	}
}

func setVRGAsDataNotProtectedCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, *newVRGAsDataNotProtectedCondition(observedGeneration, message))
}

func newVRGAsDataNotProtectedCondition(observedGeneration int64, message string) *metav1.Condition {
	return &metav1.Condition{
		Type:               VRGConditionTypeDataProtected,
		Reason:             VRGConditionReasonError,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionFalse,
		Message:            message,
	}
}

func setVRGDataProtectionProgressCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, *newVRGDataProtectionProgressCondition(observedGeneration, message))
}

func newVRGDataProtectionProgressCondition(observedGeneration int64, message string) *metav1.Condition {
	return &metav1.Condition{
		Type:               VRGConditionTypeDataProtected,
		Reason:             VRGConditionReasonReplicating,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionFalse,
		Message:            message,
	}
}

// sets conditions when Primary VRG data replication is established
func setVRGAsPrimaryReadyCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, *newVRGAsPrimaryReadyCondition(observedGeneration, VRGConditionReasonReady,
		message))
}

func newVRGAsPrimaryReadyCondition(observedGeneration int64, reason, message string) *metav1.Condition {
	return &metav1.Condition{
		Type:               VRGConditionTypeDataReady,
		Reason:             reason,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionTrue,
		Message:            message,
	}
}

// sets conditions when VRG data is progressing
func setVRGDataProgressingCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, *newVRGDataProgressingCondition(observedGeneration, message))
}

func newVRGDataProgressingCondition(observedGeneration int64, message string) *metav1.Condition {
	return &metav1.Condition{
		Type:               VRGConditionTypeDataReady,
		Reason:             VRGConditionReasonProgressing,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionFalse,
		Message:            message,
	}
}

// sets conditions when VRG sees failures in data sync
func setVRGDataErrorCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, *newVRGDataErrorCondition(observedGeneration, message))
}

func newVRGDataErrorCondition(observedGeneration int64, message string) *metav1.Condition {
	return &metav1.Condition{
		Type:               VRGConditionTypeDataReady,
		Reason:             VRGConditionReasonError,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionFalse,
		Message:            message,
	}
}

// sets conditions when VolumeReplicationGroup is unable
// to get the VolumeReplication resource from kube API
// server and it is not known what the current state of
// the VolumeReplication resource (including its existence).
func setVRGDataErrorUnknownCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, metav1.Condition{
		Type:               VRGConditionTypeDataReady,
		Reason:             VRGConditionReasonErrorUnknown,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionUnknown,
		Message:            message,
	})
}

// sets condition when PV storageID not found
func setVRGDataStorageIDNotFoundCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, metav1.Condition{
		Type:               VRGConditionTypeDataReady,
		Reason:             VRGConditionReasonStorageIDNotFound,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionUnknown,
		Message:            message,
	})
}

// sets condition when PeerClass is not found
func setVRGDataPeerClassNotFoundCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, metav1.Condition{
		Type:               VRGConditionTypeDataReady,
		Reason:             VRGConditionReasonPeerClassNotFound,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionUnknown,
		Message:            message,
	})
}

// sets conditions when PV cluster data is restored
func setVRGClusterDataReadyCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, metav1.Condition{
		Type:               VRGConditionTypeClusterDataReady,
		Reason:             VRGConditionReasonClusterDataRestored,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionTrue,
		Message:            message,
	})
}

// Used to set condition when VRG is Secondary
func setVRGClusterDataReadyConditionUnused(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, metav1.Condition{
		Type:               VRGConditionTypeClusterDataReady,
		Reason:             VRGConditionReasonClusterDataUnused,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionTrue,
		Message:            message,
	})
}

// sets conditions when PV cluster data failed to restore
func setVRGClusterDataErrorCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, metav1.Condition{
		Type:               VRGConditionTypeClusterDataReady,
		Reason:             VRGConditionReasonError,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionFalse,
		Message:            message,
	})
}

// sets conditions when PV cluster data is protected
func setVRGClusterDataProtectedCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, *newVRGClusterDataProtectedCondition(observedGeneration, message))
}

func newVRGClusterDataProtectedCondition(observedGeneration int64, message string) *metav1.Condition {
	return &metav1.Condition{
		Type:               VRGConditionTypeClusterDataProtected,
		Reason:             VRGConditionReasonUploaded,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionTrue,
		Message:            message,
	}
}

func newVRGClusterDataProtectedUnusedCondition(observedGeneration int64, message string) *metav1.Condition {
	return &metav1.Condition{
		Type:               VRGConditionTypeClusterDataProtected,
		Reason:             VRGConditionReasonUnused,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionTrue,
		Message:            message,
	}
}

// sets conditions when PV cluster data is being protected
func setVRGClusterDataProtectingCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, *newVRGClusterDataProtectingCondition(observedGeneration, message))
}

func newVRGClusterDataProtectingCondition(observedGeneration int64, message string) *metav1.Condition {
	return &metav1.Condition{
		Type:               VRGConditionTypeClusterDataProtected,
		Reason:             VRGConditionReasonUploading,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionFalse,
		Message:            message,
	}
}

// sets conditions when PV cluster data failed to be protected
func setVRGClusterDataUnprotectedCondition(
	conditions *[]metav1.Condition, observedGeneration int64, reason, message string,
) {
	util.SetStatusCondition(conditions, *newVRGClusterDataUnprotectedCondition(observedGeneration, reason, message))
}

func newVRGClusterDataUnprotectedCondition(observedGeneration int64, reason, message string) *metav1.Condition {
	return &metav1.Condition{
		Type:               VRGConditionTypeClusterDataProtected,
		Reason:             reason,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionFalse,
		Message:            message,
	}
}

// sets conditions when Kube objects are restored
func setVRGKubeObjectsReadyCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, metav1.Condition{
		Type:               VRGConditionTypeKubeObjectsReady,
		Reason:             VRGConditionReasonKubeObjectsRestored,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionTrue,
		Message:            message,
	})
}

// Used to set condition when VRG is Secondary
func setVRGKubeObjectsReadyConditionUnused(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, metav1.Condition{
		Type:               VRGConditionTypeKubeObjectsReady,
		Reason:             VRGConditionReasonKubeObjectsUnused,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionTrue,
		Message:            message,
	})
}

// sets conditions when Kube objects failed to restore
func setVRGKubeObjectsErrorCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, metav1.Condition{
		Type:               VRGConditionTypeKubeObjectsReady,
		Reason:             VRGConditionReasonError,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionFalse,
		Message:            message,
	})
}

// sets conditions when Primary VolSync has finished setting up the Replication Source
func setVRGConditionTypeVolSyncRepSourceSetupComplete(conditions *[]metav1.Condition, observedGeneration int64,
	message string,
) {
	util.SetStatusCondition(conditions, metav1.Condition{
		Type:               VRGConditionTypeVolSyncRepSourceSetup,
		Reason:             VRGConditionReasonVolSyncRepSourceInited,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionTrue,
		Message:            message,
	})
}

// sets conditions when Primary anccountered an error initializing the Replication Source
func setVRGConditionTypeVolSyncRepSourceSetupError(conditions *[]metav1.Condition, observedGeneration int64,
	message string,
) {
	util.SetStatusCondition(conditions, metav1.Condition{
		Type:               VRGConditionTypeVolSyncRepSourceSetup,
		Reason:             VRGConditionReasonError,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionFalse,
		Message:            message,
	})
}

// sets conditions when Primary VolSync has finished setting up the Replication Destination
func setVRGConditionTypeVolSyncPVRestoreComplete(conditions *[]metav1.Condition, observedGeneration int64,
	message string,
) {
	util.SetStatusCondition(conditions, metav1.Condition{
		Type:               VRGConditionTypeVolSyncPVsRestored,
		Reason:             VRGConditionReasonVolSyncPVsRestored,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionTrue,
		Message:            message,
	})
}

// sets conditions when Primary anccountered an error initializing the Replication Destination
func setVRGConditionTypeVolSyncPVRestoreError(conditions *[]metav1.Condition, observedGeneration int64,
	message string,
) {
	util.SetStatusCondition(conditions, metav1.Condition{
		Type:               VRGConditionTypeVolSyncPVsRestored,
		Reason:             VRGConditionReasonError,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionFalse,
		Message:            message,
	})
}

// Set NoClusterDataConflictCondition
func updateVRGNoClusterDataConflictCondition(observedGeneration int64,
	status metav1.ConditionStatus, reason, message string,
) *metav1.Condition {
	return &metav1.Condition{
		Type:               VRGConditionTypeNoClusterDataConflict,
		Status:             status,
		ObservedGeneration: observedGeneration,
		Reason:             reason,
		Message:            message,
	}
}

func setVRGAutoCleanupCondition(conditions *[]metav1.Condition, observedGeneration int64,
	status metav1.ConditionStatus, reason, message string,
) {
	autoCleanupCondition := &metav1.Condition{
		Type:               VRGConditionTypeAutoCleanup,
		Status:             status,
		ObservedGeneration: observedGeneration,
		Reason:             reason,
		Message:            message,
	}
	util.SetStatusCondition(conditions, *autoCleanupCondition)
}

// sets conditions when hook execution succeeds
func setVRGHookExecutedCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, metav1.Condition{
		Type:               VRGConditionTypeHooksReady,
		Reason:             VRGConditionReasonHookExecuted,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionTrue,
		Message:            message,
	})
}

// sets conditions when hook execution fails
func setVRGHookFailedCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, metav1.Condition{
		Type:               VRGConditionTypeHooksReady,
		Reason:             VRGConditionReasonHookFailed,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionFalse,
		Message:            message,
	})
}

// sets condition when the kubevirt-velero-plugin is confirmed mounted and loaded
func setVRGKubeVirtBackupReadyCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, metav1.Condition{
		Type:               VRGConditionTypeKubeVirtBackupReady,
		Reason:             VRGConditionReasonReady,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionTrue,
		Message:            message,
	})
}

// sets condition while the Velero/OADP resource is being patched to enable the plugin
func setVRGKubeVirtBackupPatchingCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, metav1.Condition{
		Type:               VRGConditionTypeKubeVirtBackupReady,
		Reason:             VRGConditionReasonKubeVirtPluginPatching,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionFalse,
		Message:            message,
	})
}

// sets condition when the plugin has been configured but isn't confirmed loaded yet
// (e.g. Velero rollout still in progress)
func setVRGKubeVirtBackupNotReadyCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, metav1.Condition{
		Type:               VRGConditionTypeKubeVirtBackupReady,
		Reason:             VRGConditionReasonKubeVirtPluginNotLoaded,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionFalse,
		Message:            message,
	})
}

// sets condition when detecting or enabling the plugin fails
func setVRGKubeVirtBackupErrorCondition(conditions *[]metav1.Condition, observedGeneration int64, message string) {
	util.SetStatusCondition(conditions, metav1.Condition{
		Type:               VRGConditionTypeKubeVirtBackupReady,
		Reason:             VRGConditionReasonError,
		ObservedGeneration: observedGeneration,
		Status:             metav1.ConditionFalse,
		Message:            message,
	})
}
