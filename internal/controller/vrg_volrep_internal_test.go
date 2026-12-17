// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"slices"
	"testing"
	"time"

	volrep "github.com/csi-addons/kubernetes-csi-addons/api/replication.storage/v1alpha1"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	ramendrv1alpha1 "github.com/ramendr/ramen/api/v1alpha1"
	rmnutil "github.com/ramendr/ramen/internal/controller/util"
)

// secondaryRelocateVRG builds a VRGInstance representing a demoted source cluster that has finished
// transitioning to Secondary during a Relocate action (i.e. IsDRActionInProgress() == false), with
// the supplied VolRep-protected PVCs.
func secondaryRelocateVRG(pvcs []corev1.PersistentVolumeClaim) *VRGInstance {
	return &VRGInstance{
		log: logr.Discard(),
		instance: &ramendrv1alpha1.VolumeReplicationGroup{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "vrg",
				Namespace:  "vrg-ns",
				Generation: 1,
			},
			Spec: ramendrv1alpha1.VolumeReplicationGroupSpec{
				ReplicationState: ramendrv1alpha1.Secondary,
				Action:           ramendrv1alpha1.VRGActionRelocate,
			},
			Status: ramendrv1alpha1.VolumeReplicationGroupStatus{
				State:              ramendrv1alpha1.SecondaryState,
				ObservedGeneration: 1,
			},
		},
		volRepPVCs: pvcs,
	}
}

func terminatingPVC(name string) corev1.PersistentVolumeClaim {
	deletedAt := metav1.NewTime(time.Unix(1000, 0))

	return corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         "vrg-ns",
			DeletionTimestamp: &deletedAt,
			Finalizers:        []string{"volumereplicationgroups.ramendr.openshift.io/pvc-vr-protection"},
		},
	}
}

func livePVC(name string) corev1.PersistentVolumeClaim {
	return corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "vrg-ns",
		},
	}
}

type volRepSecondaryConflictCase struct {
	name           string
	pvcs           []corev1.PersistentVolumeClaim
	wantConflict   bool // expected hasConflictingVolRepPVCsOnSecondary() result
	wantCondFalse  bool // whether the aggregated NoClusterDataConflict condition is ConditionFalse
	wantCondReason string
}

func assertVolRepSecondaryConflict(t *testing.T, tc volRepSecondaryConflictCase) {
	t.Helper()

	v := secondaryRelocateVRG(tc.pvcs)

	if got := v.hasConflictingVolRepPVCsOnSecondary(); got != tc.wantConflict {
		t.Errorf("hasConflictingVolRepPVCsOnSecondary() = %v, want %v", got, tc.wantConflict)
	}

	cond := v.aggregateVolRepClusterDataConflictCondition()
	if cond == nil {
		t.Fatal("aggregateVolRepClusterDataConflictCondition() = nil, want a condition")
	}

	wantStatus := metav1.ConditionTrue
	if tc.wantCondFalse {
		wantStatus = metav1.ConditionFalse
	}

	if cond.Status != wantStatus {
		t.Errorf("condition Status = %v, want %v", cond.Status, wantStatus)
	}

	if cond.Reason != tc.wantCondReason {
		t.Errorf("condition Reason = %q, want %q", cond.Reason, tc.wantCondReason)
	}
}

func TestVolRepSecondaryConflict(t *testing.T) {
	t.Parallel()

	tests := []volRepSecondaryConflictCase{
		{
			name:           "only terminating leftovers converge without conflict",
			pvcs:           []corev1.PersistentVolumeClaim{terminatingPVC("pvc-a"), terminatingPVC("pvc-b")},
			wantConflict:   false,
			wantCondFalse:  false,
			wantCondReason: VRGConditionReasonNoConflictDetected,
		},
		{
			name:           "a live PVC is a genuine conflict",
			pvcs:           []corev1.PersistentVolumeClaim{livePVC("pvc-a")},
			wantConflict:   true,
			wantCondFalse:  true,
			wantCondReason: VRGConditionReasonClusterDataConflictSecondary,
		},
		{
			name:           "a live PVC alongside terminating leftovers is reported",
			pvcs:           []corev1.PersistentVolumeClaim{terminatingPVC("pvc-a"), livePVC("pvc-b")},
			wantConflict:   true,
			wantCondFalse:  true,
			wantCondReason: VRGConditionReasonClusterDataConflictSecondary,
		},
		{
			name:           "no PVCs, no conflict",
			pvcs:           nil,
			wantConflict:   false,
			wantCondFalse:  false,
			wantCondReason: VRGConditionReasonNoConflictDetected,
		},
	}

	for _, tt := range tests {
		tt := tt

		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assertVolRepSecondaryConflict(t, tt)
		})
	}
}

