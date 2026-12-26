// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	volsyncv1alpha1 "github.com/backube/volsync/api/v1alpha1"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ramendrv1alpha1 "github.com/ramendr/ramen/api/v1alpha1"
	"github.com/ramendr/ramen/internal/controller/cephfscg"
	"github.com/ramendr/ramen/internal/controller/util"
	"github.com/ramendr/ramen/internal/controller/volsync"
)

// peerClassGroupsVolSync reports whether PVCs using this StorageClass are replicated
// in a VolSync consistency group. It returns false when Async has no PeerClasses, no
// PeerClass matches the StorageClass, or the matching PeerClass has Grouping disabled,
// so those PVCs use their own ReplicationDestination. When several PeerClasses share
// the StorageClass name, the last one is used, matching findPeerClassMatchingSC.
// A missing StorageClass name is an error.
func (v *VRGInstance) peerClassGroupsVolSync(scName *string) (bool, error) {
	if scName == nil || *scName == "" {
		return false, fmt.Errorf("missing storage class name for VolSync peerClass lookup")
	}

	grouping := false

	if v.instance.Spec.Async != nil {
		for idx := range v.instance.Spec.Async.PeerClasses {
			peerClass := &v.instance.Spec.Async.PeerClasses[idx]
			if peerClass.StorageClassName == *scName {
				grouping = peerClass.Grouping
			}
		}
	}

	return grouping, nil
}

//nolint:gocognit,funlen,cyclop
func (v *VRGInstance) restorePVsAndPVCsForVolSync() (int, error) {
	v.log.Info("VolSync: Restoring VolSync PVs")

	if len(v.instance.Spec.VolSync.RDSpec) == 0 {
		v.log.Info("No RDSpec entries. There are no PVCs to restore")
		// No ReplicationDestinations (i.e. no PVCs) to restore
		return 0, nil
	}

	numPVsRestored := 0

	for _, rdSpec := range v.instance.Spec.VolSync.RDSpec {
		failoverAction := v.instance.Spec.Action == ramendrv1alpha1.VRGActionFailover

		var err error
		// Source conditions are not needed and should not be added to vrg.status.ProtectedPVCs,
		// as this would result in incorrect information.
		rdSpec.ProtectedPVC.Conditions = nil

		grouping := false

		if util.IsCGEnabledForVolSync(v.ctx, v.reconciler.APIReader) {
			if grouping, err = v.peerClassGroupsVolSync(rdSpec.ProtectedPVC.StorageClassName); err == nil && grouping {
				// Get the CG label value for this cluster.
				var cgLabelVal string

				cgLabelVal, err = v.getCGLabelValue(rdSpec.ProtectedPVC.StorageClassName,
					rdSpec.ProtectedPVC.Name, rdSpec.ProtectedPVC.Namespace)
				if err == nil {
					v.log.Info("Restoring PVC with the local consistency-group label",
						"PVC", rdSpec.ProtectedPVC.Name, "Label", cgLabelVal)

					cephfsCGHandler := cephfscg.NewVSCGHandler(
						v.ctx, v.reconciler.Client, v.instance,
						&metav1.LabelSelector{MatchLabels: map[string]string{util.ConsistencyGroupLabel: cgLabelVal}},
						v.volSyncHandler, cgLabelVal, v.log,
					)
					err = cephfsCGHandler.EnsurePVCfromRGD(rdSpec, failoverAction)
				}
			}
		}

		// Create a PVC from snapshot or for direct copy.
		if err == nil && !grouping {
			err = v.volSyncHandler.EnsurePVCfromRD(rdSpec, failoverAction)
		}

		if err != nil {
			v.log.Info(fmt.Sprintf("Unable to ensure PVC %v -- err: %v", rdSpec, err))

			protectedPVC := v.findProtectedPVC(rdSpec.ProtectedPVC.Namespace, rdSpec.ProtectedPVC.Name)
			if protectedPVC == nil {
				protectedPVC = v.addProtectedPVC(rdSpec.ProtectedPVC.Namespace, rdSpec.ProtectedPVC.Name)
				rdSpec.ProtectedPVC.DeepCopyInto(protectedPVC)
			}

			setVRGConditionTypeVolSyncPVRestoreError(&protectedPVC.Conditions, v.instance.Generation,
				fmt.Sprintf("%v", err))

			continue // Keep trying to ensure PVCs for other rdSpec
		}

		numPVsRestored++

		protectedPVC := v.findProtectedPVC(rdSpec.ProtectedPVC.Namespace, rdSpec.ProtectedPVC.Name)
		if protectedPVC == nil {
			protectedPVC = v.addProtectedPVC(rdSpec.ProtectedPVC.Namespace, rdSpec.ProtectedPVC.Name)
			rdSpec.ProtectedPVC.DeepCopyInto(protectedPVC)
		}

		setVRGConditionTypeVolSyncPVRestoreComplete(&protectedPVC.Conditions, v.instance.Generation, "PVC restored")
	}

	if numPVsRestored != len(v.instance.Spec.VolSync.RDSpec) {
		return numPVsRestored, fmt.Errorf("failed to restore all PVCs. Restored %d PVCs out of %d RDSpecs",
			numPVsRestored, len(v.instance.Spec.VolSync.RDSpec))
	}

	v.log.Info("Success restoring VolSync PVs", "Total", numPVsRestored)

	return numPVsRestored, nil
}

func (v *VRGInstance) reconcileVolSyncAsPrimary(finalSyncPrepared *bool) (requeue bool) {
	finalSyncComplete := func() {
		*finalSyncPrepared = true
		v.instance.Status.FinalSyncComplete = v.instance.Spec.RunFinalSync
	}

	if len(v.volSyncPVCs) == 0 {
		finalSyncComplete()

		return
	}

	v.log.Info(fmt.Sprintf("Reconciling VolSync as Primary. %d VolSyncPVCs", len(v.volSyncPVCs)))

	// Cleanup - this VRG is primary, cleanup if necessary
	// remove any ReplicationDestinations (that would have been created when this VRG was secondary) if they
	// are not in the RDSpec list
	err := v.volSyncHandler.CleanupRDNotInSpecList(v.instance.Spec.VolSync.RDSpec, v.instance.Spec.ReplicationState)
	if err != nil {
		v.log.Error(err, "Failed to cleanup the RDSpecs when this VRG instance was secondary")

		requeue = true

		return
	}

	*finalSyncPrepared = true

	for _, pvc := range v.volSyncPVCs {
		var finalSyncForPVCPrepared bool

		// TODO: Add deleted PVC handling here?
		requeuePVC := v.reconcilePVCAsVolSyncPrimary(pvc, &finalSyncForPVCPrepared)
		if requeuePVC {
			requeue = true
		}

		if *finalSyncPrepared {
			*finalSyncPrepared = finalSyncForPVCPrepared
		}
	}

	if requeue {
		v.log.Info("Not all ReplicationSources completed setup. We'll retry...")

		return requeue
	}

	finalSyncComplete()
	v.log.Info("Successfully reconciled VolSync as Primary")

	return requeue
}

