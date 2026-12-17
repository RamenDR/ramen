// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go/aws/awserr"
	volrep "github.com/csi-addons/kubernetes-csi-addons/api/replication.storage/v1alpha1"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ramendrv1alpha1 "github.com/ramendr/ramen/api/v1alpha1"
	rmnutil "github.com/ramendr/ramen/internal/controller/util"
)

const (
	groupReplicationSecretName      = "replication.storage.openshift.io/group-replication-secret-name"
	groupReplicationSecretNamespace = "replication.storage.openshift.io/group-replication-secret-namespace"

	// destinationVolumeGroupHandleAnnotation annotates a VGRC with the destination-side
	// volume group ID before S3 upload. On restore, Spec.VolumeGroupReplicationHandle is
	// replaced with this value (analogous to destinationVolumeHandleAnnotation on PVs).
	destinationVolumeGroupHandleAnnotation = "ramendr.openshift.io/destination-volume-group-handle"

	// clusterIDKey is the CSI parameter / volume-group attribute identifying the storage cluster.
	clusterIDKey = "clusterID"
)

//nolint:gocognit,cyclop,funlen
func (v *VRGInstance) reconcileVolGroupRepsAsPrimary(groupPVCs map[types.NamespacedName][]*corev1.PersistentVolumeClaim,
) {
	isGlobal := v.hasGlobalVGRLabel()

	if isGlobal && !v.isGlobalStateInConsensus() {
		v.requeue()

		return
	}

	for vgrNamespacedName, pvcs := range groupPVCs {
		log := v.log.WithValues("vgr", vgrNamespacedName.String())

		requeueResult, _, err := v.processVGRAsPrimary(vgrNamespacedName, pvcs, log)
		if requeueResult {
			v.requeue()
		}

		if err != nil {
			log.Info("Failure in getting or creating VolumeGroupReplication resource",
				"errorValue", err)

			continue
		}

		for idx := range pvcs {
			pvc := pvcs[idx]

			// Annotate the PV with the destination volume handle if available from VR status.
			// This allows the secondary cluster to restore the PV with the correct volume handle
			// when source and destination volume IDs differ.
			if err := v.annotateWithDestinationVolumeHandleForVolGroupRep(vgrNamespacedName, pvc); err != nil {
				log.Error(err, fmt.Sprintf("failed to annotate PV of PVC %s with destination volume handle",
					pvc.Name))

				v.requeue()

				continue
			}

			if err := v.uploadPVandPVCtoS3Stores(pvc, log); err != nil {
				log.Error(err, "Requeuing due to failure to upload PV/PVC object to S3 store(s)")

				v.requeue()

				continue
			}
		}

		// Annotate the VGRC with the destination volume group handle when available,
		// so restore on the peer cluster can rewrite Spec.VolumeGroupReplicationHandle.
		if err := v.annotateWithDestinationVolumeGroupHandle(vgrNamespacedName); err != nil {
			log.Error(err, "failed to annotate VGRC with destination volume group handle")

			v.requeue()

			continue
		}

		// Global VGRs are not backed up to S3 they are created fresh on the target cluster.
		if !isGlobal {
			if err := v.uploadVGRandVGRCtoS3Stores(vgrNamespacedName, log); err != nil {
				log.Error(err, "Requeuing due to failure to upload VGR object to S3 store(s)")

				v.requeue()

				continue
			}
		}
	}
}

//nolint:gocognit,cyclop,funlen
func (v *VRGInstance) reconcileVolGroupRepsAsSecondary(requeue *bool,
	groupPVCs map[types.NamespacedName][]*corev1.PersistentVolumeClaim,
) {
	if v.hasGlobalVGRLabel() {
		// On steady-state secondary, no PVCs match the VRG selector.
		// Signal readiness so siblings don't wait on this VRG.
		if len(groupPVCs) == 0 {
			v.setGlobalSecondaryCondition(metav1.ConditionTrue,
				VRGConditionReasonPVCsNotInUse, "PVCs are not in use")

			return
		}

		if !v.isGlobalStateInConsensus() {
			*requeue = true

			return
		}
	}

	for vgrNamespacedName, pvcs := range groupPVCs {
		log := v.log.WithValues("vgr", vgrNamespacedName.String())

		vrMissing, requeueResult := v.reconcileMissingVGR(vgrNamespacedName, pvcs, log)
		if vrMissing || requeueResult {
			*requeue = true

			continue
		}

		requeueResult, ready, skip := v.reconcileVGRAsSecondary(vgrNamespacedName, pvcs, log)
		if requeueResult {
			*requeue = true

			continue
		}

		if skip || !ready {
			continue
		}

		if v.undoPVCFinalizersAndPVRetentionForVGR(vgrNamespacedName, pvcs, log) {
			*requeue = true
		}
	}
}

func (v *VRGInstance) reconcileVGRAsSecondary(vrNamespacedName types.NamespacedName,
	pvcs []*corev1.PersistentVolumeClaim, log logr.Logger,
) (bool, bool, bool) {
	const (
		requeue bool = true
		skip    bool = true
	)

	isGlobal := v.hasGlobalVGRLabel()

	for idx := range pvcs {
		if !v.isPVCReadyForSecondary(pvcs[idx], log) {
			if isGlobal {
				v.setGlobalSecondaryCondition(metav1.ConditionFalse,
					VRGConditionReasonPVCsInUse, "PVCs are still in use")
			}

			return requeue, false, skip
		}
	}

	if isGlobal {
		v.setGlobalSecondaryCondition(metav1.ConditionTrue,
			VRGConditionReasonPVCsNotInUse, "PVCs are not in use")

		if !v.areSiblingVRGsReadyForGlobalSecondary(log) {
			return requeue, false, skip
		}
	}

	requeueResult, ready, err := v.processVGRAsSecondary(vrNamespacedName, pvcs, log)
	if err != nil {
		log.Info("Failure in getting or creating VolumeGroupReplication resource",
			"errorValue", err)
	}

	return requeueResult, ready, !skip
}

func (v *VRGInstance) addAnnotationForResource(resource client.Object, resourceType, annotationKey,
	annotationValue string, log logr.Logger,
) error {
	annotations := resource.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}

	// Check if the annotation is already set
	if currentValue, exists := annotations[annotationKey]; exists && currentValue == annotationValue {
		log.Info(fmt.Sprintf("%s annotation already set to the desired value", resourceType), "resource", resource.GetName())

		return nil
	}

	annotations[annotationKey] = annotationValue
	resource.SetAnnotations(annotations)

	if err := v.reconciler.Update(v.ctx, resource); err != nil {
		return fmt.Errorf("failed to update %s (%s/%s) annotation (%s) belonging to VolumeReplicationGroup (%s/%s), %w",
			resourceType, resource.GetNamespace(), resource.GetName(), annotationKey,
			v.instance.Namespace, v.instance.Name, err)
	}

	log.Info(fmt.Sprintf("%s (%s/%s) annotation (%s) successfully updated to %s",
		resourceType, resource.GetNamespace(), resource.GetName(), annotationKey, annotationValue))

	return nil
}

func (v *VRGInstance) isVGRandVGRCArchivedAlready(vgr *volrep.VolumeGroupReplication, log logr.Logger) bool {
	vgrc, err := v.getVGRCFromVGR(vgr)
	if err != nil {
		log.Error(err, "Failed to get VGRC to check if archived")

		return false
	}

	if vgr.Annotations[pvcVRAnnotationArchivedKey] != v.generateArchiveAnnotation(vgr.Generation) {
		return false
	}

	if vgrc.Annotations[pvcVRAnnotationArchivedKey] != v.generateArchiveAnnotation(vgrc.Generation) {
		return false
	}

	return true
}