// TestVolRepSecondaryConflictSuppressedWhileDRActionInProgress ensures the conflict is never raised
// while the DR action is still transitioning, regardless of PVC deletion state.
func TestVolRepSecondaryConflictSuppressedWhileDRActionInProgress(t *testing.T) {
	t.Parallel()

	// A live PVC would normally be a conflict, but the VRG has not finished transitioning to
	// Secondary (Status.State is Unknown), so IsDRActionInProgress() == true.
	v := secondaryRelocateVRG([]corev1.PersistentVolumeClaim{livePVC("pvc-a")})
	v.instance.Status.State = ramendrv1alpha1.UnknownState

	if !v.IsDRActionInProgress() {
		t.Fatal("expected IsDRActionInProgress() == true for a VRG still transitioning to Secondary")
	}

	if cond := v.validateSecondaryPVCConflictForVolRep(); cond != nil {
		t.Errorf("validateSecondaryPVCConflictForVolRep() = %+v, want nil while DR action is in progress", cond)
	}
}

func TestAggregateVolRepReplicationHealthyCondition(t *testing.T) {
	t.Parallel()

	vrg := &VRGInstance{instance: &ramendrv1alpha1.VolumeReplicationGroup{
		ObjectMeta: metav1.ObjectMeta{Generation: 1},
		Status: ramendrv1alpha1.VolumeReplicationGroupStatus{
			ProtectedPVCs: []ramendrv1alpha1.ProtectedPVC{{
				Name: "pvc-a",
				Conditions: []metav1.Condition{{
					Type:               VRGConditionTypeReplicationHealthy,
					Status:             metav1.ConditionFalse,
					Reason:             VRGConditionReasonError,
					ObservedGeneration: 1,
				}},
			}},
		},
	}}

	cond := vrg.aggregateVolRepReplicationHealthyCondition()
	if cond == nil || cond.Status != metav1.ConditionFalse {
		t.Fatalf("got %+v, want False", cond)
	}
}

func TestUpdateDRPCReplicationHealthyCondition(t *testing.T) {
	t.Parallel()

	drpc := &ramendrv1alpha1.DRPlacementControl{ObjectMeta: metav1.ObjectMeta{Generation: 1}}
	vrg := &ramendrv1alpha1.VolumeReplicationGroup{
		ObjectMeta: metav1.ObjectMeta{Generation: 1},
		Status: ramendrv1alpha1.VolumeReplicationGroupStatus{
			Conditions: []metav1.Condition{{
				Type:               VRGConditionTypeReplicationHealthy,
				Status:             metav1.ConditionFalse,
				Reason:             VRGConditionReasonError,
				ObservedGeneration: 1,
			}},
		},
	}

	updateDRPCReplicationHealthyCondition(drpc, vrg)

	if cond := meta.FindStatusCondition(drpc.Status.Conditions, ramendrv1alpha1.ConditionReplicationHealthy); cond == nil {
		t.Fatal("ReplicationHealthy missing")
	}

	updateDRPCReplicationHealthyCondition(drpc, &ramendrv1alpha1.VolumeReplicationGroup{})

	if cond := meta.FindStatusCondition(drpc.Status.Conditions, ramendrv1alpha1.ConditionReplicationHealthy); cond != nil {
		t.Errorf("ReplicationHealthy = %+v, want absent", cond)
	}
}

// existingPV builds a PV, as found on the cluster, left behind by a deleted claim.
func existingPV(phase corev1.PersistentVolumePhase, claimRef *corev1.ObjectReference) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-a"},
		Spec: corev1.PersistentVolumeSpec{
			StorageClassName:              "sc",
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimRetain,
			ClaimRef:                      claimRef,
		},
		Status: corev1.PersistentVolumeStatus{Phase: phase},
	}
}

func staleClaimRef() *corev1.ObjectReference {
	return &corev1.ObjectReference{
		Kind:            "PersistentVolumeClaim",
		APIVersion:      "v1",
		Namespace:       "vrg-ns",
		Name:            "pvc-a",
		UID:             "stale-uid",
		ResourceVersion: "12345",
	}
}

// asyncRestoreVRG builds a VRGInstance for an async VRG restoring PVs, backed by a fake client
// holding the supplied existing PV.
func asyncRestoreVRG(t *testing.T, pv *corev1.PersistentVolume) *VRGInstance {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	return &VRGInstance{
		reconciler: &VolumeReplicationGroupReconciler{
			Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(pv).Build(),
		},
		ctx: context.TODO(),
		log: logr.Discard(),
		instance: &ramendrv1alpha1.VolumeReplicationGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "vrg", Namespace: "vrg-ns"},
			Spec: ramendrv1alpha1.VolumeReplicationGroupSpec{
				ReplicationState: ramendrv1alpha1.Primary,
				Async:            &ramendrv1alpha1.VRGAsyncSpec{},
			},
		},
	}
}

func assertPVAdopted(t *testing.T, claimRef *corev1.ObjectReference) {
	t.Helper()

	v := asyncRestoreVRG(t, existingPV(corev1.VolumeReleased, claimRef))

	// The backed up PV references the claim being restored.
	if err := v.validateExistingPV(existingPV(corev1.VolumeReleased, staleClaimRef())); err != nil {
		t.Fatalf("validateExistingPV() = %v, want nil", err)
	}

	got := &corev1.PersistentVolume{}
	if err := v.reconciler.Get(context.TODO(), types.NamespacedName{Name: "pv-a"}, got); err != nil {
		t.Fatalf("Get PV: %v", err)
	}

	if got.Annotations[RestoreAnnotation] != RestoredByRamen {
		t.Errorf("annotation %s = %q, want %q", RestoreAnnotation, got.Annotations[RestoreAnnotation], RestoredByRamen)
	}

	if claimRef == nil {
		if got.Spec.ClaimRef != nil {
			t.Errorf("ClaimRef = %+v, want nil", got.Spec.ClaimRef)
		}

		return
	}

	// UID, ResourceVersion and APIVersion are cleared so the PV can bind to the restored claim.
	want := corev1.ObjectReference{Kind: "PersistentVolumeClaim", Namespace: "vrg-ns", Name: "pvc-a"}
	if got.Spec.ClaimRef == nil || *got.Spec.ClaimRef != want {
		t.Errorf("ClaimRef = %+v, want %+v", got.Spec.ClaimRef, want)
	}
}

