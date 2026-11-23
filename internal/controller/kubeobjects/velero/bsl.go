// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

package velero

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	velero "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ramen "github.com/ramendr/ramen/api/v1alpha1"
	"github.com/ramendr/ramen/internal/controller/kubeobjects"
	"github.com/ramendr/ramen/internal/controller/util"
)

const (
	// BackupSyncPeriodRestore is the sync period used during restore operations.
	// Set to 1 second for fast failover - Velero will sync backup CRs from S3
	// every second, minimizing the time to detect new backups during restore.
	BackupSyncPeriodRestore       = 1 * time.Second
	LastSyncEnabledTimeAnnotation = "ramendr.openshift.io/sync-enabled-time"
)

func (w objectWriter) bslCreateOrUpdate(
	loc kubeobjects.StorageLocation,
	labels map[string]string,
	backupLocation *velero.BackupStorageLocation,
) error {
	op, err := controllerruntime.CreateOrUpdate(w.ctx, w.Client, backupLocation, func() error {
		alreadyInRestoreMode := backupLocation.Spec.BackupSyncPeriod != nil &&
			backupLocation.Spec.BackupSyncPeriod.Duration == BackupSyncPeriodRestore
		backupLocation.TypeMeta = veleroTypeMeta("BackupStorageLocation")
		backupLocation.ObjectMeta.Labels = labels
		backupLocation.Spec = BSLSpec(loc)
		util.AddLabel(backupLocation, util.CreatedByRamenLabel, "true")

		// Track when we enable sync for restore to verify subsequent syncs are fresh
		if loc.ReplicationState == kubeobjects.ReplicationStateSecondaryRestore {
			if !alreadyInRestoreMode {
				// Transitioning INTO secondary-restore → NEW restore
				util.AddAnnotation(backupLocation, LastSyncEnabledTimeAnnotation, time.Now().Format(time.RFC3339))
			}
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to create or update BackupStorageLocation: %w", err)
	}

	w.log.Info("backupstoragelocation reconciled", "operation", op, "name", backupLocation.GetName())

	return nil
}

// BSLSpec returns the spec of the BackupStorageLocation that stores kube objects
// protect and recover requests at loc.
func BSLSpec(loc kubeobjects.StorageLocation) velero.BackupStorageLocationSpec {
	// Configure BSL based on VRG replication state:
	// - Primary: ReadWrite access, BackupSyncPeriod=0s (no sync needed)
	// - Secondary: ReadOnly access, BackupSyncPeriod=0s (no sync in steadystate)
	// - Secondary-restore: ReadOnly access, BackupSyncPeriod=1s (sync during restore only)
	var (
		accessMode       velero.BackupStorageLocationAccessMode
		backupSyncPeriod *metav1.Duration
	)

	// Primary or unspecified (backward compatibility)
	accessMode = velero.BackupStorageLocationAccessModeReadWrite
	backupSyncPeriod = &metav1.Duration{} // 0s - no sync

	switch loc.ReplicationState {
	case string(ramen.Secondary):
		accessMode = velero.BackupStorageLocationAccessModeReadOnly
		backupSyncPeriod = &metav1.Duration{} // 0s - no sync in steady state
	case kubeobjects.ReplicationStateSecondaryRestore:
		// Special mode: ReadOnly with sync enabled for restore operations
		accessMode = velero.BackupStorageLocationAccessModeReadOnly
		backupSyncPeriod = &metav1.Duration{Duration: BackupSyncPeriodRestore}
	}

	return velero.BackupStorageLocationSpec{
		Provider: "aws",
		StorageType: velero.StorageType{
			ObjectStorage: &velero.ObjectStorageLocation{
				Bucket: loc.Bucket,
				Prefix: loc.KeyPrefix + path,
				CACert: loc.CACertificates,
			},
		},
		Config: map[string]string{
			"region":            loc.Region,
			"s3ForcePathStyle":  "true",
			"s3Url":             loc.S3URL,
			"checksumAlgorithm": "",
		},
		Credential:       loc.SecretKeyRef,
		AccessMode:       accessMode,
		BackupSyncPeriod: backupSyncPeriod,
	}
}

func isBSLAvailable(bsl velero.BackupStorageLocation) bool {
	return bsl.Status.Phase == velero.BackupStorageLocationPhaseAvailable
}

// checkBSLStatus checks if BSL is Available
func (w objectWriter) checkBSLStatus(
	reader client.Reader,
	key client.ObjectKey,
	currentBSL *velero.BackupStorageLocation,
	bslName string,
) (bool, error) {
	if err := reader.Get(w.ctx, key, currentBSL); err != nil {
		if k8serrors.IsNotFound(err) {
			w.log.V(1).Info("BSL not found", "bsl", bslName, "error", err)
		} else {
			w.log.V(1).Info("Failed to get BSL", "bsl", bslName, "error", err)
		}

		return false, err
	}

	w.log.V(1).Info("BSL status check", "bsl", bslName, "phase", currentBSL.Status.Phase)

	return isBSLAvailable(*currentBSL), nil
}

// checkBSLAvailability checks if BSL is Available and returns error if not ready
func (w objectWriter) checkBSLAvailability(bsl *velero.BackupStorageLocation) error {
	reader, ok := w.Client.(client.Reader)
	if !ok {
		return fmt.Errorf("writer does not implement client.Reader interface")
	}

	key := client.ObjectKey{
		Namespace: bsl.Namespace,
		Name:      bsl.Name,
	}

	currentBSL := &velero.BackupStorageLocation{}

	available, err := w.checkBSLStatus(reader, key, currentBSL, bsl.Name)
	if err != nil {
		w.log.V(1).Info("Failed to check BSL status, will retry in next reconcile", "bsl", bsl.Name, "error", err)

		return fmt.Errorf("failed to check BSL status: %w", err)
	}

	if !available {
		w.log.Info("BSL not yet available, will retry in next reconcile", "bsl", bsl.Name,
			"phase", currentBSL.Status.Phase)

		return fmt.Errorf("BSL %s/%s not yet available", bsl.Namespace, bsl.Name)
	}

	w.log.Info("BSL is available, proceeding with backup creation", "bsl", bsl.Name)

	return nil
}

// ensureBSLReadyForPrimaryBackup ensures the BSL is in ReadWrite mode with sync disabled
// before creating a backup on a Primary cluster. When transitioning from Secondary to Primary,
// the BSL starts in ReadOnly mode with sync enabled (for restore). Before the first backup,
// we wait for the final sync to complete (verified by lastSyncTime), then update to ReadWrite/0s.
func (w objectWriter) ensureBSLReadyForPrimaryBackup(
	bsl *velero.BackupStorageLocation,
	loc kubeobjects.StorageLocation,
	labels map[string]string,
) error {
	currentBSL, err := w.getCurrentBSL(bsl)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return w.createBSLForPrimary(bsl, loc, labels)
		}

		return err
	}

	if w.isBSLInPrimaryMode(currentBSL) {
		return nil
	}

	if w.needsToWaitForSync(currentBSL) {
		return w.waitForBSLSync(bsl.Name, currentBSL.Spec.AccessMode)
	}

	return w.updateBSLToPrimaryMode(bsl, loc, labels, currentBSL)
}