// Upload VGRCs and VGRs to the list of S3 stores in the VRG spec
func (v *VRGInstance) uploadVGRandVGRCtoS3Stores(vrNamespacedName types.NamespacedName, log logr.Logger) error {
	if v.instance.Spec.DryRun {
		log.Info("Skipping upload of VGR and VGRC object to S3 store(s) as VRG is in dry-run mode")

		return nil
	}

	vgr := &volrep.VolumeGroupReplication{}

	// APIReader: avoid stale informer cache after destination-handle annotation Update.
	err := v.reconciler.APIReader.Get(v.ctx, vrNamespacedName, vgr)
	if err != nil {
		return fmt.Errorf("failed to get VGR (%w)", err)
	}

	if vgr.Spec.External {
		// do not upload
		return nil
	}

	if v.isVGRandVGRCArchivedAlready(vgr, log) {
		msg := fmt.Sprintf("VGR %s cluster data already protected", vgr.Name)
		v.log.Info(msg)

		return nil
	}

	// Error out if VRG has no S3 profiles
	numProfilesToUpload := len(v.instance.Spec.S3Profiles)
	if numProfilesToUpload == 0 {
		msg := "Error uploading VGR and VGRC cluster data because VRG spec has no S3 profiles"
		v.log.Info(msg)

		return fmt.Errorf("error uploading cluster data of VGR and VGRC %s because VRG spec has no S3 profiles",
			vgr.Name)
	}

	s3Profiles, err := v.UploadVGRandVGRCtoS3Stores(vgr, log)
	if err != nil {
		return fmt.Errorf("failed to upload VGR/VGRC with error (%w). Uploaded to %v S3 profile(s)", err, s3Profiles)
	}

	numProfilesUploaded := len(s3Profiles)

	if numProfilesUploaded != numProfilesToUpload {
		// Merely defensive as we don't expect to reach here
		msg := fmt.Sprintf("uploaded VGR/VGRC cluster data to only  %d of %d S3 profile(s): %v",
			numProfilesUploaded, numProfilesToUpload, s3Profiles)
		v.log.Info(msg)

		return errors.New(msg)
	}

	if err := v.addArchivedAnnotationForVGRandVGRC(vgr, log); err != nil {
		return err
	}

	msg := fmt.Sprintf("Done uploading VGR/VGRC cluster data to %d of %d S3 profile(s): %v",
		numProfilesUploaded, numProfilesToUpload, s3Profiles)
	v.log.Info(msg)

	return nil
}

func (v *VRGInstance) UploadVGRandVGRCtoS3Store(s3ProfileName string, vgr *volrep.VolumeGroupReplication,
	vgrc *volrep.VolumeGroupReplicationContent,
) error {
	if s3ProfileName == "" {
		return fmt.Errorf("missing S3 profiles, failed to protect cluster data for VGR %s", vgr.Name)
	}

	objectStore, err := v.getObjectStorer(s3ProfileName)
	if err != nil {
		return fmt.Errorf("error getting object store, failed to protect cluster data for VGR %s, %w", vgr.Name, err)
	}

	return v.UploadVGRAndVGRCtoS3(s3ProfileName, objectStore, vgr, vgrc)
}

func (v *VRGInstance) UploadVGRAndVGRCtoS3(s3ProfileName string, objectStore ObjectStorer,
	vgr *volrep.VolumeGroupReplication, vgrc *volrep.VolumeGroupReplicationContent,
) error {
	if err := UploadVGRC(objectStore, v.s3KeyPrefix(), vgrc.Name, *vgrc); err != nil {
		var aerr awserr.Error
		if errors.As(err, &aerr) {
			// Treat any aws error as a persistent error
			v.cacheObjectStorer(s3ProfileName, nil,
				fmt.Errorf("persistent error while uploading to s3 profile %s, will retry later", s3ProfileName))
		}

		err := fmt.Errorf("error uploading VGRC to s3Profile %s, failed to protect cluster data for VGRC %s, %w",
			s3ProfileName, vgrc.Name, err)

		return err
	}

	vgrNamespacedName := types.NamespacedName{Namespace: vgr.Namespace, Name: vgr.Name}
	vgrNamespacedNameString := vgrNamespacedName.String()

	if err := UploadVGR(objectStore, v.s3KeyPrefix(), vgrNamespacedNameString, *vgr); err != nil {
		err := fmt.Errorf("error uploading VGR to s3Profile %s, failed to protect cluster data for VGR %s, %w",
			s3ProfileName, vgrNamespacedNameString, err)

		return err
	}

	return nil
}

func (v *VRGInstance) UploadVGRandVGRCtoS3Stores(vgr *volrep.VolumeGroupReplication,
	log logr.Logger,
) ([]string, error) {
	// Fetch VGRC once and upload the same object to every profile so buckets cannot
	// diverge.
	vgrc, err := v.getVGRCFromVGR(vgr)
	if err != nil {
		return nil, fmt.Errorf("error getting VGRC for VGR, failed to protect cluster data for VGR %s, %w",
			vgr.Name, err)
	}

	succeededProfiles := []string{}
	// Upload the VGR and VGRC to all the S3 profiles in the VRG spec
	for _, s3ProfileName := range v.instance.Spec.S3Profiles {
		err := v.UploadVGRandVGRCtoS3Store(s3ProfileName, vgr, &vgrc)
		if err != nil {
			rmnutil.ReportIfNotPresent(v.reconciler.eventRecorder, v.instance, corev1.EventTypeWarning,
				rmnutil.EventReasonUploadFailed, err.Error())

			return succeededProfiles, err
		}

		succeededProfiles = append(succeededProfiles, s3ProfileName)
	}

	return succeededProfiles, nil
}

func (v *VRGInstance) getVGRCFromVGR(vgr *volrep.VolumeGroupReplication) (volrep.VolumeGroupReplicationContent, error) {
	vgrc := volrep.VolumeGroupReplicationContent{}

	vgrcName := vgr.Spec.VolumeGroupReplicationContentName
	vgrcObjectKey := client.ObjectKey{
		Name: vgrcName,
	}

	// Use APIReader, not the informer cache. Destination volume-group-handle annotation is
	// applied via Update immediately before S3 upload; a cached Get can return the
	// pre-Update VGRC and upload an object missing destination-volume-group-handle.
	if err := v.reconciler.APIReader.Get(v.ctx, vgrcObjectKey, &vgrc); err != nil {
		return vgrc, fmt.Errorf("failed to get VGRC %v from VGR %v, %w",
			vgrcObjectKey, client.ObjectKeyFromObject(vgr), err)
	}

	return vgrc, nil
}

// pvcUnprotectVolGroupRep removes protection for a PVC when VRG is Primary and is protected by VGR in a CG.
// The unprotection works as follows:
// - Sets the CG label value to an empty string, ensuring the PVC is deselected from the CG that it belongs to
// - Ensures the PVC is no longer reported as part of the VGR status as protected
// - Deletes the VGR if it was protecting only this PVC
// - Removes PV/PVC protection metadata
// As the order ensures that the last action for the PVC is to remove its CG label, the entire workflow is idempotent
// across multiple reconcile loops.
// Further, all errors/progress is reported into the PVC DataReady condition.
func (v *VRGInstance) pvcUnprotectVolGroupRep(pvc *corev1.PersistentVolumeClaim) {
	if reset, err := v.resetCGLabelValue(pvc); err != nil || !reset {
		if err != nil {
			v.updatePVCDataReadyCondition(pvc.Namespace, pvc.Name, VRGConditionReasonError,
				fmt.Sprintf("Retrying, on error (%s) processing PVC for deletion or deselection from protection", err))
		} else {
			v.updatePVCDataReadyCondition(pvc.Namespace, pvc.Name, VRGConditionReasonError,
				"PVC is deleted or deselected from protection, and is not protected as part of a consistency group")
		}

		v.requeue()

		return
	}

	vgr, err := v.getVGRUsingSCLabel(pvc)
	if err != nil && !k8serrors.IsNotFound(err) {
		v.updatePVCDataReadyCondition(pvc.Namespace, pvc.Name, VRGConditionReasonError,
			fmt.Sprintf("Retrying, on error (%s) processing PVC for deletion or deselection from protection", err))

		v.requeue()

		return
	}

	if err == nil {
		if !v.ensurePVCUnprotected(pvc, vgr) {
			v.updatePVCDataReadyCondition(pvc.Namespace, pvc.Name, VRGConditionReasonProgressing,
				"PVC is being processed for deletion or deselection from protection")

			v.requeue()

			return
		}

		if err := v.deleteVGRIfUnused(vgr); err != nil {
			v.updatePVCDataReadyCondition(pvc.Namespace, pvc.Name, VRGConditionReasonError,
				fmt.Sprintf("Retrying, on error (%s) processing PVC for deletion or deselection from protection", err),
			)

			v.requeue()

			return
		}
	}

	// VGR not found or ensured that PVC is not part of VRG status
	if err := v.preparePVCForVRDeletion(pvc, v.log); err != nil {
		v.updatePVCDataReadyCondition(pvc.Namespace, pvc.Name, VRGConditionReasonError,
			fmt.Sprintf("Retrying due to error (%s) processing PVC for deletion or deselection from protection", err),
		)

		v.requeue()

		return
	}
}

