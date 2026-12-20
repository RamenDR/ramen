// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ocmworkv1 "open-cluster-management.io/api/work/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	rmn "github.com/ramendr/ramen/api/v1alpha1"
	rmnutil "github.com/ramendr/ramen/internal/controller/util"
)

const (
	ownershipTestCluster      = "east"
	ownershipTestDRPCName     = "app"
	ownershipTestVRGNamespace = "app-ns"
)

func ownershipTestDRPC(namespace string) *rmn.DRPlacementControl {
	return &rmn.DRPlacementControl{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ownershipTestDRPCName,
			Namespace: namespace,
			UID:       types.UID(namespace + "-uid"),
		},
	}
}

func drpcOwnerAnnotations(drpc *rmn.DRPlacementControl) map[string]string {
	return map[string]string{
		DRPCNameAnnotation:      drpc.Name,
		DRPCNamespaceAnnotation: drpc.Namespace,
	}
}

func ownershipTestMWUtil(t *testing.T) rmnutil.MWUtil {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := ocmworkv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	c := fake.NewClientBuilder().WithScheme(scheme).Build()

	return rmnutil.MWUtil{
		Client:          c,
		APIReader:       c,
		Ctx:             context.Background(),
		Log:             logr.Discard(),
		InstName:        ownershipTestDRPCName,
		TargetNamespace: ownershipTestVRGNamespace,
	}
}

// createOwnedVRGManifestWork creates the VRG ManifestWork of owner, as the hub does, and returns the VRG it carries.
func createOwnedVRGManifestWork(t *testing.T, mwu rmnutil.MWUtil, owner *rmn.DRPlacementControl,
) *rmn.VolumeReplicationGroup {
	t.Helper()

	vrg := &rmn.VolumeReplicationGroup{
		TypeMeta: metav1.TypeMeta{Kind: "VolumeReplicationGroup", APIVersion: rmn.GroupVersion.String()},
		ObjectMeta: metav1.ObjectMeta{
			Name:        owner.Name,
			Namespace:   ownershipTestVRGNamespace,
			Annotations: map[string]string{DRPCUIDAnnotation: string(owner.UID)},
		},
		Spec: rmn.VolumeReplicationGroupSpec{ReplicationState: rmn.Primary},
	}

	if _, err := mwu.CreateOrUpdateVRGManifestWork(owner.Name, ownershipTestVRGNamespace, ownershipTestCluster,
		*vrg, drpcOwnerAnnotations(owner)); err != nil {
		t.Fatal(err)
	}

	return vrg
}

func getVRGManifestWork(t *testing.T, mwu rmnutil.MWUtil) *ocmworkv1.ManifestWork {
	t.Helper()

	mw, err := mwu.FindManifestWorkByType(rmnutil.MWTypeVRG, ownershipTestCluster)
	if err != nil {
		t.Fatalf("VRG ManifestWork not found: %v", err)
	}

	return mw
}

func TestManifestWorkOwnedByDRPC(t *testing.T) {
	drpc := ownershipTestDRPC("team-a")

	tests := []struct {
		name        string
		annotations map[string]string
		owned       bool
	}{
		{"created before owner annotations", nil, true},
		{"created by this DRPC", drpcOwnerAnnotations(drpc), true},
		{
			"created by a DRPC in another namespace",
			drpcOwnerAnnotations(ownershipTestDRPC("team-b")),
			false,
		},
		{
			"created by another DRPC in this namespace",
			map[string]string{DRPCNameAnnotation: "other", DRPCNamespaceAnnotation: drpc.Namespace},
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mw := &ocmworkv1.ManifestWork{ObjectMeta: metav1.ObjectMeta{Annotations: tt.annotations}}

			if got := manifestWorkOwnedByDRPC(mw, drpc); got != tt.owned {
				t.Errorf("manifestWorkOwnedByDRPC() = %v, want %v", got, tt.owned)
			}
		})
	}
}