//nolint:gocognit,funlen,cyclop,gocyclo,nestif
func (v *VRGInstance) reconcilePVCAsVolSyncPrimary(pvc corev1.PersistentVolumeClaim, finalSyncPrepared *bool,
) (requeue bool) {
	var rsSpec ramendrv1alpha1.VolSyncReplicationSourceSpec

	protectedPVC, requeue, skip := v.buildProtectedPVCForPVC(pvc)
	if requeue {
		return true
	}

	if skip {
		return false
	}

	if util.IsSubmarinerEnabled(v.instance.GetAnnotations()) {
		rsSpec = ramendrv1alpha1.VolSyncReplicationSourceSpec{
			ProtectedPVC: *protectedPVC,
		}
	} else {
		rsSpecInfo, err := v.getRSSpecForPVC(pvc)
		if err != nil {
			v.log.Info(fmt.Sprintf("Failed to find VolSyncReplicationSourceSpec for PVC %s/%s: %v",
				pvc.Namespace, pvc.Name, err))

			return true
		}

		rsSpec = *rsSpecInfo
	}

	cg, ok := v.getCGLablelFromPVC(&pvc, v.instance.Spec.RunFinalSync)

	isCGEnabled := ok && util.IsCGEnabledForVolSync(v.ctx, v.reconciler.APIReader)

	pvcNamespacedName := util.ProtectedPVCNamespacedName(*protectedPVC)

	err := v.volSyncHandler.PreparePVC(pvcNamespacedName, cg,
		isCGEnabled,
		v.volSyncHandler.IsCopyMethodDirect(),
		v.instance.Spec.PrepareForFinalSync,
		v.instance.Spec.RunFinalSync,
	)
	if err != nil {
		v.log.Info(fmt.Sprintf("Unable to Prepare PVC. We'll retry later. %v", err))

		return true
	}

	if err := v.volSyncHandler.RetainPVForPVC(pvc); err != nil {
		v.log.Info("Requeuing, as retaining PV for VolSync PVC failed", "pvcName", pvc.Name, "error", err)

		return true
	}

	if err := v.volSyncHandler.StripPVCOwnerReferences(&pvc); err != nil {
		v.log.Info("Requeuing, as stripping legacy ownerReferences failed", "pvcName", pvc.Name, "error", err)

		return true
	}

	if isCGEnabled && pvc.Spec.StorageClassName == nil {
		v.log.Info("PVC has no storage class name. We'll retry later.", "pvcName", pvc.Name)

		return true // requeue
	}

	*finalSyncPrepared = true

	if isCGEnabled {
		if v.instance.Spec.PrepareForFinalSync {
			v.log.Info("PrepareForFinalSync is true, so we will not run final sync for CG PVCs", "CG", cg)

			return true // requeue
		}

		deleted, err := cleanupRGSMarkedForDeletion(v.ctx, v.reconciler.Client, cg, pvc.GetNamespace(), v.log)
		if err != nil {
			v.log.Error(err, "Failed to cleanup ReplicationGroupSource marked for deletion")

			return true // requeue
		}
		// If the ReplicationGroupSource is marked for deletion, we will not be able to proceed with the reconciliation
		if deleted {
			v.log.Info("ReplicationGroupSource marked for deletion. We'll retry later.")

			return true // requeue
		}

		cephfsCGHandler := cephfscg.NewVSCGHandler(
			v.ctx, v.reconciler.Client, v.instance,
			&metav1.LabelSelector{MatchLabels: map[string]string{util.ConsistencyGroupLabel: cg}},
			v.volSyncHandler, cg, v.log,
		)

		rgs, finalSyncComplete, err := cephfsCGHandler.CreateOrUpdateReplicationGroupSource(
			pvc.Namespace, *pvc.Spec.StorageClassName, v.instance.Spec.RunFinalSync,
		)
		if err != nil {
			v.log.Info("Failed to CreateOrUpdateReplicationGroupSource", "err", err)

			setVRGConditionTypeVolSyncRepSourceSetupError(&protectedPVC.Conditions, v.instance.Generation,
				"VolSync setup failed")

			return true
		}

		setVRGConditionTypeVolSyncRepSourceSetupComplete(&protectedPVC.Conditions, v.instance.Generation, "Ready")

		if rgs != nil {
			protectedPVC.LastSyncTime = rgs.Status.LastSyncTime
			protectedPVC.LastSyncDuration = rgs.Status.LastSyncDuration
		}

		return v.instance.Spec.RunFinalSync && !finalSyncComplete
	}

	moverConfig := v.GetVRGMoverConfig(rsSpec.ProtectedPVC.Name, rsSpec.ProtectedPVC.Namespace)
	// reconcile RS and if runFinalSync is true, then one final sync will be run
	finalSyncComplete, rs, err := v.volSyncHandler.ReconcileRS(rsSpec, v.instance.Spec.RunFinalSync, moverConfig)
	if err != nil {
		v.log.Info(fmt.Sprintf("Failed to reconcile VolSync Replication Source for rsSpec %v. Error %v",
			rsSpec, err))

		setVRGConditionTypeVolSyncRepSourceSetupError(&protectedPVC.Conditions, v.instance.Generation,
			"VolSync setup failed")

		return true
	}

	if rs == nil {
		return true
	}

	setVRGConditionTypeVolSyncRepSourceSetupComplete(&protectedPVC.Conditions, v.instance.Generation, "Ready")

	if rs.Status != nil {
		protectedPVC.LastSyncTime = rs.Status.LastSyncTime
		protectedPVC.LastSyncDuration = rs.Status.LastSyncDuration
	}

	return v.instance.Spec.RunFinalSync && !finalSyncComplete
}