// resetCGLabelValue resets the CG label value to an empty string, and returns if reset was detected as a success
func (v *VRGInstance) resetCGLabelValue(pvc *corev1.PersistentVolumeClaim) (bool, error) {
	const reset = true

	cg, ok := v.isCGEnabled(pvc)
	if !ok {
		v.log.Info("PVC is not protected by a CG", "VR instance", v.instance.Name)

		return !reset, fmt.Errorf("PVC is not protected as part of a consistency group")
	}

	if cg == "" {
		return reset, nil
	}

	err := rmnutil.NewResourceUpdater(pvc).AddLabel(rmnutil.ConsistencyGroupLabel, "").Update(v.ctx, v.reconciler.Client)
	if err != nil {
		return !reset, fmt.Errorf("error (%s) updating PVC labels", err)
	}

	return !reset, nil
}

// getVGRUsingSCLabel fetches the VGR that is protecting the PVC using the SC and VGRC labels, it is useful when the CG
// label is present without a correlating value to construuct the VGR name
func (v *VRGInstance) getVGRUsingSCLabel(pvc *corev1.PersistentVolumeClaim) (*volrep.VolumeGroupReplication, error) {
	grID, err := v.getVGRClassReplicationID(pvc)
	if err != nil {
		// Error is masked here, as caller expects k8serrors regarding vgr resource
		return nil, fmt.Errorf("error determining replicationID")
	}

	vgrNamespacedName := v.vgrNamespacedName(grID, pvc.Namespace)

	vgr := &volrep.VolumeGroupReplication{}
	err = v.reconciler.Get(v.ctx, vgrNamespacedName, vgr)

	return vgr, err
}

// getVGRClassReplicationID is a utility function that fetches the replicationID for the PVC looking at the class labels
func (v *VRGInstance) getVGRClassReplicationID(pvc *corev1.PersistentVolumeClaim) (string, error) {
	storageClass, err := v.getStorageClass(pvc)
	if err != nil {
		return "", err
	}

	groupReplicationID, ok := storageClass.GetLabels()[GroupReplicationIDLabel]
	if !ok {
		v.log.Info(fmt.Sprintf("StorageClass %s is missing groupReplicationID for PVC %s/%s",
			storageClass.GetName(), pvc.GetNamespace(), pvc.GetName()))

		return "", fmt.Errorf("storageClass %s is missing groupReplicationID for PVC %s/%s",
			storageClass.GetName(), pvc.GetNamespace(), pvc.GetName())
	}

	return groupReplicationID, nil
}

// ensurePVCUnprotected returns true if the passed in PVC is not protected by the vgr
func (v *VRGInstance) ensurePVCUnprotected(
	pvc *corev1.PersistentVolumeClaim,
	vgr *volrep.VolumeGroupReplication,
) bool {
	const unprotected = true

	if rmnutil.ResourceIsDeleted(vgr) {
		return !unprotected
	}

	for i := range vgr.Status.PersistentVolumeClaimsRefList {
		if vgr.Status.PersistentVolumeClaimsRefList[i].Name == pvc.GetName() {
			return !unprotected
		}
	}

	return unprotected
}

// deleteVGRIfUnused garbage collects a VGR that is not protecting any PVCs
func (v *VRGInstance) deleteVGRIfUnused(vgr *volrep.VolumeGroupReplication) error {
	if len(vgr.Status.PersistentVolumeClaimsRefList) != 0 {
		return nil
	}

	vrNamespacedName := types.NamespacedName{Name: vgr.Name, Namespace: vgr.Namespace}
	if err := v.deleteVGR(vrNamespacedName, v.log); err != nil {
		return err
	}
	// TODO: Delete VGR from S3 store

	return nil
}

//nolint:gocognit
func (v *VRGInstance) pvcsUnprotectVolGroupRep(groupPVCs map[types.NamespacedName][]*corev1.PersistentVolumeClaim) {
	// Single PVC that is deselected/deleted will not come here, in a circutious way!
	// VRG deletion will invoke this routine
	for vgrNamespacedName, pvcs := range groupPVCs {
		log := v.log.WithValues("vgr", vgrNamespacedName.String())

		vgrMissing, requeueResult := v.reconcileMissingVGR(vgrNamespacedName, pvcs, log)
		if vgrMissing || requeueResult {
			if requeueResult {
				v.requeue()
			}

			continue
		}

		if v.reconcileVGRForDeletion(vgrNamespacedName, pvcs, log) {
			v.requeue()

			continue
		}

		log.Info("Successfully processed VolumeGroupReplication", "VR instance",
			v.instance.Name)
	}
}

func (v *VRGInstance) reconcileVGRForDeletion(vrNamespacedName types.NamespacedName,
	pvcs []*corev1.PersistentVolumeClaim, log logr.Logger,
) bool {
	const requeue = true

	if v.instance.Spec.ReplicationState == ramendrv1alpha1.Secondary {
		requeueResult, ready, skip := v.reconcileVGRAsSecondary(vrNamespacedName, pvcs, log)
		if requeueResult {
			log.Info("Requeuing due to failure in reconciling VolumeGroupReplication resource as secondary")

			return requeue
		}

		if skip || !ready {
			log.Info("Skipping further processing of VolumeGroupReplication resource as it is not ready",
				"skip", skip, "ready", ready)

			return !requeue
		}
	} else {
		requeueResult, ready, err := v.processVGRAsPrimary(vrNamespacedName, pvcs, log)

		switch {
		case err != nil:
			log.Info("Requeuing due to failure in getting or creating VolumeGroupReplication resource",
				"errorValue", err)

			fallthrough
		case requeueResult:
			return requeue
		case !ready:
			return requeue
		}
	}

	return v.undoPVCFinalizersAndPVRetentionForVGR(vrNamespacedName, pvcs, log)
}

func (v *VRGInstance) undoPVCFinalizersAndPVRetentionForVGR(vrNamespacedName types.NamespacedName,
	pvcs []*corev1.PersistentVolumeClaim, log logr.Logger,
) bool {
	const requeue = true

	// For global VGR, only clean PVC finalizers; skip VGR deletion.
	if v.hasGlobalVGRLabel() {
		for idx := range pvcs {
			if err := v.preparePVCForVRDeletion(pvcs[idx], log); err != nil {
				log.Info("Requeuing due to failure in preparing PersistentVolumeClaim for cleanup",
					"error", err)

				return requeue
			}
		}

		return !requeue
	}

	if err := v.deleteVGR(vrNamespacedName, log); err != nil {
		log.Info("Requeuing due to failure in finalizing VolumeGroupReplication resource",
			"errorValue", err)

		return requeue
	}

	for idx := range pvcs {
		pvc := pvcs[idx]

		if err := v.preparePVCForVRDeletion(pvc, log); err != nil {
			log.Info("Requeuing due to failure in preparing PersistentVolumeClaim for VolumeGroupReplication deletion",
				"errorValue", err)

			return requeue
		}
	}

	return !requeue
}

func (v *VRGInstance) reconcileMissingVGR(vrNamespacedName types.NamespacedName,
	pvcs []*corev1.PersistentVolumeClaim, log logr.Logger,
) (bool, bool) {
	const (
		requeue   = true
		vrMissing = true
	)

	// Sync without an offloaded StorageClass does not use a VolumeGroupReplication.
	if v.isNonOffloadedSync(len(pvcs) > 0 && v.pvcIsOffloaded(pvcs[0])) {
		return !vrMissing, !requeue
	}

	volRep := &volrep.VolumeGroupReplication{}

	err := v.reconciler.Get(v.ctx, vrNamespacedName, volRep)
	if err == nil {
		if rmnutil.ResourceIsDeleted(volRep) {
			log.Info("Requeuing due to processing a deleted VGR")

			return !vrMissing, requeue
		}

		return !vrMissing, !requeue
	}

	if !k8serrors.IsNotFound(err) {
		log.Info("Requeuing due to failure in getting VGR resource", "errorValue", err)

		return !vrMissing, requeue
	}

	log.Info("Unprotecting PVCs as VGR is missing")

	for idx := range pvcs {
		pvc := pvcs[idx]

		if err := v.preparePVCForVRDeletion(pvc, log); err != nil {
			log.Info("Requeuing due to failure in preparing PersistentVolumeClaim for deletion",
				"errorValue", err)

			return vrMissing, requeue
		}
	}

	return vrMissing, !requeue
}