func TestValidateExistingPVAdoptsReleasedPV(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		claimRef *corev1.ObjectReference
	}{
		{name: "stale claimRef is cleared for rebinding", claimRef: staleClaimRef()},
		{name: "nil claimRef", claimRef: nil},
	}

	for _, tt := range tests {
		tt := tt

		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assertPVAdopted(t, tt.claimRef)
		})
	}
}

// TestValidateExistingPVDoesNotAdoptAvailablePV ensures only Released PVs are adopted; an unbound PV
// in any other phase that was not restored by Ramen is still rejected.
func TestValidateExistingPVDoesNotAdoptAvailablePV(t *testing.T) {
	t.Parallel()

	v := asyncRestoreVRG(t, existingPV(corev1.VolumeAvailable, staleClaimRef()))

	if err := v.validateExistingPV(existingPV(corev1.VolumeAvailable, staleClaimRef())); err == nil {
		t.Fatal("validateExistingPV() = nil, want error for unannotated Available PV")
	}

	got := &corev1.PersistentVolume{}
	if err := v.reconciler.Get(context.TODO(), types.NamespacedName{Name: "pv-a"}, got); err != nil {
		t.Fatalf("Get PV: %v", err)
	}

	if _, ok := got.Annotations[RestoreAnnotation]; ok {
		t.Errorf("annotation %s set on PV that should not be adopted", RestoreAnnotation)
	}

	if got.Spec.ClaimRef.UID != "stale-uid" {
		t.Errorf("ClaimRef.UID = %q, want unchanged %q", got.Spec.ClaimRef.UID, "stale-uid")
	}
}

const (
	resyncTestVRGeneration = 2
	resyncTestVGRCName     = "vgrc-resync"
)

func resyncTestCondition(conditionType string, status metav1.ConditionStatus, generation int64) metav1.Condition {
	return metav1.Condition{
		Type:               conditionType,
		Status:             status,
		ObservedGeneration: generation,
		Reason:             "Test",
		LastTransitionTime: metav1.Now(),
	}
}

func notReplicatingConditions(generation int64) []metav1.Condition {
	return []metav1.Condition{
		resyncTestCondition(volrep.ConditionValidated, metav1.ConditionTrue, generation),
		resyncTestCondition(volrep.ConditionCompleted, metav1.ConditionTrue, generation),
		resyncTestCondition(volrep.ConditionReplicating, metav1.ConditionFalse, generation),
	}
}

func replicatingConditions() []metav1.Condition {
	return []metav1.Condition{
		resyncTestCondition(volrep.ConditionValidated, metav1.ConditionTrue, resyncTestVRGeneration),
		resyncTestCondition(volrep.ConditionCompleted, metav1.ConditionTrue, resyncTestVRGeneration),
		resyncTestCondition(volrep.ConditionReplicating, metav1.ConditionTrue, resyncTestVRGeneration),
	}
}

func resyncingConditions() []metav1.Condition {
	return []metav1.Condition{
		resyncTestCondition(volrep.ConditionCompleted, metav1.ConditionTrue, resyncTestVRGeneration),
		resyncTestCondition(volrep.ConditionDegraded, metav1.ConditionTrue, resyncTestVRGeneration),
		resyncTestCondition(volrep.ConditionResyncing, metav1.ConditionTrue, resyncTestVRGeneration),
	}
}

func resyncCompletedConditions() []metav1.Condition {
	return []metav1.Condition{
		resyncTestCondition(volrep.ConditionCompleted, metav1.ConditionTrue, resyncTestVRGeneration),
		resyncTestCondition(volrep.ConditionDegraded, metav1.ConditionFalse, resyncTestVRGeneration),
		resyncTestCondition(volrep.ConditionResyncing, metav1.ConditionFalse, resyncTestVRGeneration),
	}
}

func promotedConditions() []metav1.Condition {
	return []metav1.Condition{
		resyncTestCondition(volrep.ConditionCompleted, metav1.ConditionTrue, resyncTestVRGeneration),
		resyncTestCondition(volrep.ConditionDegraded, metav1.ConditionFalse, resyncTestVRGeneration),
		resyncTestCondition(volrep.ConditionResyncing, metav1.ConditionFalse, resyncTestVRGeneration),
		resyncTestCondition(volrep.ConditionReplicating, metav1.ConditionFalse, resyncTestVRGeneration),
	}
}