func (v *VRGInstance) buildProtectedPVCForPVC(
	pvc corev1.PersistentVolumeClaim,
) (*ramendrv1alpha1.ProtectedPVC, bool, bool) {
	newProtectedPVC := &ramendrv1alpha1.ProtectedPVC{
		Name:               pvc.Name,
		Namespace:          pvc.Namespace,
		ProtectedByVolSync: true,
		StorageClassName:   pvc.Spec.StorageClassName,
		Annotations:        PruneAnnotations(pvc.GetAnnotations()),
		Labels:             PruneLabels(pvc.Labels),
		AccessModes:        pvc.Spec.AccessModes,
		Resources:          pvc.Spec.Resources,
		VolumeMode:         pvc.Spec.VolumeMode,
	}

	if v.pvcUnprotectVolSyncIfDeleted(pvc, v.log) {
		return nil, false, true
	}

	// If PVC is already being deleted, Kubernetes rejects adding new finalizers.
	// Do not attempt to add finalizer or block reconciliation.
	if !util.ResourceIsDeleted(&pvc) {
		err := util.NewResourceUpdater(&pvc).
			AddFinalizer(volsync.PVCFinalizerProtected).
			AddLabel(util.LabelOwnerNamespaceName, v.instance.Namespace).
			AddLabel(util.LabelOwnerName, v.instance.Name).
			Update(v.ctx, v.reconciler.Client)
		if err != nil {
			v.log.Info(fmt.Sprintf("Unable to add finalizer for PVC. We'll retry later. %v", err))

			return nil, true, false // requeue
		}
	}

	protectedPVC := v.findProtectedPVC(pvc.Namespace, pvc.Name)
	if protectedPVC == nil {
		v.instance.Status.ProtectedPVCs = append(v.instance.Status.ProtectedPVCs, *newProtectedPVC)
		protectedPVC = &v.instance.Status.ProtectedPVCs[len(v.instance.Status.ProtectedPVCs)-1]
	} else if !reflect.DeepEqual(protectedPVC, newProtectedPVC) {
		newProtectedPVC.Conditions = protectedPVC.Conditions
		newProtectedPVC.DeepCopyInto(protectedPVC)
	}

	return protectedPVC, false, false
}

// getRSSpecForPVC searches the VRG spec for a VolSyncReplicationSourceSpec matching the given PVC.
// If found, it returns the matching RSSpec (e.g., with existing RsyncTLS configuration); otherwise, returns an error.
func (v *VRGInstance) getRSSpecForPVC(pvc corev1.PersistentVolumeClaim,
) (*ramendrv1alpha1.VolSyncReplicationSourceSpec, error) {
	for _, rsSpec := range v.instance.Spec.VolSync.RSSpec {
		if rsSpec.ProtectedPVC.Name == pvc.Name &&
			rsSpec.ProtectedPVC.Namespace == pvc.Namespace {
			return &rsSpec, nil
		}
	}

	return nil, fmt.Errorf("no VolSyncReplicationSourceSpec found for PVC %s/%s", pvc.Namespace, pvc.Name)
}

func (v *VRGInstance) reconcileVolSyncAsSecondary() bool {
	v.log.Info("Reconcile VolSync as Secondary", "RDSpec", v.instance.Spec.VolSync.RDSpec)

	// This might be a case where we lose the RDSpec temporarily,
	// so we don't know if workload status is truly inactive.
	idx := 0

	for _, protectedPVC := range v.instance.Status.ProtectedPVCs {
		if !protectedPVC.ProtectedByVolSync {
			v.instance.Status.ProtectedPVCs[idx] = protectedPVC
			idx++
		}
	}

	v.instance.Status.ProtectedPVCs = v.instance.Status.ProtectedPVCs[:idx]
	v.log.Info("Protected PVCs left", "ProtectedPVCs", v.instance.Status.ProtectedPVCs)

	if requeue := v.updateWorkloadActivityAsSecondary(); requeue {
		v.log.Info("Workload is still active, requeueing for VolSync reconciliation as Secondary")

		v.instance.Status.ProtectedPVCs = v.instance.Status.ProtectedPVCs[:idx]
		names := make([]string, 0, len(v.instance.Status.ProtectedPVCs))

		for _, pvc := range v.instance.Status.ProtectedPVCs {
			names = append(names, pvc.Namespace+"/"+pvc.Name)
		}

		v.log.Info("Protected PVCs left", "count", len(names), "names", names)

		if requeue := v.updateWorkloadActivityAsSecondary(); requeue {
			v.log.Info("Workload is still active, requeueing for VolSync reconciliation as Secondary")

			return true // requeue
		}
	}

	// Reset status finalsync flags and condition
	v.instance.Status.PrepareForFinalSyncComplete = false
	v.instance.Status.FinalSyncComplete = false

	if requeue := v.handleDeletingVolSyncPVCsAsSecondary(); requeue {
		return true
	}

	return v.reconcileRDSpecForDeletionOrReplication()
}

// handleDeletingVolSyncPVCsAsSecondary handles PVCs that are being deleted on the old primary
// (now secondary) during failover/relocate. For each PVC marked for deletion, it clears the
// PV claimRef so the PV goes to Available (not Released), then removes the VolSync finalizer
// to allow the PVC deletion to complete.
func (v *VRGInstance) handleDeletingVolSyncPVCsAsSecondary() bool {
	requeue := false

	for idx := range v.volSyncPVCs {
		pvc := &v.volSyncPVCs[idx]

		if !util.ResourceIsDeleted(pvc) {
			continue
		}

		v.log.Info("VolSync PVC is being deleted on secondary, preparing PV for rebinding",
			"pvcName", pvc.Name, "namespace", pvc.Namespace)

		if err := v.volSyncHandler.CleanupPVClaimRefForPVCDeletion(*pvc); err != nil {
			v.log.Error(err, "Failed to cleanup PV claimRef for PVC deletion", "pvcName", pvc.Name)

			requeue = true

			continue
		}

		err := util.NewResourceUpdater(pvc).
			RemoveFinalizer(volsync.PVCFinalizerProtected).
			Update(v.ctx, v.reconciler.Client)
		if err != nil {
			v.log.Error(err, "Failed to remove finalizer from deleting PVC", "pvcName", pvc.Name)

			requeue = true

			continue
		}

		v.log.Info("PVC finalizer removed, PV ready for rebinding", "pvcName", pvc.Name)
	}

	return requeue
}