func (v *VRGInstance) isCGEnabled(pvc *corev1.PersistentVolumeClaim) (string, bool) {
	cg, ok := pvc.GetLabels()[rmnutil.ConsistencyGroupLabel]

	return cg, ok && rmnutil.IsCGEnabledForVolRep(v.ctx, v.reconciler.APIReader)
}

// vgrNamespacedName returns the VGR namespaced name for a PVC's consistency group.
// For global VGRs, all PVCs share a single VGR in the operator namespace.
// For non-global, each VRG gets its own VGR in the PVC's namespace.
func (v *VRGInstance) vgrNamespacedName(cg, pvcNamespace string) types.NamespacedName {
	if v.hasGlobalVGRLabel() {
		return v.globalVGRNamespacedName()
	}

	return types.NamespacedName{
		Name:      rmnutil.CreateVGRName(cg, v.instance.Name),
		Namespace: pvcNamespace,
	}
}

func (v *VRGInstance) processVGRAsPrimary(vrNamespacedName types.NamespacedName,
	pvcs []*corev1.PersistentVolumeClaim, log logr.Logger,
) (bool, bool, error) {
	return v.createOrUpdateVGR(vrNamespacedName, pvcs, volrep.Primary, log)
}

func (v *VRGInstance) processVGRAsSecondary(vrNamespacedName types.NamespacedName,
	pvcs []*corev1.PersistentVolumeClaim, log logr.Logger,
) (bool, bool, error) {
	return v.createOrUpdateVGR(vrNamespacedName, pvcs, volrep.Secondary, log)
}

func (v *VRGInstance) labelPVCsWithVGROwner(pvcs []*corev1.PersistentVolumeClaim, vgrName string) error {
	for idx := range pvcs {
		pvc := pvcs[idx]

		err := rmnutil.NewResourceUpdater(pvc).
			AddLabel(vgrOwnerLabel, vgrName).
			Update(v.ctx, v.reconciler.Client)
		if err != nil {
			return fmt.Errorf("failed to update PVC labels: %w", err)
		}
	}

	return nil
}

//nolint:gocognit,funlen
func (v *VRGInstance) createOrUpdateVGR(vrNamespacedName types.NamespacedName,
	pvcs []*corev1.PersistentVolumeClaim, state volrep.ReplicationState, log logr.Logger,
) (bool, bool, error) {
	const requeue = true

	v.log.V(1).Info("create or update VGR", "state", state, "pvcs", len(pvcs))

	if err := v.labelPVCsWithVGROwner(pvcs, vrNamespacedName.Name); err != nil {
		return requeue, false, err
	}

	volRep := &volrep.VolumeGroupReplication{}

	err := v.reconciler.Get(v.ctx, vrNamespacedName, volRep)
	if err != nil {
		if !k8serrors.IsNotFound(err) {
			log.Error(err, "Failed to get VolumeGroupReplication resource", "resource", vrNamespacedName)

			// Failed to get VolRep and error is not IsNotFound. It is not
			// clear if the associated VolRep exists or not. If exists, then
			// is it replicating or not. So, mark the protected pvc as error
			// with condition.status as Unknown.
			msg := "Failed to get VolumeGroupReplication resource"

			for idx := range pvcs {
				pvc := pvcs[idx]

				v.updatePVCDataReadyCondition(pvc.Namespace, pvc.Name, VRGConditionReasonErrorUnknown, msg)
			}

			return requeue, false, fmt.Errorf("failed to get VolumeGroupReplication resource"+
				" (%s/%s) belonging to VolumeReplicationGroup (%s/%s), %w",
				vrNamespacedName.Namespace, vrNamespacedName.Name, v.instance.Namespace, v.instance.Name, err)
		}

		// Create VGR
		if err = v.createVGR(vrNamespacedName, pvcs, state); err != nil {
			if v.hasGlobalVGRLabel() && k8serrors.IsAlreadyExists(err) {
				log.Info("Global VGR already exists, will use existing resource", "resource", vrNamespacedName)

				return requeue, false, nil
			}

			log.Error(err, "Failed to create VolumeGroupReplication resource", "resource", vrNamespacedName)
			rmnutil.ReportIfNotPresent(v.reconciler.eventRecorder, v.instance, corev1.EventTypeWarning,
				rmnutil.EventReasonVRCreateFailed, err.Error())

			msg := "Failed to create VolumeGroupReplication resource"

			for idx := range pvcs {
				pvc := pvcs[idx]

				v.updatePVCDataReadyCondition(pvc.Namespace, pvc.Name, VRGConditionReasonError, msg)
			}

			return requeue, false, fmt.Errorf("failed to create VolumeGroupReplication resource"+
				" (%s/%s) belonging to VolumeReplicationGroup (%s/%s), %w",
				vrNamespacedName.Namespace, vrNamespacedName.Name, v.instance.Namespace, v.instance.Name, err)
		}

		// Just created VolRep. Mark status.conditions as Progressing.
		msg := "Created VolumeGroupReplication resource"

		for idx := range pvcs {
			pvc := pvcs[idx]

			v.updatePVCDataReadyCondition(pvc.Namespace, pvc.Name, VRGConditionReasonProgressing, msg)
		}

		return !requeue, false, nil
	}

	return v.updateVGR(pvcs, volRep, state, log)
}

func (v *VRGInstance) updateVGR(pvcs []*corev1.PersistentVolumeClaim,
	volRep *volrep.VolumeGroupReplication, state volrep.ReplicationState, log logr.Logger,
) (bool, bool, error) {
	const requeue = true

	log.Info(fmt.Sprintf("Update VolumeGroupReplication %s/%s", volRep.Namespace, volRep.Name))

	if state == volrep.Primary {
		var err error

		state, err = v.primaryVGRReplicationState(volRep, log)
		if err != nil {
			return requeue, false, err
		}
	}

	if volRep.Spec.ReplicationState == state && volRep.Spec.AutoResync == v.autoResync(state) {
		if state == volrep.Resync {
			v.updatePVCsResyncingConditions(pvcs)

			return !requeue, false, nil
		}

		log.Info("VolumeGroupReplication and VolumeReplicationGroup state match. Proceeding to status check")

		requeueResult, ready := v.checkVGRStatusAndMembership(pvcs, volRep)

		return requeueResult, ready, nil
	}

	volRep.Spec.ReplicationState = state
	volRep.Spec.AutoResync = v.autoResync(state)

	if err := v.reconciler.Update(v.ctx, volRep); err != nil {
		log.Error(err, "Failed to update VolumeGroupReplication resource",
			"name", volRep.GetName(), "namespace", volRep.GetNamespace(),
			"state", state)
		rmnutil.ReportIfNotPresent(v.reconciler.eventRecorder, v.instance, corev1.EventTypeWarning,
			rmnutil.EventReasonVRUpdateFailed, err.Error())

		msg := "Failed to update VolumeGroupReplication resource"

		for idx := range pvcs {
			pvc := pvcs[idx]

			v.updatePVCDataReadyCondition(pvc.Namespace, pvc.Name, VRGConditionReasonError, msg)
		}

		return requeue, false, fmt.Errorf("failed to update VolumeGroupReplication resource"+
			" (%s/%s) as %s, belonging to VolumeReplicationGroup (%s/%s), %w",
			volRep.GetNamespace(), volRep.GetName(), state,
			v.instance.Namespace, v.instance.Name, err)
	}

	log.Info(fmt.Sprintf("Updated VolumeGroupReplication resource (%s/%s) with state %s",
		volRep.GetName(), volRep.GetNamespace(), state))

	v.updatePVCsConditionsAfterStateChange(pvcs, state, "Updated VolumeGroupReplication resource")

	return !requeue, false, nil
}

// vgrMembershipGateApplies reports whether VGR.status.persistentVolumeClaimsRefList can be trusted to decide
// if a PVC is part of the volume group. csi-addons does not reconcile external (offloaded) VGRs, and global
// VGRs are shared across VRGs, so their list is not authoritative. The gate is applied only to a running
// Primary, as a Secondary or a deleted VRG tears the group down by design.
func (v *VRGInstance) vgrMembershipGateApplies(vgr *volrep.VolumeGroupReplication) bool {
	return !vgr.Spec.External &&
		!v.hasGlobalVGRLabel() &&
		!rmnutil.ResourceIsDeleted(v.instance) &&
		v.instance.Spec.ReplicationState == ramendrv1alpha1.Primary
}