func resyncTestVR(state volrep.ReplicationState, conditions []metav1.Condition) *volrep.VolumeReplication {
	return &volrep.VolumeReplication{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "pvc-a",
			Namespace:  "vrg-ns",
			Generation: resyncTestVRGeneration,
		},
		Spec: volrep.VolumeReplicationSpec{
			ReplicationState: state,
		},
		Status: volrep.VolumeReplicationStatus{
			ObservedGeneration: resyncTestVRGeneration,
			Conditions:         conditions,
		},
	}
}

// resyncTestVGR returns a VGR in the given state, whose status conditions are all stamped with the VGR
// generation, as csi-addons does when copying the status from the backing VR.
func resyncTestVGR(state volrep.ReplicationState, vrName string, conditions []metav1.Condition,
) *volrep.VolumeGroupReplication {
	vgrConditions := make([]metav1.Condition, len(conditions))
	for i := range conditions {
		vgrConditions[i] = conditions[i]
		vgrConditions[i].ObservedGeneration = resyncTestVRGeneration
	}

	return &volrep.VolumeGroupReplication{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "vgr-a",
			Namespace:  "vrg-ns",
			Generation: resyncTestVRGeneration,
		},
		Spec: volrep.VolumeGroupReplicationSpec{
			ReplicationState:                state,
			VolumeReplicationName:           vrName,
			VolumeGroupReplicationClassName: resyncTestVGRCName,
		},
		Status: volrep.VolumeGroupReplicationStatus{
			VolumeReplicationStatus: volrep.VolumeReplicationStatus{
				ObservedGeneration: resyncTestVRGeneration,
				Conditions:         vgrConditions,
			},
			PersistentVolumeClaimsRefList: []corev1.LocalObjectReference{{Name: "pvc-a"}},
		},
	}
}

func resyncTestVGRC(labeled bool) *volrep.VolumeGroupReplicationClass {
	vgrc := &volrep.VolumeGroupReplicationClass{
		ObjectMeta: metav1.ObjectMeta{Name: resyncTestVGRCName},
		Spec: volrep.VolumeGroupReplicationClassSpec{
			Provisioner: "test.provisioner",
		},
	}
	if labeled {
		vgrc.SetLabels(map[string]string{ResyncOnPrimaryLabel: "true"})
	}

	return vgrc
}

// resyncTestVRGInstanceWithObjects builds a primary async VRGInstance backed by a fake client holding the
// supplied objects.
func resyncTestVRGInstanceWithObjects(t *testing.T, deleted bool, objs ...client.Object) *VRGInstance {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	if err := volrep.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	vrg := &ramendrv1alpha1.VolumeReplicationGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "vrg", Namespace: "vrg-ns", Generation: 1},
		Spec: ramendrv1alpha1.VolumeReplicationGroupSpec{
			ReplicationState: ramendrv1alpha1.Primary,
			Async:            &ramendrv1alpha1.VRGAsyncSpec{},
		},
	}

	if deleted {
		deletedAt := metav1.NewTime(time.Unix(1000, 0))
		vrg.SetDeletionTimestamp(&deletedAt)
	}

	return &VRGInstance{
		reconciler: &VolumeReplicationGroupReconciler{
			Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build(),
		},
		ctx:              context.TODO(),
		log:              logr.Discard(),
		instance:         vrg,
		grpReplClassList: &volrep.VolumeGroupReplicationClassList{},
	}
}

type resyncOnPrimaryVRCase struct {
	name       string
	vrState    volrep.ReplicationState
	conditions []metav1.Condition
	wantState  volrep.ReplicationState
	wantReady  bool
}

func assertResyncOnPrimaryVR(t *testing.T, tc resyncOnPrimaryVRCase) {
	t.Helper()

	v := resyncTestVRGInstanceWithObjects(t, false, resyncTestVR(tc.vrState, tc.conditions))
	pvc := livePVC("pvc-a")

	volRep := &volrep.VolumeReplication{}
	if err := v.reconciler.Get(v.ctx, types.NamespacedName{Name: "pvc-a", Namespace: "vrg-ns"}, volRep); err != nil {
		t.Fatalf("Get VR: %v", err)
	}

	_, ready, err := v.updateVR(&pvc, volRep, volrep.Primary, logr.Discard())
	if err != nil {
		t.Fatalf("updateVR() error = %v", err)
	}

	if ready != tc.wantReady {
		t.Errorf("updateVR() ready = %v, want %v", ready, tc.wantReady)
	}

	got := &volrep.VolumeReplication{}
	if err := v.reconciler.Get(v.ctx, types.NamespacedName{Name: "pvc-a", Namespace: "vrg-ns"}, got); err != nil {
		t.Fatalf("Get VR: %v", err)
	}

	if got.Spec.ReplicationState != tc.wantState {
		t.Errorf("VR replicationState = %q, want %q", got.Spec.ReplicationState, tc.wantState)
	}
}

// TestResyncOnPrimaryVR confirms the VR-only path does not enter Spec=Resync (unsupported; VGRC-only).
func TestResyncOnPrimaryVR(t *testing.T) {
	t.Parallel()

	tests := []resyncOnPrimaryVRCase{
		{
			name: "not replicating, stays primary", vrState: volrep.Primary,
			conditions: notReplicatingConditions(resyncTestVRGeneration), wantState: volrep.Primary, wantReady: true,
		},
		{
			name: "existing Resync Spec forced back to Primary (VR path unsupported)", vrState: volrep.Resync,
			conditions: resyncingConditions(), wantState: volrep.Primary,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assertResyncOnPrimaryVR(t, tt)
		})
	}
}