func TestEnsureManifestWorkOwnedByDRPC(t *testing.T) {
	owner := ownershipTestDRPC("team-a")
	other := ownershipTestDRPC("team-b")
	mwu := ownershipTestMWUtil(t)
	mwName := mwu.BuildManifestWorkName(rmnutil.MWTypeVRG)

	if err := ensureManifestWorkOwnedByDRPC(mwu, mwName, ownershipTestCluster, other); err != nil {
		t.Fatalf("missing ManifestWork: got error %v, want nil", err)
	}

	createOwnedVRGManifestWork(t, mwu, owner)

	if err := ensureManifestWorkOwnedByDRPC(mwu, mwName, ownershipTestCluster, owner); err != nil {
		t.Fatalf("owner: got error %v, want nil", err)
	}

	err := ensureManifestWorkOwnedByDRPC(mwu, mwName, ownershipTestCluster, other)
	if err == nil || !strings.Contains(err.Error(), "belongs to DRPC team-a/app") {
		t.Fatalf("other DRPC: got error %v, want one naming the owner team-a/app", err)
	}
}

func TestAdoptionSkipsVRGManifestWorkOfAnotherDRPC(t *testing.T) {
	owner := ownershipTestDRPC("team-a")
	other := ownershipTestDRPC("team-b")
	mwu := ownershipTestMWUtil(t)
	vrg := createOwnedVRGManifestWork(t, mwu, owner)
	before := getVRGManifestWork(t, mwu)

	vrgs := map[string]*rmn.VolumeReplicationGroup{ownershipTestCluster: vrg}

	if ensureVRGsManagedByDRPC(logr.Discard(), mwu, vrgs, other, ownershipTestVRGNamespace) {
		t.Fatal("ensureVRGsManagedByDRPC() = true for a VRG of another DRPC, want false")
	}

	after := getVRGManifestWork(t, mwu)
	if after.ResourceVersion != before.ResourceVersion {
		t.Fatal("adoption by another DRPC changed the VRG ManifestWork")
	}

	if !ensureVRGsManagedByDRPC(logr.Discard(), mwu, vrgs, owner, ownershipTestVRGNamespace) {
		t.Fatal("ensureVRGsManagedByDRPC() = false for the owner, want true")
	}
}

func TestFinalizationKeepsVRGManifestWorkOfAnotherDRPC(t *testing.T) {
	owner := ownershipTestDRPC("team-a")
	other := ownershipTestDRPC("team-b")
	mwu := ownershipTestMWUtil(t)
	vrg := createOwnedVRGManifestWork(t, mwu, owner)
	r := &DRPlacementControlReconciler{Log: logr.Discard()}

	vrgs := map[string]*rmn.VolumeReplicationGroup{ownershipTestCluster: vrg}

	err := r.ensureVRGsDeleted(mwu, vrgs, other, ownershipTestVRGNamespace, rmn.Primary)
	if err == nil || !strings.Contains(err.Error(), "belongs to DRPC team-a/app") {
		t.Fatalf("got error %v, want one naming the owner team-a/app", err)
	}

	getVRGManifestWork(t, mwu)

	// The owner still deletes its own ManifestWork.
	err = r.ensureVRGsDeleted(mwu, vrgs, owner, ownershipTestVRGNamespace, rmn.Primary)
	if err == nil || !strings.Contains(err.Error(), "deletion in progress") {
		t.Fatalf("owner: got error %v, want deletion in progress", err)
	}

	if _, err := mwu.FindManifestWorkByType(rmnutil.MWTypeVRG, ownershipTestCluster); !k8serrors.IsNotFound(err) {
		t.Fatalf("owner: VRG ManifestWork not deleted, get error %v", err)
	}
}

func TestEnsureDRPCClustersInDRPolicy(t *testing.T) {
	drPolicy := &rmn.DRPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "policy"},
		Spec:       rmn.DRPolicySpec{DRClusters: []string{"east", "west"}},
	}

	tests := []struct {
		name      string
		preferred string
		failover  string
		wantErr   string
	}{
		{"no clusters set", "", "", ""},
		{"both in the policy", "east", "west", ""},
		{"preferred outside the policy", "north", "", `preferredCluster "north" is not a cluster of DRPolicy`},
		{"failover outside the policy", "east", "north", `failoverCluster "north" is not a cluster of DRPolicy`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			drpc := &rmn.DRPlacementControl{
				Spec: rmn.DRPlacementControlSpec{
					PreferredCluster: tt.preferred,
					FailoverCluster:  tt.failover,
					DRPolicyRef:      corev1.ObjectReference{Name: drPolicy.Name},
				},
			}

			err := ensureDRPCClustersInDRPolicy(drpc, drPolicy)

			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("got error %v, want nil", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("got error %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}