// splitPVCsByVGRMembership splits pvcs into those listed in VGR.status.persistentVolumeClaimsRefList
// and those that are not. A PVC being deleted is reported as in the group, as csi-addons drops it from the
// list by design and its unprotection is handled elsewhere.
func splitPVCsByVGRMembership(pvcs []*corev1.PersistentVolumeClaim, vgr *volrep.VolumeGroupReplication,
) (inGroup, notInGroup []*corev1.PersistentVolumeClaim) {
	listed := make(map[string]struct{}, len(vgr.Status.PersistentVolumeClaimsRefList))
	for _, ref := range vgr.Status.PersistentVolumeClaimsRefList {
		listed[ref.Name] = struct{}{}
	}

	for _, pvc := range pvcs {
		if _, ok := listed[pvc.Name]; ok || !pvc.GetDeletionTimestamp().IsZero() {
			inGroup = append(inGroup, pvc)
		} else {
			notInGroup = append(notInGroup, pvc)
		}
	}

	return inGroup, notInGroup
}

// checkVGRStatusAndMembership validates the VGR status for the PVCs that csi-addons lists as members of the
// group. A PVC that is not listed is not replicated by the group, so it is reported as not ready and not
// protected with no last sync information, regardless of the VGR Completed condition. Returns (requeue, ready).
func (v *VRGInstance) checkVGRStatusAndMembership(pvcs []*corev1.PersistentVolumeClaim,
	vgr *volrep.VolumeGroupReplication,
) (bool, bool) {
	const requeue = true

	status := &vgr.Status.VolumeReplicationStatus

	if !v.vgrMembershipGateApplies(vgr) {
		return !requeue, v.checkVRStatus(pvcs, vgr, status)
	}

	inGroup, notInGroup := splitPVCsByVGRMembership(pvcs, vgr)
	if len(notInGroup) == 0 {
		return !requeue, v.checkVRStatus(pvcs, vgr, status)
	}

	v.updatePVCsNotInVolumeGroup(notInGroup, vgr.Name)

	if len(inGroup) > 0 {
		v.checkVRStatus(inGroup, vgr, status)
	}

	return requeue, false
}

// updatePVCsNotInVolumeGroup marks PVCs that are not listed in the VGR status as not ready and not protected,
// and clears their last sync information.
func (v *VRGInstance) updatePVCsNotInVolumeGroup(pvcs []*corev1.PersistentVolumeClaim, vgrName string) {
	msg := fmt.Sprintf("NotInVolumeGroup: PVC is not listed in VolumeGroupReplication %s status, "+
		"waiting for it to join the volume group", vgrName)

	for idx := range pvcs {
		pvc := pvcs[idx]

		v.log.Info("PVC is not part of the VolumeGroupReplication status", "pvc", pvc.Name, "vgr", vgrName)
		v.updatePVCDataReadyCondition(pvc.Namespace, pvc.Name, VRGConditionReasonProgressing, msg)
		v.updatePVCDataProtectedCondition(pvc.Namespace, pvc.Name, VRGConditionReasonProgressing, msg)
		v.updatePVCLastSyncCounters(pvc, nil)
	}
}

// updatePVCsConditionsAfterStateChange updates PVC conditions after a VR or VGR Spec state change.
func (v *VRGInstance) updatePVCsConditionsAfterStateChange(pvcs []*corev1.PersistentVolumeClaim,
	state volrep.ReplicationState, msg string,
) {
	if state == volrep.Resync {
		v.updatePVCsResyncingConditions(pvcs)

		return
	}

	for idx := range pvcs {
		pvc := pvcs[idx]

		v.updatePVCDataReadyCondition(pvc.Namespace, pvc.Name, VRGConditionReasonProgressing, msg)
	}
}

// primaryVGRReplicationState returns the replication state to set on a VGR that the VRG wants as primary,
// handling the resync-on-primary label using the status of the VR backing the VGR. Global VGRs are shared
// with sibling VRGs and are always set to primary.
func (v *VRGInstance) primaryVGRReplicationState(vgr *volrep.VolumeGroupReplication,
	log logr.Logger,
) (volrep.ReplicationState, error) {
	if rmnutil.ResourceIsDeleted(v.instance) || v.hasGlobalVGRLabel() {
		return volrep.Primary, nil
	}

	enabled, err := v.resyncOnPrimaryEnabled(vgr, log)
	if err != nil {
		return volrep.Primary, err
	}

	if !enabled {
		// Primary, not currentState: removing the label must abort an in-progress Resync.
		return volrep.Primary, nil
	}

	backingVR, err := v.getVGRVolumeReplication(vgr, log)
	if err != nil {
		return volrep.Primary, err
	}

	return v.primaryReplicationState(vgr.Spec.ReplicationState, backingVR, log), nil
}

// resyncOnPrimaryEnabled returns true if this VGR's VolumeGroupReplicationClass has the
// resync-on-primary label set to "true".
func (v *VRGInstance) resyncOnPrimaryEnabled(vgr *volrep.VolumeGroupReplication,
	log logr.Logger,
) (bool, error) {
	className := vgr.Spec.VolumeGroupReplicationClassName
	if className == "" {
		return false, nil
	}

	if v.grpReplClassList != nil {
		for i := range v.grpReplClassList.Items {
			if v.grpReplClassList.Items[i].Name == className {
				return IsResyncOnPrimaryEnabled(v.grpReplClassList.Items[i].GetLabels()), nil
			}
		}
	}

	vgrClass := &volrep.VolumeGroupReplicationClass{}

	err := v.reconciler.Get(v.ctx, types.NamespacedName{Name: className}, vgrClass)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return false, nil
		}

		log.Error(err, "Failed to get VolumeGroupReplicationClass for resync-on-primary check",
			"volumeGroupReplicationClass", className)

		return false, fmt.Errorf("failed to get VolumeGroupReplicationClass (%s) for VGR (%s/%s): %w",
			className, vgr.Namespace, vgr.Name, err)
	}

	return IsResyncOnPrimaryEnabled(vgrClass.GetLabels()), nil
}

// getVGRVolumeReplication returns the VR backing a VGR, or nil if it is not yet known (empty name / NotFound).
// Other Get failures are returned so the caller can requeue instead of treating them as absence.
func (v *VRGInstance) getVGRVolumeReplication(vgr *volrep.VolumeGroupReplication,
	log logr.Logger,
) (*volrep.VolumeReplication, error) {
	if vgr.Spec.VolumeReplicationName == "" {
		return nil, nil
	}

	volRep := &volrep.VolumeReplication{}

	err := v.reconciler.Get(v.ctx,
		types.NamespacedName{Name: vgr.Spec.VolumeReplicationName, Namespace: vgr.Namespace}, volRep)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil, nil
		}

		log.Error(err, "Failed to get VolumeReplication backing VolumeGroupReplication",
			"volumeReplication", vgr.Spec.VolumeReplicationName)

		return nil, fmt.Errorf("failed to get VolumeReplication (%s/%s) backing VolumeGroupReplication (%s/%s): %w",
			vgr.Namespace, vgr.Spec.VolumeReplicationName, vgr.Namespace, vgr.Name, err)
	}

	return volRep, nil
}

func (v *VRGInstance) selectVolumeGroupReplicationClass(
	pvc *corev1.PersistentVolumeClaim, offloaded bool,
) (client.Object, error) {
	if offloaded {
		return v.selectOffloadedVGRClass(pvc)
	}

	return v.selectReplicationClass(pvc, true)
}