type resyncOnPrimaryVGRCase struct {
	name         string
	vgrcLabeled  bool
	global       bool
	deleted      bool
	vgrState     volrep.ReplicationState
	vrName       string
	vrState      volrep.ReplicationState
	vrConditions []metav1.Condition
	wantState    volrep.ReplicationState
}

func assertResyncOnPrimaryVGR(t *testing.T, tc resyncOnPrimaryVGRCase) {
	t.Helper()

	vgr := resyncTestVGR(tc.vgrState, tc.vrName, tc.vrConditions)
	objs := []client.Object{vgr, resyncTestVR(tc.vrState, tc.vrConditions), resyncTestVGRC(tc.vgrcLabeled)}
	v := resyncTestVRGInstanceWithObjects(t, tc.deleted, objs...)

	if tc.global {
		v.instance.SetLabels(map[string]string{GlobalVGRLabel: "global-id"})
	}

	pvc := livePVC("pvc-a")
	key := types.NamespacedName{Name: "vgr-a", Namespace: "vrg-ns"}

	volGroupRep := &volrep.VolumeGroupReplication{}
	if err := v.reconciler.Get(v.ctx, key, volGroupRep); err != nil {
		t.Fatalf("Get VGR: %v", err)
	}

	if _, _, err := v.updateVGR([]*corev1.PersistentVolumeClaim{&pvc}, volGroupRep, volrep.Primary,
		logr.Discard()); err != nil {
		t.Fatalf("updateVGR() error = %v", err)
	}

	got := &volrep.VolumeGroupReplication{}
	if err := v.reconciler.Get(v.ctx, key, got); err != nil {
		t.Fatalf("Get VGR: %v", err)
	}

	if got.Spec.ReplicationState != tc.wantState {
		t.Errorf("VGR replicationState = %q, want %q", got.Spec.ReplicationState, tc.wantState)
	}
}

func TestResyncOnPrimaryVGR(t *testing.T) {
	t.Parallel()

	tests := []resyncOnPrimaryVGRCase{
		{
			name: "no VGRC label, not replicating, stays primary", vgrState: volrep.Primary, vrName: "pvc-a",
			vrState: volrep.Primary, vrConditions: promotedConditions(), wantState: volrep.Primary,
		},
		{
			name: "VGRC labeled, not replicating, moves to resync", vgrcLabeled: true, vgrState: volrep.Primary,
			vrName: "pvc-a", vrState: volrep.Primary, vrConditions: promotedConditions(), wantState: volrep.Resync,
		},
		{
			name: "VGRC labeled, replicating, stays primary", vgrcLabeled: true, vgrState: volrep.Primary,
			vrName: "pvc-a", vrState: volrep.Primary, vrConditions: replicatingConditions(), wantState: volrep.Primary,
		},
		{
			name: "VGRC labeled, global VGR, not replicating, stays primary", vgrcLabeled: true, global: true,
			vgrState: volrep.Primary, vrName: "pvc-a", vrState: volrep.Primary, vrConditions: promotedConditions(),
			wantState: volrep.Primary,
		},
		{
			name: "VGRC labeled, backing VR not yet known, stays primary", vgrcLabeled: true, vgrState: volrep.Primary,
			vrState: volrep.Primary, vrConditions: promotedConditions(), wantState: volrep.Primary,
		},
		{
			name: "VGRC labeled, resync not yet propagated to backing VR, stays resync", vgrcLabeled: true,
			vgrState: volrep.Resync, vrName: "pvc-a", vrState: volrep.Primary, vrConditions: promotedConditions(),
			wantState: volrep.Resync,
		},
		{
			name: "VGRC labeled, resync in progress, stays resync", vgrcLabeled: true, vgrState: volrep.Resync,
			vrName: "pvc-a", vrState: volrep.Resync, vrConditions: resyncingConditions(), wantState: volrep.Resync,
		},
		{
			name: "VGRC labeled, resync completed, returns to primary", vgrcLabeled: true, vgrState: volrep.Resync,
			vrName: "pvc-a", vrState: volrep.Resync, vrConditions: resyncCompletedConditions(),
			wantState: volrep.Primary,
		},
		{
			name: "VGRC label removed, resync in progress, returns to primary", vgrState: volrep.Resync,
			vrName: "pvc-a", vrState: volrep.Resync, vrConditions: resyncingConditions(), wantState: volrep.Primary,
		},
		{
			name: "VGRC labeled, VRG deleted, resync in progress, returns to primary", vgrcLabeled: true, deleted: true,
			vgrState: volrep.Resync, vrName: "pvc-a", vrState: volrep.Resync, vrConditions: resyncingConditions(),
			wantState: volrep.Primary,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assertResyncOnPrimaryVGR(t, tt)
		})
	}
}