func (w objectWriter) getCurrentBSL(bsl *velero.BackupStorageLocation) (*velero.BackupStorageLocation, error) {
	reader, ok := w.Client.(client.Reader)
	if !ok {
		return nil, fmt.Errorf("writer does not implement client.Reader interface")
	}

	key := client.ObjectKey{Namespace: bsl.Namespace, Name: bsl.Name}
	currentBSL := &velero.BackupStorageLocation{}

	if err := reader.Get(w.ctx, key, currentBSL); err != nil {
		return nil, err
	}

	return currentBSL, nil
}

func (w objectWriter) createBSLForPrimary(
	bsl *velero.BackupStorageLocation,
	loc kubeobjects.StorageLocation,
	labels map[string]string,
) error {
	w.log.Info("BSL not found, creating with Primary config", "bsl", bsl.Name)

	return w.bslCreateOrUpdate(loc, labels, bsl)
}

func (w objectWriter) isBSLInPrimaryMode(bsl *velero.BackupStorageLocation) bool {
	if bsl.Spec.AccessMode == velero.BackupStorageLocationAccessModeReadWrite &&
		bsl.Spec.BackupSyncPeriod != nil &&
		bsl.Spec.BackupSyncPeriod.Duration == 0 {
		w.log.V(1).Info("BSL already in Primary mode (ReadWrite, sync disabled)", "bsl", bsl.Name)

		return true
	}

	return false
}