// createVGR creates a VolumeGroupReplication CR
//
//nolint:funlen,cyclop
func (v *VRGInstance) createVGR(vrNamespacedName types.NamespacedName,
	pvcs []*corev1.PersistentVolumeClaim, state volrep.ReplicationState,
) error {
	storageClass, err := v.getStorageClass(pvcs[0])
	if err != nil {
		return err
	}

	offloaded := rmnutil.HasLabel(storageClass, StorageOffloadedLabel)

	volumeGroupReplicationClass, err := v.selectVolumeGroupReplicationClass(pvcs[0], offloaded)
	if err != nil {
		return fmt.Errorf("failed to find the appropriate VolumeGroupReplicationClass (%s) %w",
			v.instance.Name, err)
	}

	volumeReplicationClassName := ""

	if !offloaded {
		volumeReplicationClass, err := v.selectReplicationClass(pvcs[0], false)
		if err != nil {
			return fmt.Errorf("failed to find the appropriate VolumeReplicationClass (%s) %w",
				v.instance.Name, err)
		}

		volumeReplicationClassName = volumeReplicationClass.GetName()
	}

	cg, ok := pvcs[0].GetLabels()[rmnutil.ConsistencyGroupLabel]
	if !ok {
		return fmt.Errorf("failed to create VolumeGroupReplication (%s/%s) %w",
			vrNamespacedName.Namespace, vrNamespacedName.Name, err)
	}

	isGlobal := v.hasGlobalVGRLabel()

	var selector *metav1.LabelSelector
	if isGlobal || offloaded {
		// Global VGRs are shared across VRGs, so select by consistency group only
		// to include PVCs from all VRGs.
		// Offloaded follow the same logic as global since they are also shared and not owned by VRG.
		selector = &metav1.LabelSelector{
			MatchLabels: map[string]string{
				rmnutil.ConsistencyGroupLabel: cg,
			},
		}
	} else {
		selector = metav1.AddLabelToSelector(
			&v.recipeElements.PvcSelector.LabelSelector,
			rmnutil.ConsistencyGroupLabel,
			cg,
		)
	}

	// Owner labels are skipped for global VGRs since no single VRG owns them.
	labels := map[string]string{}
	if !isGlobal {
		labels = rmnutil.OwnerLabels(v.instance)
	}

	volRep := &volrep.VolumeGroupReplication{
		ObjectMeta: metav1.ObjectMeta{
			Name:      vrNamespacedName.Name,
			Namespace: vrNamespacedName.Namespace,
			Labels:    labels,
		},
		Spec: volrep.VolumeGroupReplicationSpec{
			ReplicationState:                state,
			VolumeReplicationClassName:      volumeReplicationClassName,
			VolumeGroupReplicationClassName: volumeGroupReplicationClass.GetName(),
			External:                        offloaded,
			Source: volrep.VolumeGroupReplicationSource{
				Selector: selector,
			},
		},
	}

	rmnutil.AddLabel(volRep, rmnutil.CreatedByRamenLabel, "true")

	// This is to keep existing behavior of ramen. Set the owner reference only
	// for the VGRs which are in the same namespace as the VRG and when VRG is
	// not in the admin namespace. Additionally skip for global VGRs which reside
	// in the operator namespace.
	if !vrgInAdminNamespace(v.instance, v.ramenConfig) && !isGlobal {
		if err := ctrl.SetControllerReference(v.instance, volRep, v.reconciler.Scheme); err != nil {
			return fmt.Errorf("failed to set owner reference to VolumeGroupReplication resource (%s/%s), %w",
				volRep.GetName(), volRep.GetNamespace(), err)
		}
	}

	if err := v.reconciler.Create(v.ctx, volRep); err != nil {
		return fmt.Errorf("failed to create VolumeGroupReplication resource (%s/%s), %w",
			volRep.GetName(), volRep.GetNamespace(), err)
	}

	v.log.Info(fmt.Sprintf("Created VolumeGroupReplication resource (%s/%s) with state %s",
		volRep.GetName(), volRep.GetNamespace(), state))

	return nil
}

func (v *VRGInstance) deleteVGR(vrNamespacedName types.NamespacedName, log logr.Logger) error {
	cr := &volrep.VolumeGroupReplication{
		ObjectMeta: metav1.ObjectMeta{
			Name:      vrNamespacedName.Name,
			Namespace: vrNamespacedName.Namespace,
		},
	}

	err := v.reconciler.Delete(v.ctx, cr)
	if err != nil {
		if !k8serrors.IsNotFound(err) {
			log.Error(err, "Failed to delete VolumeGroupReplication resource")

			return fmt.Errorf("failed to delete VolumeGroupReplication resource (%s/%s), %w",
				vrNamespacedName.Namespace, vrNamespacedName.Name, err)
		}

		return nil
	}

	v.log.Info(fmt.Sprintf("Deleted VolumeGroupReplication resource %s/%s",
		vrNamespacedName.Namespace, vrNamespacedName.Name))

	return v.ensureVRDeletedFromAPIServer(vrNamespacedName, cr, log)
}

// annotateWithDestinationVolumeHandleForVolGroupRep looks up the VolumeGroupReplication for the PVC
// and annotates the PV with the destination volume handle if available.
func (v *VRGInstance) annotateWithDestinationVolumeHandleForVolGroupRep(vrNamespacedName types.NamespacedName,
	pvc *corev1.PersistentVolumeClaim,
) error {
	// Sync without an offloaded StorageClass does not use a VolumeGroupReplication.
	if v.isNonOffloadedSync(v.pvcIsOffloaded(pvc)) {
		return nil
	}

	pv, err := v.getPVFromPVC(pvc)
	if err != nil {
		return fmt.Errorf("failed to get PV for PVC %s: %w", pvc.Name, err)
	}

	vgr := &volrep.VolumeGroupReplication{}

	if err := v.reconciler.Get(v.ctx, vrNamespacedName, vgr); err != nil {
		v.log.Info(fmt.Sprintf("failed to get VGR %s for PV %s err %s", vrNamespacedName.Name, pv.Name, err))

		return err
	}

	if err := vgrDestinationInfoPending(vgr); err != nil {
		return err
	}

	available, err := v.destinationInfoAvailableOrSkip(vgr.Status.Conditions,
		fmt.Sprintf("VGR %s", vgr.Name), pv.Name)
	if err != nil {
		return err
	}

	if !available {
		return nil
	}

	vgrc, err := v.getVGRCFromVGR(vgr)
	if err != nil {
		v.log.Error(err, "failed to annotate PV %s for PVC - no VGRContent found", "pvc", pvc.Name)

		return fmt.Errorf("failed to get VolumeGroupReplicationContent for VGR %s: %w", vgr.Name, err)
	}

	return v.findAndApplyPVMapping(&vgrc, &pv, vgr.Name)
}

// vgrDestinationInfoPending returns an error while csi-addons has not yet reconciled far enough that the absence
// of the DestinationInfoAvailable condition can mean "the driver does not report destination info".
//
// A populated persistentVolumeClaimsRefList is not enough: csi-addons updates the list first and then returns
// early while the VolumeGroupReplicationContent has no VolumeGroupReplicationHandle yet (the grouping window),
// and the condition may not have been persisted by then. Spec.VolumeReplicationName is set only after the
// handle exists, so an empty name still means pending even when the claim list is populated.
// External VGRs are not reconciled by csi-addons and are never pending.
func vgrDestinationInfoPending(vgr *volrep.VolumeGroupReplication) error {
	if vgr.Spec.External ||
		rmnutil.FindCondition(vgr.Status.Conditions, VRGConditionTypeDestinationInfoAvailable) != nil {
		return nil
	}

	if vgr.Spec.VolumeReplicationName == "" {
		return fmt.Errorf("VGR %s has not yet been reconciled for destination info", vgr.Name)
	}

	return nil
}

// annotateWithDestinationVolumeGroupHandle looks up the VolumeGroupReplication
// and annotates the VGRC with the destination volume group handle if available.
func (v *VRGInstance) annotateWithDestinationVolumeGroupHandle(vrNamespacedName types.NamespacedName) error {
	// Sync without an offloaded StorageClass does not use a VolumeGroupReplication.
	if v.isNonOffloadedSync(len(v.volRepPVCs) > 0 && v.pvcIsOffloaded(&v.volRepPVCs[0])) {
		return nil
	}

	vgr := &volrep.VolumeGroupReplication{}

	if err := v.reconciler.Get(v.ctx, vrNamespacedName, vgr); err != nil {
		v.log.Info(fmt.Sprintf("failed to get VGR %s for volume group handle err %s",
			vrNamespacedName.Name, err))

		return err
	}

	if err := vgrDestinationInfoPending(vgr); err != nil {
		return err
	}

	available, err := v.destinationInfoAvailableOrSkip(vgr.Status.Conditions,
		fmt.Sprintf("VGR %s", vgr.Name), vgr.Name)
	if err != nil {
		return err
	}

	if !available {
		return nil
	}

	vgrc, err := v.getVGRCFromVGR(vgr)
	if err != nil {
		v.log.Error(err, "failed to annotate VGRC - no VGRContent found", "vgr", vgr.Name)

		return fmt.Errorf("failed to get VolumeGroupReplicationContent for VGR %s: %w", vgr.Name, err)
	}

	return v.findAndApplyVolumeGroupHandle(&vgrc, vgr.Name)
}