// assertResyncOnPrimaryConditions checks PVC and VRG conditions while a primary VGR is resyncing.
// DataReady stays True so kube objects can be restored. DataProtected and ReplicationHealthy stay False.
func assertResyncOnPrimaryConditions(t *testing.T, vgrState, vrState volrep.ReplicationState,
	conditions []metav1.Condition,
) {
	t.Helper()

	v := resyncTestVRGInstanceWithObjects(t, false,
		resyncTestVGR(vgrState, "pvc-a", conditions),
		resyncTestVR(vrState, conditions),
		resyncTestVGRC(true))
	pvc := livePVC("pvc-a")
	key := types.NamespacedName{Name: "vgr-a", Namespace: "vrg-ns"}

	volGroupRep := &volrep.VolumeGroupReplication{}
	if err := v.reconciler.Get(v.ctx, key, volGroupRep); err != nil {
		t.Fatalf("Get VGR: %v", err)
	}

	if _, _, err := v.updateVGR([]*corev1.PersistentVolumeClaim{&pvc}, volGroupRep, volrep.Primary,
		logr.Discard()); err != nil {
		t.Fatalf("updateVGR() error = %v", err)
	}

	got := &volrep.VolumeGroupReplication{}
	if err := v.reconciler.Get(v.ctx, key, got); err != nil {
		t.Fatalf("Get VGR: %v", err)
	}

	if got.Spec.ReplicationState != volrep.Resync {
		t.Fatalf("VGR replicationState = %q, want %q", got.Spec.ReplicationState, volrep.Resync)
	}

	protectedPVC := v.findProtectedPVC(pvc.Namespace, pvc.Name)
	if protectedPVC == nil {
		t.Fatal("protected PVC not found")
	}

	assertCondition(t, protectedPVC.Conditions, VRGConditionTypeDataReady, metav1.ConditionTrue, VRGConditionReasonReady)
	assertCondition(t, protectedPVC.Conditions, VRGConditionTypeDataProtected, metav1.ConditionFalse, "")
	assertCondition(t, protectedPVC.Conditions, VRGConditionTypeReplicationHealthy, metav1.ConditionFalse, "")

	v.volRepPVCs = []corev1.PersistentVolumeClaim{pvc}

	vrgDataReady := v.aggregateVolRepDataReadyCondition()
	if vrgDataReady == nil {
		t.Fatal("aggregateVolRepDataReadyCondition() = nil")
	}

	if vrgDataReady.Status != metav1.ConditionTrue || vrgDataReady.Reason != VRGConditionReasonReady {
		t.Errorf("VRG DataReady = %s/%s, want True/%s", vrgDataReady.Status, vrgDataReady.Reason, VRGConditionReasonReady)
	}
}

func assertCondition(t *testing.T, conditions []metav1.Condition, conditionType string,
	status metav1.ConditionStatus, reason string,
) {
	t.Helper()

	got := rmnutil.FindCondition(conditions, conditionType)
	if got == nil {
		t.Fatalf("condition %s not found", conditionType)
	}

	if got.Status != status {
		t.Errorf("condition %s status = %s, want %s", conditionType, got.Status, status)
	}

	if reason != "" && got.Reason != reason {
		t.Errorf("condition %s reason = %s, want %s", conditionType, got.Reason, reason)
	}
}

func TestResyncOnPrimaryVGRConditions(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		vgrState   volrep.ReplicationState
		vrState    volrep.ReplicationState
		conditions []metav1.Condition
	}{
		{
			name: "DataReady when moved from primary to resync", vgrState: volrep.Primary,
			vrState: volrep.Primary, conditions: promotedConditions(),
		},
		{
			name: "DataReady while resync is in progress", vgrState: volrep.Resync,
			vrState: volrep.Resync, conditions: resyncingConditions(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assertResyncOnPrimaryConditions(t, tt.vgrState, tt.vrState, tt.conditions)
		})
	}
}

// membershipTestVGR returns a VGR whose Completed condition is true and whose status lists only the
// given PVC names, as csi-addons does after it removed PVCs from the group.
func membershipTestVGR(listed ...string) *volrep.VolumeGroupReplication {
	vgr := resyncTestVGR(volrep.Primary, "pvc-a", promotedConditions())
	vgr.Status.PersistentVolumeClaimsRefList = nil

	for _, name := range listed {
		vgr.Status.PersistentVolumeClaimsRefList = append(vgr.Status.PersistentVolumeClaimsRefList,
			corev1.LocalObjectReference{Name: name})
	}

	return vgr
}

type vgrMembershipCase struct {
	name         string
	vgr          *volrep.VolumeGroupReplication
	pvcs         []corev1.PersistentVolumeClaim
	external     bool
	global       bool
	wantRequeue  bool
	wantReady    bool
	wantNotReady []string
	wantReadyPVC []string
}

func assertVGRNotReadyPVC(t *testing.T, v *VRGInstance, name string) {
	t.Helper()

	protected := v.findProtectedPVC("vrg-ns", name)
	if protected == nil {
		t.Fatalf("protected PVC %s not found", name)
	}

	assertCondition(t, protected.Conditions, VRGConditionTypeDataReady, metav1.ConditionFalse,
		VRGConditionReasonProgressing)
	assertCondition(t, protected.Conditions, VRGConditionTypeDataProtected, metav1.ConditionFalse,
		VRGConditionReasonProgressing)

	if protected.LastSyncTime != nil {
		t.Errorf("PVC %s LastSyncTime = %v, want nil", name, protected.LastSyncTime)
	}
}