// updateWorkloadActivityAsSecondary updates workload status of volsync PVCs if still in use by the workload. This is
// useful to set DataReady on VRG as false if VRG is being reconciled as Secondary.
func (v *VRGInstance) updateWorkloadActivityAsSecondary() bool {
	for idx := range v.volSyncPVCs {
		pvcNSName := types.NamespacedName{
			Namespace: v.volSyncPVCs[idx].GetNamespace(),
			Name:      v.volSyncPVCs[idx].GetName(),
		}

		inUse, err := v.volSyncHandler.IsPVCInUseByNonRDPod(pvcNSName)
		if err != nil {
			// As errors are ignored and do not update DataReady using the same, even if a false positive set workload
			// as active unconditionally
			v.volSyncHandler.SetWorkloadStatus("active")

			v.log.Info("Failed to determine if pvc is in use", "error", err, "pvc", pvcNSName)

			return true // requeue
		}

		if inUse {
			v.volSyncHandler.SetWorkloadStatus("active")

			v.log.Info("One or more pvcs are in use as secondary, waiting for workload to be inactive",
				"pvc", pvcNSName)

			return true // requeue
		}
	}

	return false // no requeue
}

func (v *VRGInstance) reconcileRDSpecForDeletionOrReplication() bool {
	err := v.volSyncHandler.CleanupRDNotInSpecList(v.instance.Spec.VolSync.RDSpec, v.instance.Spec.ReplicationState)
	if err != nil {
		v.log.Error(err, "Failed to cleanup the RDSpecs when this VRG instance was secondary")

		return true // requeue
	}

	rdSpecsUsingCG, requeue, err := v.reconcileCGMembership()
	if err != nil {
		v.log.Error(err, "Failed to reconcile CG for deletion or replication")

		return requeue
	}

	requeue, err = v.reconcileNonCG(rdSpecsUsingCG)
	if err != nil {
		v.log.Error(err, "Failed to reconcile Non CG for deletion or replication")

		requeue = true
	}

	if !requeue {
		v.log.Info("Successfully reconciled VolSync as Secondary")
	}

	return requeue
}

func (v *VRGInstance) GetVRGMoverConfig(name, namespace string) *ramendrv1alpha1.MoverConfig {
	if len(v.instance.Spec.VolSync.MoverConfig) > 0 {
		for _, moverConfig := range v.instance.Spec.VolSync.MoverConfig {
			if moverConfig.PVCName == name &&
				moverConfig.PVCNameSpace == namespace {
				return &moverConfig
			}
		}
	}

	return nil
}

func (v *VRGInstance) reconcileCGMembership() (map[string]struct{}, bool, error) {
	groups := map[string][]ramendrv1alpha1.VolSyncReplicationDestinationSpec{}

	rdSpecsUsingCG := make(map[string]struct{})

	for index := range v.instance.Spec.VolSync.RDSpec {
		rdSpec := v.instance.Spec.VolSync.RDSpec[index]

		if util.IsCGEnabledForVolSync(v.ctx, v.reconciler.APIReader) {
			grouping, err := v.peerClassGroupsVolSync(rdSpec.ProtectedPVC.StorageClassName)
			if err != nil {
				v.log.Error(err, "Failed to determine VolSync consistency-group membership",
					"PVC", rdSpec.ProtectedPVC.Name, "namespace", rdSpec.ProtectedPVC.Namespace)

				return rdSpecsUsingCG, true, err
			}

			if !grouping {
				continue
			}

			// Get the CG label value for this cluster.
			cgLabelVal, err := v.getCGLabelValue(rdSpec.ProtectedPVC.StorageClassName,
				rdSpec.ProtectedPVC.Name, rdSpec.ProtectedPVC.Namespace)
			if err != nil {
				v.log.Error(err, "Failed to get cgLabelVal")

				return rdSpecsUsingCG, true, err
			}

			v.log.Info("Adding RDSpec to the local consistency group",
				"PVC", rdSpec.ProtectedPVC.Name, "Label", cgLabelVal)

			key := fmt.Sprintf("%s-%s", rdSpec.ProtectedPVC.Namespace, rdSpec.ProtectedPVC.Name)
			rdSpecsUsingCG[key] = struct{}{}

			rdSpec.MoverConfig = util.GetRSMoverConfig(rdSpec.ProtectedPVC.Name, rdSpec.ProtectedPVC.Namespace,
				v.instance.Spec.VolSync.MoverConfig)

			groups[cgLabelVal] = append(groups[cgLabelVal], rdSpec)
		}
	}

	requeue, err := v.createOrUpdateReplicationDestinations(groups)

	return rdSpecsUsingCG, requeue, err
}

func (v *VRGInstance) reconcileNonCG(rdSpecsUsingCG map[string]struct{}) (bool, error) {
	requeue := false

	for _, rdSpec := range v.instance.Spec.VolSync.RDSpec {
		v.log.Info("Reconcile RD as Secondary", "RDSpec", rdSpec.ProtectedPVC.Name)

		key := fmt.Sprintf("%s-%s", rdSpec.ProtectedPVC.Namespace, rdSpec.ProtectedPVC.Name)

		_, ok := rdSpecsUsingCG[key]
		if ok {
			v.log.Info("Skip Reconcile RD as Secondary as it's in a consistency group", "RDSpec", rdSpec.ProtectedPVC.Name)

			continue
		}

		moverConfig := v.GetVRGMoverConfig(rdSpec.ProtectedPVC.Name, rdSpec.ProtectedPVC.Namespace)

		rd, rdInfoForStatus, err := v.volSyncHandler.ReconcileRD(rdSpec, moverConfig)
		if err != nil {
			v.log.Error(err, "Failed to reconcile VolSync Replication Destination")

			return true, err
		}

		if rd == nil {
			v.log.Info(fmt.Sprintf("ReconcileRD - ReplicationDestination for %s is not ready. We'll retry...",
				rdSpec.ProtectedPVC.Name))

			requeue = true
		}

		if rdInfoForStatus != nil {
			v.log.Info("Computed RDInfo for VRG (secondary role)", "RDInfo", rdInfoForStatus)

			v.instance.Status.RDInfo = v.volSyncHandler.AppendOrUpdateRdInfo(v.instance.Status.RDInfo, *rdInfoForStatus)
		}
	}

	if !v.volSyncHandler.IsSubmarinerEnabled() {
		if err := v.reconciler.Status().Update(v.ctx, v.instance); err != nil {
			v.log.Error(err, "Failed to persist updated VRG.Status.RDInfo Non CG")

			return true, err
		}
	}

	return requeue, nil
}