// findAndApplyVolumeGroupHandle applies the destination volume group handle from
// VGRC status to the VGRC if present. Clearing the archived annotation forces a
// re-upload to S3 in the same reconcile: annotation-only VGRC updates do not bump
// Generation, so isVGRandVGRCArchivedAlready would otherwise skip upload.
func (v *VRGInstance) findAndApplyVolumeGroupHandle(vgrc *volrep.VolumeGroupReplicationContent,
	vgrName string,
) error {
	destinationVolumeGroupHandle := vgrc.Status.DestinationVolumeGroupID
	if destinationVolumeGroupHandle == "" {
		return fmt.Errorf("destination volume group ID is empty for VGR %s", vgrName)
	}

	if vgrc.Annotations == nil {
		vgrc.Annotations = make(map[string]string)
	}

	if vgrc.Annotations[destinationVolumeGroupHandleAnnotation] == destinationVolumeGroupHandle {
		return nil
	}

	vgrc.Annotations[destinationVolumeGroupHandleAnnotation] = destinationVolumeGroupHandle
	delete(vgrc.Annotations, pvcVRAnnotationArchivedKey)
	v.log.Info(fmt.Sprintf("annotated VGRC %s with DestinationVolumeGroupID %s",
		vgrc.Name, destinationVolumeGroupHandle))

	if err := v.reconciler.Update(v.ctx, vgrc); err != nil {
		return fmt.Errorf("failed to update VolumeGroupReplicationContent %s with destination "+
			"volume group handle annotation: %w", vgrc.Name, err)
	}

	return nil
}

// findAndApplyPVMapping searches for the PV mapping in the VolumeGroupReplicationContent
// and applies the destination volume handle to the PV if found.
func (v *VRGInstance) findAndApplyPVMapping(vgrc *volrep.VolumeGroupReplicationContent,
	pv *corev1.PersistentVolume, vgrName string,
) error {
	for _, pvMapping := range vgrc.Status.PersistentVolumeMappingList {
		if pvMapping.Name != pv.Name {
			continue
		}

		if pvMapping.DestinationVolumeHandle == "" {
			return fmt.Errorf("destination volume ID is empty for VGR %s", vgrName)
		}

		return v.applyDestinationVolumeHandleToPV(pv, pvMapping.DestinationVolumeHandle)
	}

	return fmt.Errorf("no persistent volume mapping for PV %s in VolumeGroupReplicationContent %s",
		pv.Name, vgrc.Name)
}

func (v *VRGInstance) addArchivedAnnotationForVGRandVGRC(vgr *volrep.VolumeGroupReplication, log logr.Logger) error {
	value := v.generateArchiveAnnotation(vgr.Generation)

	err := v.addAnnotationForResource(vgr, "VolumeGroupReplication", pvcVRAnnotationArchivedKey, value, log)
	if err != nil {
		return err
	}

	vgrc, err := v.getVGRCFromVGR(vgr)
	if err != nil {
		log.Error(err, "Failed to get VGRC to add archived annotation")

		return fmt.Errorf("failed to update VGRC (%s) annotation (%s) belonging to"+
			"VolumeReplicationGroup (%s/%s), %w",
			vgrc.Name, pvcVRAnnotationArchivedKey, v.instance.Namespace, v.instance.Name, err)
	}

	value = v.generateArchiveAnnotation(vgrc.Generation)

	return v.addAnnotationForResource(&vgrc, "VolumeGroupReplicationContent", pvcVRAnnotationArchivedKey, value, log)
}

func (v *VRGInstance) restoreVGRsAndVGRCsForVolRep(result *ctrl.Result) error {
	if !rmnutil.IsCGEnabledForVolRep(v.ctx, v.reconciler.APIReader) {
		return nil
	}

	v.log.Info("Restoring VolRep VGRs and VGRCs")

	if len(v.instance.Spec.S3Profiles) == 0 {
		v.log.Info("No S3 profiles configured")

		result.Requeue = true

		return fmt.Errorf("no S3Profiles configured")
	}

	v.log.Info(fmt.Sprintf("Restoring VGRs and VGRCs to this managed cluster. ProfileList: %v",
		v.instance.Spec.S3Profiles))

	err := v.restoreVGRsAndVGRCsFromS3(result)
	if err != nil {
		errMsg := fmt.Sprintf("failed to restore VGRs and VGRCs using profile list (%v)", v.instance.Spec.S3Profiles)
		v.log.Info(errMsg)

		return fmt.Errorf("%s: %w", errMsg, err)
	}

	return nil
}

func (v *VRGInstance) restoreVGRsAndVGRCsFromS3(result *ctrl.Result) error {
	err := errors.New("s3Profiles empty")
	NoS3 := false

	for _, s3ProfileName := range v.instance.Spec.S3Profiles {
		if s3ProfileName == NoS3StoreAvailable {
			v.log.Info("NoS3 available to fetch")

			NoS3 = true

			continue
		}

		var objectStore ObjectStorer

		objectStore, _, err = v.reconciler.ObjStoreGetter.ObjectStore(
			v.ctx, v.reconciler.APIReader, s3ProfileName, v.namespacedName, v.log)
		if err != nil {
			v.log.Error(err, "Kube objects recovery object store inaccessible", "profile", s3ProfileName)

			continue
		}

		var vgrcCount, vgrCount int

		// Restore all VGRCs found in the s3 store. If any failure, the next profile will be retried
		vgrcCount, err = v.restoreVGRCsFromObjectStore(objectStore, s3ProfileName)
		if err != nil {
			continue
		}

		vgrCount, err = v.restoreVGRsFromObjectStore(objectStore, s3ProfileName)
		if err != nil || vgrcCount != vgrCount {
			v.log.Info(fmt.Sprintf("Warning: Mismatch in VGRC/VGR count %d/%d (%v)",
				vgrcCount, vgrCount, err))

			continue
		}

		v.log.Info(fmt.Sprintf("Restored %d VGRCs and %d VGRs using profile %s", vgrcCount, vgrCount, s3ProfileName))

		return nil
	}

	if NoS3 {
		return nil
	}

	result.Requeue = true

	return err
}

func (v *VRGInstance) restoreVGRCsFromObjectStore(objectStore ObjectStorer, s3ProfileName string) (int, error) {
	vgrcList, err := downloadVGRCs(objectStore, v.s3KeyPrefix())
	if err != nil {
		v.log.Error(err, fmt.Sprintf("error fetching VGRC cluster data from S3 profile %s", s3ProfileName))

		return 0, err
	}

	v.log.Info(fmt.Sprintf("Found %d VGRCs in s3 store using profile %s", len(vgrcList), s3ProfileName))

	if err = v.checkVGRCClusterData(vgrcList); err != nil {
		errMsg := fmt.Sprintf("Error found in VGRC cluster data in S3 store %s", s3ProfileName)
		v.log.Info(errMsg)
		v.log.Error(err, fmt.Sprintf("Resolve VGRC conflict in the S3 store %s to deploy the application", s3ProfileName))

		return 0, fmt.Errorf("%s: %w", errMsg, err)
	}

	return restoreClusterDataObjects(v, vgrcList, "VGRC", v.cleanupVGRCForRestore, v.validateExistingVGRC)
}

func (v *VRGInstance) restoreVGRsFromObjectStore(objectStore ObjectStorer, s3ProfileName string) (int, error) {
	vgrList, err := downloadVGRs(objectStore, v.s3KeyPrefix())
	if err != nil {
		v.log.Error(err, fmt.Sprintf("error fetching VGR cluster data from S3 profile %s", s3ProfileName))

		return 0, err
	}

	v.log.Info(fmt.Sprintf("Found %d VGRs in s3 store using profile %s", len(vgrList), s3ProfileName))

	return restoreClusterDataObjects(v, vgrList, "VGR", v.cleanupVGRForRestore, v.validateExistingVGR)
}