func assertVGRReadyPVC(t *testing.T, v *VRGInstance, name string) {
	t.Helper()

	protected := v.findProtectedPVC("vrg-ns", name)
	if protected == nil {
		t.Fatalf("protected PVC %s not found", name)
	}

	assertCondition(t, protected.Conditions, VRGConditionTypeDataReady, metav1.ConditionTrue,
		VRGConditionReasonReady)
}

// assertVRGDataProtectedAggregateFalse checks that the VRG level DataProtected is not reported True while a PVC
// is Progressing, even though the other PVCs of the group are not.
func assertVRGDataProtectedAggregateFalse(t *testing.T, v *VRGInstance, pvcs []*corev1.PersistentVolumeClaim) {
	t.Helper()

	for _, pvc := range pvcs {
		v.volRepPVCs = append(v.volRepPVCs, *pvc)
	}

	cond := v.aggregateVolRepDataProtectedCondition()
	if cond == nil {
		t.Fatal("aggregateVolRepDataProtectedCondition() = nil")
	}

	if cond.Status != metav1.ConditionFalse {
		t.Errorf("VRG DataProtected = %s/%s, want False", cond.Status, cond.Reason)
	}
}

func assertVGRMembership(t *testing.T, tc vgrMembershipCase) {
	t.Helper()

	tc.vgr.Spec.External = tc.external
	v := resyncTestVRGInstanceWithObjects(t, false, tc.vgr)

	if tc.global {
		v.instance.SetLabels(map[string]string{GlobalVGRLabel: "global-id"})
	}

	pvcs := make([]*corev1.PersistentVolumeClaim, len(tc.pvcs))
	for i := range tc.pvcs {
		pvcs[i] = &tc.pvcs[i]
	}

	requeue, ready := v.checkVGRStatusAndMembership(pvcs, tc.vgr)
	if requeue != tc.wantRequeue || ready != tc.wantReady {
		t.Fatalf("checkVGRStatusAndMembership() = (%v, %v), want (%v, %v)",
			requeue, ready, tc.wantRequeue, tc.wantReady)
	}

	for _, name := range tc.wantNotReady {
		assertVGRNotReadyPVC(t, v, name)
	}

	if len(tc.wantNotReady) > 0 {
		assertVRGDataProtectedAggregateFalse(t, v, pvcs)
	}

	for _, name := range tc.wantReadyPVC {
		assertVGRReadyPVC(t, v, name)
	}
}

func TestVGRMembershipGate(t *testing.T) {
	t.Parallel()

	tests := []vgrMembershipCase{
		{
			name:         "all PVCs listed are ready",
			vgr:          membershipTestVGR("pvc-a", "pvc-b"),
			pvcs:         []corev1.PersistentVolumeClaim{livePVC("pvc-a"), livePVC("pvc-b")},
			wantReady:    true,
			wantReadyPVC: []string{"pvc-a", "pvc-b"},
		},
		{
			name:         "completed VGR with unlisted PVCs does not report them protected",
			vgr:          membershipTestVGR("pvc-a"),
			pvcs:         []corev1.PersistentVolumeClaim{livePVC("pvc-a"), livePVC("pvc-b"), livePVC("pvc-c")},
			wantRequeue:  true,
			wantNotReady: []string{"pvc-b", "pvc-c"},
			wantReadyPVC: []string{"pvc-a"},
		},
		{
			name:         "terminating PVC dropped from the group is not gated",
			vgr:          membershipTestVGR("pvc-a"),
			pvcs:         []corev1.PersistentVolumeClaim{livePVC("pvc-a"), terminatingPVC("pvc-b")},
			wantReady:    true,
			wantReadyPVC: []string{"pvc-a", "pvc-b"},
		},
		{
			name:         "external VGR list is not authoritative",
			vgr:          membershipTestVGR(),
			pvcs:         []corev1.PersistentVolumeClaim{livePVC("pvc-a")},
			external:     true,
			wantReady:    true,
			wantReadyPVC: []string{"pvc-a"},
		},
		{
			name:         "global VGR list is not authoritative",
			vgr:          membershipTestVGR(),
			pvcs:         []corev1.PersistentVolumeClaim{livePVC("pvc-a")},
			global:       true,
			wantReady:    true,
			wantReadyPVC: []string{"pvc-a"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assertVGRMembership(t, tt)
		})
	}
}

type vgrcHandlesCase struct {
	name        string
	handles     []string
	mappings    []volrep.PersistentVolumeMapping
	wantHandles []string
	wantErr     bool
}

func vgrcHandleMapping(source, destination string) volrep.PersistentVolumeMapping {
	return volrep.PersistentVolumeMapping{
		Name:                    "pv-" + source,
		VolumeHandle:            source,
		DestinationVolumeHandle: destination,
	}
}