func (v *VRGInstance) createOrUpdateReplicationDestinations(
	groups map[string][]ramendrv1alpha1.VolSyncReplicationDestinationSpec,
) (bool, error) {
	requeue := false

	for groupKey, groupVal := range groups {
		cephfsCGHandler := cephfscg.NewVSCGHandler(
			v.ctx, v.reconciler.Client, v.instance,
			&metav1.LabelSelector{MatchLabels: map[string]string{util.ConsistencyGroupLabel: groupKey}},
			v.volSyncHandler, groupKey, v.log,
		)

		v.log.Info("Create ReplicationGroupDestination with RDSpecs", "RDSpecs", v.getRDSpecGroupName(groups[groupKey]))

		namespace := v.commonProtectedPVCNamespace(groupVal)
		if namespace == "" {
			v.log.Error(fmt.Errorf("RDSpecs in the group %s have different namespaces", groupKey),
				"Failed to create ReplicationGroupDestination")

			return true, fmt.Errorf("RDSpecs in the group %s have different namespaces", groupKey)
		}

		replicationGroupDestination, err := cephfsCGHandler.CreateOrUpdateReplicationGroupDestination(
			v.instance.Name, namespace, groups[groupKey],
		)
		if err != nil {
			v.log.Error(err, "Failed to create ReplicationGroupDestination")

			return true, err
		}

		ready, err := util.IsReplicationGroupDestinationReady(v.ctx, v.reconciler.Client, replicationGroupDestination)
		if err != nil {
			v.log.Error(err, "Failed to check if ReplicationGroupDestination if ready")

			return true, err
		}

		if !ready {
			v.log.Info(fmt.Sprintf("ReplicationGroupDestination for %s is not ready. We'll retry...",
				replicationGroupDestination.Name))

			requeue = true
		}

		if !util.IsSubmarinerEnabled(v.instance.GetAnnotations()) {
			err := v.updateRDInfoFromReplicationDestinations(groupVal)
			if err != nil {
				return true, err
			}
		}
	}

	return requeue, nil
}

func (v *VRGInstance) updateRDInfoFromReplicationDestinations(
	groupVal []ramendrv1alpha1.VolSyncReplicationDestinationSpec,
) error {
	v.log.Info("Submariner disabled: Updating VRG.Status.RDInfo using TLS")

	for _, spec := range groupVal {
		pvcName := spec.ProtectedPVC.Name
		namespace := spec.ProtectedPVC.Namespace

		rd := &volsyncv1alpha1.ReplicationDestination{}

		err := v.reconciler.Client.Get(v.ctx,
			types.NamespacedName{Name: pvcName, Namespace: namespace}, rd)
		if err != nil {
			v.log.Error(err, "Failed to get ReplicationDestination", "PVC", pvcName)

			return err
		}

		if rd.Status == nil || rd.Status.RsyncTLS == nil || rd.Status.RsyncTLS.Address == nil {
			v.log.Info("ReplicationDestination is not ready or missing RsyncTLS address", "PVC", pvcName)

			return fmt.Errorf("ReplicationDestination is not ready or missing RsyncTLS address PVC %s", pvcName)
		}

		newRDInfo := ramendrv1alpha1.VolSyncReplicationDestinationInfo{
			ProtectedPVC: ramendrv1alpha1.ProtectedPVC{
				Name:      pvcName,
				Namespace: namespace,
			},
			RsyncTLS: &ramendrv1alpha1.RsyncTLSConfig{
				Address: *rd.Status.RsyncTLS.Address,
			},
		}

		v.instance.Status.RDInfo = v.volSyncHandler.AppendOrUpdateRdInfo(v.instance.Status.RDInfo, newRDInfo)
	}

	if err := v.reconciler.Status().Update(v.ctx, v.instance); err != nil {
		v.log.Error(err, "Failed to persist updated VRG.Status.RDInfo CG")

		return err
	}

	return nil
}

// commonProtectedPVCNamespace returns the shared namespace of a group of VolSyncReplicationDestinationSpec.
// If all items in the group have the same ProtectedPVC namespace, it returns that namespace; otherwise,
// it returns an empty string.
func (v *VRGInstance) commonProtectedPVCNamespace(destinationSpecs []ramendrv1alpha1.VolSyncReplicationDestinationSpec,
) string {
	if len(destinationSpecs) == 0 {
		return ""
	}

	namespace := destinationSpecs[0].ProtectedPVC.Namespace
	for _, spec := range destinationSpecs {
		if spec.ProtectedPVC.Namespace != namespace {
			return ""
		}
	}

	return namespace
}

func (v *VRGInstance) getRDSpecGroupName(rdSpecs []ramendrv1alpha1.VolSyncReplicationDestinationSpec) string {
	names := make([]string, 0, len(rdSpecs))

	for _, rdSpec := range rdSpecs {
		names = append(names, rdSpec.ProtectedPVC.Name)
	}

	return strings.Join(names, ",")
}