func (w objectWriter) needsToWaitForSync(bsl *velero.BackupStorageLocation) bool {
	needsSync := bsl.Spec.BackupSyncPeriod != nil && bsl.Spec.BackupSyncPeriod.Duration > 0
	if !needsSync {
		return false
	}

	// No lastSyncedTime yet
	if bsl.Status.LastSyncedTime == nil || bsl.Status.LastSyncedTime.IsZero() {
		return true
	}

	// Check if sync happened AFTER we enabled it for this restore
	syncEnabledTimeStr, ok := bsl.Annotations[LastSyncEnabledTimeAnnotation]
	if !ok {
		return false // No tracking annotation, assume old behavior
	}

	syncEnabledTime, err := time.Parse(time.RFC3339, syncEnabledTimeStr)
	if err != nil {
		w.log.Info("Failed to parse sync-enabled-time annotation, waiting for sync to be safe",
			"bsl", bsl.Name,
			"annotation", syncEnabledTimeStr,
			"error", err)

		return true // Parse error, wait to be safe
	}

	// Wait if lastSyncedTime is before we enabled sync
	return bsl.Status.LastSyncedTime.Time.Before(syncEnabledTime)
}

func (w objectWriter) updateBSLToPrimaryMode(
	bsl *velero.BackupStorageLocation,
	loc kubeobjects.StorageLocation,
	labels map[string]string,
	currentBSL *velero.BackupStorageLocation,
) error {
	logArgs := []any{"bsl", bsl.Name}
	if currentBSL.Status.LastSyncedTime != nil {
		logArgs = append(logArgs, "lastSyncedTime", currentBSL.Status.LastSyncedTime.Time)
	}

	w.log.Info("Updating BSL to Primary mode (ReadWrite, sync disabled)", logArgs...)

	return w.bslCreateOrUpdate(loc, labels, bsl)
}

func (w objectWriter) waitForBSLSync(
	bslName string,
	currentAccessMode velero.BackupStorageLocationAccessMode,
) error {
	w.log.Info("Waiting for BSL sync to complete before switching to Primary mode",
		"bsl", bslName,
		"currentAccessMode", currentAccessMode)

	return kubeobjects.RequestProcessingErrorCreate("waiting for BSL sync before Primary backup")
}

// UpdateBSLsToPrimaryBestEffort finds all BSLs matching namespace/labels and promotes to
// Primary mode (ReadWrite, sync disabled) those that pass the same sync-safety check used
// by ensureBSLReadyForPrimaryBackup. BSLs still waiting on a sync are left untouched to
// retry on a later reconcile.
func UpdateBSLsToPrimaryBestEffort(
	ctx context.Context,
	k8sclient client.Client,
	log logr.Logger,
	namespace string,
	labels map[string]string,
) {
	objectWriter{ctx: ctx, Client: k8sclient, log: log}.updateBSLsToPrimaryBestEffort(namespace, labels)
}