func (v *VRGInstance) checkVGRCClusterData(vgrcList []volrep.VolumeGroupReplicationContent) error {
	vgrcMap := map[string]volrep.VolumeGroupReplicationContent{}
	// Scan the VGRCs and create a map of VGRCs that have conflicting volumeGroupReplicationRef
	for _, thisVGRC := range vgrcList {
		vgrRef := thisVGRC.Spec.VolumeGroupReplicationRef
		vgrKey := fmt.Sprintf("%s/%s", vgrRef.Namespace, vgrRef.Name)

		prevVGRC, found := vgrcMap[vgrKey]
		if !found {
			vgrcMap[vgrKey] = thisVGRC

			continue
		}

		msg := fmt.Sprintf("when restoring VGRC cluster data, detected conflicting vgrKey %s in VGRCs %s and %s",
			vgrKey, prevVGRC.Name, thisVGRC.Name)
		v.log.Info(msg)

		return errors.New(msg)
	}

	return nil
}

func (v *VRGInstance) validateExistingVGRC(vgrc *volrep.VolumeGroupReplicationContent) error {
	existingVGRC := &volrep.VolumeGroupReplicationContent{}
	if err := v.reconciler.Get(v.ctx, types.NamespacedName{Name: vgrc.Name}, existingVGRC); err != nil {
		return fmt.Errorf("failed to get existing VGRC %s (%w)", vgrc.Name, err)
	}

	if rmnutil.ResourceIsDeleted(existingVGRC) {
		return fmt.Errorf("existing VGRC %s is being deleted", existingVGRC.Name)
	}

	return nil
}

func (v *VRGInstance) validateExistingVGR(vgr *volrep.VolumeGroupReplication) error {
	existingVGR := &volrep.VolumeGroupReplication{}
	vgrNSName := types.NamespacedName{Name: vgr.Name, Namespace: vgr.Namespace}

	err := v.reconciler.Get(v.ctx, vgrNSName, existingVGR)
	if err != nil {
		return fmt.Errorf("failed to get existing VGR %s (%w)", vgrNSName.String(), err)
	}

	if rmnutil.ResourceIsDeleted(existingVGR) {
		return fmt.Errorf("existing VGR %s is being deleted", vgrNSName.String())
	}

	if existingVGR.Spec.VolumeGroupReplicationContentName != vgr.Spec.VolumeGroupReplicationContentName {
		return fmt.Errorf("VGR %s exists and refers to a different VGRC %s than VGRC %s desired",
			vgrNSName.String(), existingVGR.Spec.VolumeGroupReplicationContentName,
			vgr.Spec.VolumeGroupReplicationContentName)
	}

	v.log.Info(fmt.Sprintf("VGR %s exists and refers to desired VGRC %s", vgrNSName.String(),
		existingVGR.Spec.VolumeGroupReplicationContentName))

	return nil
}

func (v *VRGInstance) cleanupVGRCForRestore(vgrc *volrep.VolumeGroupReplicationContent) error {
	vgrc.ResourceVersion = ""
	vgrc.Spec.VolumeGroupReplicationRef = nil

	// If the VGRC was annotated with a destination volume group handle during S3 upload,
	// replace Spec.VolumeGroupReplicationHandle so the VGRC references the correct group
	// on this (destination) cluster.
	if vgrc.Annotations != nil {
		if destHandle, ok := vgrc.Annotations[destinationVolumeGroupHandleAnnotation]; ok && destHandle != "" {
			v.log.V(1).Info("Set VGRC volume group replication handle from destination handle",
				"VGRC", vgrc.Name, "handle", destHandle)
			vgrc.Spec.VolumeGroupReplicationHandle = destHandle
			delete(vgrc.Annotations, destinationVolumeGroupHandleAnnotation)
		}
	}

	if err := v.updateVGRCVolumeHandlesForRestore(vgrc); err != nil {
		return err
	}

	if err := v.updateVGRCClusterIDForRestore(vgrc); err != nil {
		return err
	}

	return v.processVGRCSecrets(vgrc)
}

// updateVGRCVolumeHandlesForRestore replaces Spec.Source.VolumeHandles with
// destination volume handles from Status.PersistentVolumeMappingList.
// Mirrors cleanupPVForRestore rewriting PV Spec.CSI.VolumeHandle from the
// destination-volume-handle annotation.
//
// No-op when no mapping carries a destination handle: the storage provider does not report destination info
// (or it was not available at archive time), and source handles are used as is. When at least one mapping
// carries a destination handle the provider does report it, so every source handle must resolve to one.
// A source handle left in place would restore a volume that does not exist on this cluster, so the restore
// fails and names the handles.
func (v *VRGInstance) updateVGRCVolumeHandlesForRestore(vgrc *volrep.VolumeGroupReplicationContent) error {
	destinationByHandle := map[string]string{}
	reported := false

	for _, pvMapping := range vgrc.Status.PersistentVolumeMappingList {
		destinationByHandle[pvMapping.VolumeHandle] = pvMapping.DestinationVolumeHandle

		if pvMapping.DestinationVolumeHandle != "" {
			reported = true
		}
	}

	if !reported {
		return nil
	}

	unresolved := []string{}

	for i, handle := range vgrc.Spec.Source.VolumeHandles {
		destination := destinationByHandle[handle]
		if destination == "" {
			unresolved = append(unresolved, handle)

			continue
		}

		v.log.V(1).Info("Set VGRC volume handle from destination handle",
			"VGRC", vgrc.Name, "handle", destination)

		vgrc.Spec.Source.VolumeHandles[i] = destination
	}

	if len(unresolved) > 0 {
		return fmt.Errorf("VGRC %s has no destination volume handle for source handles %v, "+
			"refusing to restore volumes that do not exist on this cluster", vgrc.Name, unresolved)
	}

	return nil
}

// updateVGRCClusterIDForRestore sets volumeGroupAttributes.clusterID from the target
// cluster's VolumeGroupReplicationClass parameters, when present.
func (v *VRGInstance) updateVGRCClusterIDForRestore(vgrc *volrep.VolumeGroupReplicationContent) error {
	vgrclass := &volrep.VolumeGroupReplicationClass{}

	err := v.reconciler.Get(v.ctx, types.NamespacedName{Name: vgrc.Spec.VolumeGroupReplicationClassName}, vgrclass)
	if err != nil {
		return err
	}

	clusterID, ok := vgrclass.Spec.Parameters[clusterIDKey]
	if !ok || clusterID == "" {
		return nil
	}

	if vgrc.Spec.VolumeGroupAttributes == nil {
		vgrc.Spec.VolumeGroupAttributes = map[string]string{}
	}

	v.log.V(1).Info("Set VGRC clusterID for target cluster",
		"VGRC", vgrc.Name, "clusterID", clusterID)
	vgrc.Spec.VolumeGroupAttributes[clusterIDKey] = clusterID

	return nil
}

func (v *VRGInstance) cleanupVGRForRestore(vgr *volrep.VolumeGroupReplication) error {
	vgr.ObjectMeta.Annotations = PruneAnnotations(vgr.GetAnnotations())
	vgr.ObjectMeta.Finalizers = []string{}
	vgr.ObjectMeta.ResourceVersion = ""
	vgr.ObjectMeta.OwnerReferences = nil

	if !vrgInAdminNamespace(v.instance, v.ramenConfig) {
		if err := ctrl.SetControllerReference(v.instance, vgr, v.reconciler.Scheme); err != nil {
			return fmt.Errorf("failed to set owner reference to VolumeGroupReplication resource (%s/%s), %w",
				vgr.GetName(), vgr.GetNamespace(), err)
		}
	}

	return nil
}

func (v *VRGInstance) processVGRCSecrets(vgrc *volrep.VolumeGroupReplicationContent) error {
	vgrclass := &volrep.VolumeGroupReplicationClass{}

	err := v.reconciler.Get(v.ctx, types.NamespacedName{Name: vgrc.Spec.VolumeGroupReplicationClassName}, vgrclass)
	if err != nil {
		return err
	}

	secretName := vgrclass.Spec.Parameters[groupReplicationSecretName]
	if secretName != "" {
		rmnutil.AddAnnotation(vgrc, groupReplicationSecretName, secretName)
	}

	secretNamespace := vgrclass.Spec.Parameters[groupReplicationSecretNamespace]
	if secretNamespace != "" {
		rmnutil.AddAnnotation(vgrc, groupReplicationSecretNamespace, secretNamespace)
	}

	return nil
}