func (v *VRGInstance) aggregateVolSyncDataReadyCondition() *metav1.Condition {
	dataReadyCondition := &metav1.Condition{
		Status:             metav1.ConditionTrue,
		Type:               VRGConditionTypeDataReady,
		Reason:             VRGConditionReasonReady,
		ObservedGeneration: v.instance.Generation,
		Message:            "All VolSync PVCs are ready",
	}

	if len(v.volSyncPVCs) == 0 {
		dataReadyCondition.Reason = VRGConditionReasonUnused
		dataReadyCondition.Message = "No PVCs are protected using Volsync scheme"

		return dataReadyCondition
	}

	if v.instance.Spec.ReplicationState == ramendrv1alpha1.Secondary {
		if v.volSyncHandler.GetWorkloadStatus() == "active" {
			dataReadyCondition.Status = metav1.ConditionFalse
			dataReadyCondition.Reason = VRGConditionReasonProgressing
			dataReadyCondition.Message = "Some of the VolSync PVCs are active"

			return dataReadyCondition
		}

		dataReadyCondition.Reason = VRGConditionReasonUnused
		dataReadyCondition.Message = "Volsync based PVC protection does not report DataReady condition as Secondary"

		return dataReadyCondition
	}

	// On Failover/Relocation, we depend on PVs to be restored. For initial deployment,
	// we depend on ReplicationSourceSetup to determine Data readiness.
	ready := v.isVolSyncProtectedPVCConditionReady(VRGConditionTypeVolSyncPVsRestored) ||
		v.isVolSyncProtectedPVCConditionReady(VRGConditionTypeVolSyncRepSourceSetup)

	if !ready {
		dataReadyCondition.Status = metav1.ConditionFalse
		dataReadyCondition.Message = "Not all VolSync PVCs are ready"
		dataReadyCondition.Reason = VRGConditionReasonProgressing

		return dataReadyCondition
	}

	return dataReadyCondition
}

func (v *VRGInstance) aggregateVolSyncDataProtectedConditions() (*metav1.Condition, *metav1.Condition) {
	// For VolSync, clusterDataProtectedCondition is the same as dataProtectedCondition - so copy it
	dataProtectedCondition := v.buildDataProtectedCondition()

	if dataProtectedCondition == nil {
		return nil, nil
	}

	clusterDataProtectedCondition := dataProtectedCondition.DeepCopy()
	clusterDataProtectedCondition.Type = VRGConditionTypeClusterDataProtected

	return dataProtectedCondition, clusterDataProtectedCondition
}

//nolint:gocognit,funlen,cyclop,gocyclo
func (v *VRGInstance) buildDataProtectedCondition() *metav1.Condition {
	if len(v.volSyncPVCs) == 0 && len(v.instance.Spec.VolSync.RDSpec) == 0 {
		return newVRGAsDataProtectedUnusedCondition(v.instance.Generation,
			"No PVCs are protected using Volsync scheme")
	}

	if v.instance.Spec.ReplicationState == ramendrv1alpha1.Secondary {
		// The primary will contain the DataProtected condition.
		return newVRGAsDataProtectedUnusedCondition(v.instance.Generation,
			"Volsync based PVC protection does not report DataProtected/ClusterDataProtected conditions as Secondary")
	}

	ready := true

	protectedByVolSyncCount := 0

	//nolint:nestif
	for _, protectedPVC := range v.instance.Status.ProtectedPVCs {
		if protectedPVC.ProtectedByVolSync {
			protectedByVolSyncCount++

			condition := util.FindCondition(protectedPVC.Conditions, VRGConditionTypeVolSyncRepSourceSetup)
			if condition == nil || condition.Status != metav1.ConditionTrue {
				ready = false

				v.log.Info(fmt.Sprintf("VolSync RS hasn't been setup yet for PVC %s", protectedPVC.Name))

				break
			}

			// IFF however, we are running the final sync, then we have to wait
			condition = util.FindCondition(protectedPVC.Conditions, VRGConditionTypeVolSyncFinalSyncInProgress)
			if condition != nil && condition.Status != metav1.ConditionTrue {
				ready = false

				v.log.Info(fmt.Sprintf("VolSync RS is in progress for PVC %s", protectedPVC.Name))

				break
			}

			// Check now if we have synced up at least once for this PVC
			rsDataProtected, err := v.volSyncHandler.IsRSDataProtected(protectedPVC.Name, protectedPVC.Namespace)
			if err != nil || !rsDataProtected {
				ready = false

				v.log.Info(fmt.Sprintf("First sync has not yet completed for VolSync RS %s -- Err %v",
					protectedPVC.Name, err))

				break
			}
		}
	}

	actualVolSyncPVCs := 0

	for _, pvc := range v.volSyncPVCs {
		if util.ResourceIsDeleted(&pvc) {
			// If the PVC is deleted, we need to skip counting it.
			continue
		}

		actualVolSyncPVCs++
	}

	if ready && actualVolSyncPVCs > protectedByVolSyncCount {
		ready = false

		v.log.Info(fmt.Sprintf("VolSync PVCs count does not match with the ready PVCs %d/%d",
			actualVolSyncPVCs, protectedByVolSyncCount))
	}

	dataProtectedCondition := &metav1.Condition{
		Type:               VRGConditionTypeDataProtected,
		ObservedGeneration: v.instance.Generation,
	}

	if !ready {
		dataProtectedCondition.Status = metav1.ConditionFalse
		dataProtectedCondition.Reason = VRGConditionReasonProgressing
		dataProtectedCondition.Message = "Not all VolSync PVCs are protected"
	} else {
		dataProtectedCondition.Status = metav1.ConditionTrue
		dataProtectedCondition.Reason = VRGConditionReasonDataProtected
		dataProtectedCondition.Message = "All VolSync PVCs are protected"
	}

	return dataProtectedCondition
}

func (v VRGInstance) isVolSyncProtectedPVCConditionReady(conType string) bool {
	ready := len(v.instance.Status.ProtectedPVCs) != 0

	for _, protectedPVC := range v.instance.Status.ProtectedPVCs {
		if protectedPVC.ProtectedByVolSync {
			condition := util.FindCondition(protectedPVC.Conditions, conType)
			if condition == nil || condition.Status != metav1.ConditionTrue {
				ready = false

				v.log.Info(fmt.Sprintf("VolSync %s is not complete yet for PVC %s", conType, protectedPVC.Name))

				break
			}
		}
	}

	return ready
}