func (w objectWriter) updateBSLsToPrimaryBestEffort(namespace string, labels map[string]string) {
	bslList, err := w.listBSLs(namespace, labels)
	if err != nil {
		w.log.Error(err, "Failed to list BSLs for Primary update")

		return
	}

	if len(bslList.Items) == 0 {
		return
	}

	w.log.Info("Attempting to update BSLs to Primary mode (with sync safety checks)",
		"count", len(bslList.Items))

	updatedCount := 0

	for i := range bslList.Items {
		bsl := &bslList.Items[i]

		if w.isBSLInPrimaryMode(bsl) {
			continue
		}

		if w.needsToWaitForSync(bsl) {
			w.log.Info("BSL not yet synced, waiting before promoting to Primary", "bsl", bsl.Name)

			continue
		}

		bsl.Spec.AccessMode = velero.BackupStorageLocationAccessModeReadWrite
		bsl.Spec.BackupSyncPeriod = &metav1.Duration{} // 0s

		if err := w.Client.Update(w.ctx, bsl); err != nil {
			w.log.Error(err, "Failed to update BSL to Primary mode", "bsl", bsl.Name)

			continue
		}

		w.log.Info("Updated BSL to Primary mode", "bsl", bsl.Name)

		updatedCount++
	}

	if updatedCount > 0 {
		w.log.Info("Completed safe BSL updates to Primary mode",
			"updated", updatedCount,
			"total", len(bslList.Items))
	}
}

// UpdateBSLsToReadOnly finds all BSLs matching namespace/labels and updates them to
// ReadOnly mode with sync disabled. This catches BSLs from previous capture cycles,
// recipe groups, and any BSLs that may have been created when this cluster was Primary.
func UpdateBSLsToReadOnly(
	ctx context.Context,
	k8sclient client.Client,
	log logr.Logger,
	namespace string,
	labels map[string]string,
) error {
	w := objectWriter{ctx: ctx, Client: k8sclient, log: log}

	bslList, err := w.listBSLs(namespace, labels)
	if err != nil {
		return err
	}

	if len(bslList.Items) == 0 {
		return nil
	}

	targetAccessMode := velero.BackupStorageLocationAccessModeReadOnly
	targetSyncPeriod := &metav1.Duration{} // 0s

	w.log.Info("Updating existing BSLs to ReadOnly", "count", len(bslList.Items))

	updatedCount := 0

	for i := range bslList.Items {
		bsl := &bslList.Items[i]

		if bsl.Spec.AccessMode == targetAccessMode &&
			bsl.Spec.BackupSyncPeriod != nil &&
			bsl.Spec.BackupSyncPeriod.Duration == targetSyncPeriod.Duration {
			continue
		}

		bsl.Spec.AccessMode = targetAccessMode
		bsl.Spec.BackupSyncPeriod = targetSyncPeriod

		if err := w.Client.Update(w.ctx, bsl); err != nil {
			w.log.Error(err, "Failed to update BSL to ReadOnly mode", "bsl", bsl.Name)

			continue
		}

		w.log.Info("Updated BSL to ReadOnly mode", "bsl", bsl.Name)

		updatedCount++
	}

	if updatedCount > 0 {
		w.log.Info("Completed updating existing BSLs to ReadOnly",
			"updated", updatedCount,
			"total", len(bslList.Items))
	}

	return nil
}

func (w objectWriter) listBSLs(
	namespace string,
	labels map[string]string,
) (*velero.BackupStorageLocationList, error) {
	bslList := &velero.BackupStorageLocationList{}
	listOpts := []client.ListOption{
		client.InNamespace(namespace),
		client.MatchingLabels(labels),
	}

	if err := w.Client.List(w.ctx, bslList, listOpts...); err != nil {
		return nil, fmt.Errorf("failed to list BSLs: %w", err)
	}

	return bslList, nil
}

// CreateOrUpdateBSL creates or updates a single BackupStorageLocation named bslName in
// veleroNS for loc. Used for BSLs managed outside the regular backup/restore request flow,
// e.g. per-capture-group BSLs kept in sync ahead of time on a Secondary cluster.
func CreateOrUpdateBSL(
	ctx context.Context,
	k8sclient client.Client,
	log logr.Logger,
	bslName, veleroNS string,
	loc kubeobjects.StorageLocation,
	labels map[string]string,
) error {
	backupLocation := &velero.BackupStorageLocation{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: veleroNS,
			Name:      bslName,
		},
	}

	w := objectWriter{ctx: ctx, Client: k8sclient, log: log}
	if err := w.bslCreateOrUpdate(loc, labels, backupLocation); err != nil {
		return fmt.Errorf("failed to create/update BSL %s: %w", bslName, err)
	}

	return nil
}