func assertVGRCVolumeHandles(t *testing.T, tc vgrcHandlesCase) {
	t.Helper()

	vgrc := &volrep.VolumeGroupReplicationContent{
		ObjectMeta: metav1.ObjectMeta{Name: "vgrc"},
		Spec: volrep.VolumeGroupReplicationContentSpec{
			Source: volrep.VolumeGroupReplicationContentSource{
				VolumeHandles: append([]string{}, tc.handles...),
			},
		},
		Status: volrep.VolumeGroupReplicationContentStatus{PersistentVolumeMappingList: tc.mappings},
	}

	v := &VRGInstance{log: logr.Discard()}

	err := v.updateVGRCVolumeHandlesForRestore(vgrc)
	if (err != nil) != tc.wantErr {
		t.Fatalf("updateVGRCVolumeHandlesForRestore() error = %v, wantErr %v", err, tc.wantErr)
	}

	if tc.wantErr {
		return
	}

	if !slices.Equal(vgrc.Spec.Source.VolumeHandles, tc.wantHandles) {
		t.Errorf("handles = %v, want %v", vgrc.Spec.Source.VolumeHandles, tc.wantHandles)
	}
}

func TestUpdateVGRCVolumeHandlesForRestore(t *testing.T) {
	t.Parallel()

	tests := []vgrcHandlesCase{
		{
			name:        "all handles resolved are rewritten",
			handles:     []string{"s1", "s2"},
			mappings:    []volrep.PersistentVolumeMapping{vgrcHandleMapping("s1", "d1"), vgrcHandleMapping("s2", "d2")},
			wantHandles: []string{"d1", "d2"},
		},
		{
			name:        "driver without destination info keeps source handles",
			handles:     []string{"s1", "s2"},
			mappings:    []volrep.PersistentVolumeMapping{vgrcHandleMapping("s1", ""), vgrcHandleMapping("s2", "")},
			wantHandles: []string{"s1", "s2"},
		},
		{
			name:        "no mappings keeps source handles",
			handles:     []string{"s1"},
			wantHandles: []string{"s1"},
		},
		{
			name:     "a source handle with no destination fails the restore",
			handles:  []string{"s1", "s2"},
			mappings: []volrep.PersistentVolumeMapping{vgrcHandleMapping("s1", "d1"), vgrcHandleMapping("s2", "")},
			wantErr:  true,
		},
		{
			name:     "a source handle with no mapping fails the restore",
			handles:  []string{"s1", "s2"},
			mappings: []volrep.PersistentVolumeMapping{vgrcHandleMapping("s1", "d1")},
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assertVGRCVolumeHandles(t, tt)
		})
	}
}

func TestVGRDestinationInfoPending(t *testing.T) {
	t.Parallel()

	withCondition := membershipTestVGR()
	withCondition.Status.Conditions = []metav1.Condition{
		resyncTestCondition(VRGConditionTypeDestinationInfoAvailable, metav1.ConditionTrue, resyncTestVRGeneration),
	}

	external := membershipTestVGR()
	external.Spec.External = true
	external.Spec.VolumeReplicationName = ""

	// csi-addons lists the PVCs before the VGRC has a group handle, and sets the VR name only after it.
	grouping := membershipTestVGR("pvc-a")
	grouping.Spec.VolumeReplicationName = ""

	notReconciled := membershipTestVGR()
	notReconciled.Spec.VolumeReplicationName = ""

	tests := []struct {
		name    string
		vgr     *volrep.VolumeGroupReplication
		wantErr bool
	}{
		{name: "not yet reconciled by csi-addons", vgr: notReconciled, wantErr: true},
		{name: "claims listed but still grouping", vgr: grouping, wantErr: true},
		{name: "grouped, driver reports no destination info", vgr: membershipTestVGR("pvc-a")},
		{name: "destination info condition present", vgr: withCondition},
		{name: "external VGR is never pending", vgr: external},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if err := vgrDestinationInfoPending(tt.vgr); (err != nil) != tt.wantErr {
				t.Errorf("vgrDestinationInfoPending() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// TestAggregateDataProtectedProgressingPVC checks that a PVC whose DataProtected reason is Progressing, such
// as one that csi-addons has not listed in the volume group, never leaves the VRG reported as protected.
func TestAggregateDataProtectedProgressingPVC(t *testing.T) {
	t.Parallel()

	v := secondaryRelocateVRG([]corev1.PersistentVolumeClaim{livePVC("pvc-a")})
	v.instance.Spec.ReplicationState = ramendrv1alpha1.Primary
	v.instance.Spec.Action = ""

	v.updatePVCDataProtectedCondition("vrg-ns", "pvc-a", VRGConditionReasonProgressing, "not in volume group")

	cond := v.aggregateVolRepDataProtectedCondition()
	if cond == nil {
		t.Fatal("aggregateVolRepDataProtectedCondition() = nil")
	}

	if cond.Status != metav1.ConditionFalse || cond.Reason == VRGConditionReasonReplicating {
		t.Errorf("VRG DataProtected = %s/%s, want False and not Replicating", cond.Status, cond.Reason)
	}

	pvcCond := rmnutil.FindCondition(v.findProtectedPVC("vrg-ns", "pvc-a").Conditions, VRGConditionTypeDataProtected)
	if pvcCond == nil || pvcCond.Status != metav1.ConditionFalse || pvcCond.Reason != VRGConditionReasonProgressing {
		t.Errorf("PVC DataProtected = %+v, want False/%s", pvcCond, VRGConditionReasonProgressing)
	}
}