func (v *VRGInstance) isPVCDeletedForUnprotection(pvc *corev1.PersistentVolumeClaim) bool {
	pvcDeleted := util.ResourceIsDeleted(pvc)
	if !pvcDeleted {
		return false
	}

	if v.instance.Spec.ReplicationState != ramendrv1alpha1.Primary ||
		v.instance.Spec.PrepareForFinalSync ||
		v.instance.Spec.RunFinalSync {
		v.log.Info(
			"PVC deletion handling skipped",
			"replicationstate",
			v.instance.Spec.ReplicationState,
			"finalsync",
			v.instance.Spec.PrepareForFinalSync || v.instance.Spec.RunFinalSync,
		)

		return false
	}

	return true
}

func (v *VRGInstance) pvcsUnprotectVolSync(pvcs []corev1.PersistentVolumeClaim) {
	for idx := range pvcs {
		v.pvcUnprotectVolSync(pvcs[idx], v.log)
	}
}

func (v *VRGInstance) pvcUnprotectVolSyncIfDeleted(
	pvc corev1.PersistentVolumeClaim, log logr.Logger,
) (pvcDeleted bool) {
	if !v.isPVCDeletedForUnprotection(&pvc) {
		log.Info("PVC is not valid for unprotection", "PVC", pvc.Name)

		return false
	}

	log.Info("PVC unprotect VolSync", "deletion time", util.TimeString(pvc.GetDeletionTimestamp()))
	v.pvcUnprotectVolSync(pvc, log)

	return true
}

func (v *VRGInstance) pvcUnprotectVolSync(pvc corev1.PersistentVolumeClaim, log logr.Logger) {
	if !v.ramenConfig.VolumeUnprotectionEnabled {
		log.Info("Volume unprotection disabled")

		return
	}

	cg, ok := pvc.Labels[util.ConsistencyGroupLabel]
	if ok && util.IsCGEnabledForVolSync(v.ctx, v.reconciler.APIReader) {
		log.Info("PVC has CG label. Deleting RGD in order to rebuild a new list", "Labels", pvc.Labels)

		if err := markRGSResourceForDeletion(v.ctx, v.reconciler.Client, cg, pvc.Namespace); err != nil {
			log.Error(err, "Failed to mark RGS for deletion", "CG", cg)
			v.requeue()

			return
		}
	}

	if err := v.volSyncHandler.UndoPVRetentionForPVC(pvc); err != nil {
		log.Error(err, "Failed to undo PV retention for deselected PVC", "PVC", pvc.Name)
		v.requeue()

		return
	}

	log.Info("Unprotecting VolSync PVC", "PVC", pvc.Name)

	if err := v.volSyncHandler.UnprotectVolSyncPVC(&pvc); err != nil {
		log.Error(err, "Failed to unprotect VolSync PVC", "PVC", pvc.Name)
		v.requeue()

		return
	}
	// Remove the PVC from VRG status
	v.pvcStatusDeleteIfPresent(pvc.Namespace, pvc.Name, log)
}

func (v *VRGInstance) undoPVRetentionForVolSyncPVCs() error {
	for idx := range v.volSyncPVCs {
		pvc := &v.volSyncPVCs[idx]

		if err := v.volSyncHandler.UndoPVRetentionForPVC(*pvc); err != nil {
			return err
		}
	}

	return nil
}

// cleanupResources this function deleted all RS, RD, RGS, RGD and VolumeSnapshots from its owner
func (v *VRGInstance) cleanupResources() error {
	for idx := range v.volSyncPVCs {
		pvc := &v.volSyncPVCs[idx]

		if err := v.doCleanupResources(pvc.Name, pvc.Namespace); err != nil {
			return err
		}

		err := util.NewResourceUpdater(pvc).
			RemoveFinalizer(volsync.PVCFinalizerProtected).
			Update(v.ctx, v.reconciler.Client)
		if err != nil {
			v.log.Info("Failed to update PVC", "pvcName", pvc.GetName(), "error", err)

			return err
		}
	}

	for idx := range v.instance.Spec.VolSync.RDSpec {
		protectedPVC := v.instance.Spec.VolSync.RDSpec[idx].ProtectedPVC

		if err := v.doCleanupResources(protectedPVC.Name, protectedPVC.Namespace); err != nil {
			return err
		}

		if err := v.cleanupSecondaryDestinationPVC(protectedPVC.Name, protectedPVC.Namespace); err != nil {
			return err
		}
	}

	return nil
}

// cleanupSecondaryDestinationPVC waits for owned RGDs to be gone, then undoes PV
// retention and deletes the destination PVC. No-op when the VRG is not Secondary.
func (v *VRGInstance) cleanupSecondaryDestinationPVC(name, namespace string) error {
	if v.instance.Spec.ReplicationState != ramendrv1alpha1.Secondary {
		return nil
	}

	// Wait until owned RGDs are gone so an in-flight RGD reconcile cannot
	// re-retain the PV after undo below. Requeue via error if any remain.
	if err := v.ensureOwnedRGDsDeleted(); err != nil {
		return err
	}

	return v.deleteDestinationPVC(name, namespace)
}

// ensureOwnedRGDsDeleted returns an error (to requeue) while any ReplicationGroupDestination
// owned by this VRG still exists in the API server.
func (v *VRGInstance) ensureOwnedRGDsDeleted() error {
	rgdList := &ramendrv1alpha1.ReplicationGroupDestinationList{}
	matchLabels := map[string]string{
		util.VRGOwnerNameLabel:      v.instance.Name,
		util.VRGOwnerNamespaceLabel: v.instance.Namespace,
	}

	err := v.reconciler.APIReader.List(v.ctx, rgdList, client.MatchingLabels(matchLabels))
	if err != nil {
		return fmt.Errorf("failed to list ReplicationGroupDestinations owned by VRG %s/%s: %w",
			v.instance.Namespace, v.instance.Name, err)
	}

	if len(rgdList.Items) == 0 {
		return nil
	}

	v.log.Info("Found ReplicationGroupDestination resource(s) pending delete",
		"count", len(rgdList.Items), "vrgName", v.instance.Name, "vrgNamespace", v.instance.Namespace)

	return fmt.Errorf("waiting for deletion of %d ReplicationGroupDestination resource(s) owned by VRG (%s/%s)",
		len(rgdList.Items), v.instance.Namespace, v.instance.Name)
}

func (v *VRGInstance) deleteDestinationPVC(name, namespace string) error {
	pvc := &corev1.PersistentVolumeClaim{}

	err := v.reconciler.Get(v.ctx, types.NamespacedName{Name: name, Namespace: namespace}, pvc)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}

		return fmt.Errorf("failed to get destination PVC %s/%s: %w", namespace, name, err)
	}

	if err := v.volSyncHandler.UndoPVRetentionForPVC(*pvc); err != nil {
		return fmt.Errorf("failed to undo PV retention for destination PVC %s/%s: %w", namespace, name, err)
	}

	err = util.NewResourceUpdater(pvc).
		RemoveFinalizer(volsync.PVCFinalizerProtected).
		Update(v.ctx, v.reconciler.Client)
	if err != nil {
		return fmt.Errorf("failed to remove finalizer from destination PVC %s/%s: %w", namespace, name, err)
	}

	v.log.Info("Deleting destination PVC", "pvcName", name, "namespace", namespace)

	return v.reconciler.Delete(v.ctx, pvc)
}

func (v *VRGInstance) doCleanupResources(name, namespace string) error {
	if err := v.volSyncHandler.DeleteRS(name, namespace); err != nil {
		return err
	}

	if err := v.volSyncHandler.DeleteRD(name, namespace); err != nil {
		return err
	}

	if err := v.volSyncHandler.DeleteSnapshots(namespace); err != nil {
		return err
	}

	if err := cephfscg.DeleteRGS(v.ctx, v.reconciler.Client, v.instance.Name, v.instance.Namespace, v.log); err != nil {
		return err
	}

	if err := cephfscg.DeleteRGD(v.ctx, v.reconciler.Client, v.instance.Name, v.instance.Namespace, v.log); err != nil {
		return err
	}

	return nil
}

func (v *VRGInstance) isSecondaryWithVolSyncProtectedPVCs() bool {
	return v.IsSecondaryVRG() && len(v.volSyncPVCs) > 0
}

func (v *VRGInstance) validateSecondaryPVCConflictForVolsync() bool {
	if !v.isSecondaryWithVolSyncProtectedPVCs() {
		return false
	}

	// Validate that only replication destination PVCs match the label selector.
	for _, pvc := range v.volSyncPVCs {
		matchFound := false

		for _, rdSpec := range v.instance.Spec.VolSync.RDSpec {
			if pvc.GetName() == rdSpec.ProtectedPVC.Name &&
				pvc.GetNamespace() == rdSpec.ProtectedPVC.Namespace {
				matchFound = true

				break // Found a match, no need to check further for this PVC
			}
		}

		if !matchFound {
			return true // No match found for this PVC, conflict detected!
		}
	}

	return false // No conflicts found
}

func (v *VRGInstance) aggregateVolSyncClusterDataConflictCondition() *metav1.Condition {
	noClusterDataConflictCondition := &metav1.Condition{
		Status:             metav1.ConditionTrue,
		Type:               VRGConditionTypeNoClusterDataConflict,
		Reason:             VRGConditionReasonNoConflictDetected,
		ObservedGeneration: v.instance.Generation,
		Message:            "No PVC conflict detected for VolumeSync scheme",
	}

	if v.validateSecondaryPVCConflictForVolsync() {
		return updateVRGNoClusterDataConflictCondition(v.instance.Generation,
			metav1.ConditionFalse, VRGConditionReasonClusterDataConflictSecondary,
			"A PVC that is not a replication destination should not match the label selector.",
		)
	}

	return noClusterDataConflictCondition
}

func (v *VRGInstance) getCGLablelFromPVC(pvc *corev1.PersistentVolumeClaim, finalSync bool) (string, bool) {
	cgLabelVal, ok := pvc.Labels[util.ConsistencyGroupLabel]
	if ok && cgLabelVal != "" {
		return cgLabelVal, true
	}
	// In CG workloads, once we enter final sync, the CG label is intentionally removed
	// from the src PVC. At this stage, the label should be found as an annotation
	// is the annotation saved earlier. Therefore, we look up the label in the PVC’s
	// annotations and use it from there. If the annotation is missing, we cannot safely
	// proceed with the final sync.
	if finalSync {
		v.log.Info("The CG label is not found in the PVC's labels. Looking up in annotations", "PVC", pvc.Name)

		if pvc.GetAnnotations() != nil {
			cgLabelVal, ok = pvc.GetAnnotations()[util.ConsistencyGroupLabel]
			if ok && cgLabelVal != "" {
				v.log.Info("The CG label is found in the PVC's annotations", "Label", cgLabelVal)

				return cgLabelVal, true
			}
		}
	}

	v.log.Info("The CG label is not found", "PVC", pvc.Name)

	return "", false
}

func markRGSResourceForDeletion(
	ctx context.Context,
	client client.Client,
	name, namespace string,
) error {
	// Example: Add an annotation to mark the resource for deletion.
	// Replace this logic with the actual deletion marking as needed.
	rgs := &ramendrv1alpha1.ReplicationGroupSource{}

	err := client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, rgs)
	if err != nil {
		if !k8serrors.IsNotFound(err) {
			return err
		}

		return nil
	}

	if rgs.Annotations == nil {
		rgs.Annotations = map[string]string{}
	}

	rgs.Annotations[util.MarkForDeletion] = "true"

	return client.Update(ctx, rgs)
}

func cleanupRGSMarkedForDeletion(
	ctx context.Context,
	client client.Client,
	name, namespace string,
	log logr.Logger,
) (bool, error) {
	rgs := &ramendrv1alpha1.ReplicationGroupSource{}

	err := client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, rgs)
	if err != nil {
		if !k8serrors.IsNotFound(err) {
			return false, err
		}

		return false, nil
	}

	if rgs.Annotations[util.MarkForDeletion] == "true" {
		// If CG is enabled, we need to delete the ReplicationGroupSource (RGS)
		// so that we can rebuild the list of PVCs in the CG.
		// This is needed to ensure that it does not cost much for the RGS to be rebuilt.
		log.Info("Deleting RGS marked for deletion", "name", name)

		if err := util.DeleteReplicationGroupSource(ctx, client, name, namespace); err != nil {
			log.Error(err, "Failed to delete ReplicationGroupSource before creating ReplicationGroupDestination")

			return false, err
		}
	} else {
		return false, nil
	}

	return true, nil
}
