// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

package admission_test

import (
	"context"
	"errors"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ramendrv1alpha1 "github.com/ramendr/ramen/api/v1alpha1"
	"github.com/ramendr/ramen/internal/controller/admission"
)

const (
	drClusterTenantNamespace = "dr-tenant-app"
	drClusterOtherNamespace  = "dr-other-app"
	drClusterRoleName        = "dr-cluster-resources-editor"
)

func newVRG(namespace, name string) *ramendrv1alpha1.VolumeReplicationGroup {
	return &ramendrv1alpha1.VolumeReplicationGroup{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: ramendrv1alpha1.VolumeReplicationGroupSpec{
			PVCSelector:      metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			ReplicationState: ramendrv1alpha1.Primary,
			S3Profiles:       []string{"s3-profile"},
		},
	}
}

// drClusterObjects returns one object of each resource that DRClusterPolicy
// covers.
func drClusterObjects(namespace, name string) []client.Object {
	return []client.Object{
		newVRG(namespace, name),
		&ramendrv1alpha1.ReplicationGroupSource{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: ramendrv1alpha1.ReplicationGroupSourceSpec{
				VolumeGroupSnapshotClassName: "vgsc",
				VolumeGroupSnapshotSource: &metav1.LabelSelector{
					MatchLabels: map[string]string{"app": name},
				},
			},
		},
		&ramendrv1alpha1.ReplicationGroupDestination{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		},
	}
}

var _ = Describe("DR cluster admission policy", Ordered, func() {
	var (
		ctx          context.Context
		tenantClient client.Client
		agentClient  client.Client
	)

	expectDeniedByPolicy := func(err error) {
		GinkgoHelper()
		Expect(k8serrors.IsForbidden(err)).To(BeTrue(), "expected Forbidden, got: %v", err)
		Expect(err.Error()).To(ContainSubstring(admission.DRClusterPolicyMessage))
	}

	// waitForEnforcement waits until the apiserver has loaded the policy, by
	// retrying a tenant VRG create until the policy denies it.
	waitForEnforcement := func() {
		GinkgoHelper()

		probe := 0

		Eventually(func() error {
			probe++
			vrg := newVRG(drClusterTenantNamespace, fmt.Sprintf("probe-%d", probe))

			err := tenantClient.Create(ctx, vrg)
			if err == nil {
				Expect(k8sClient.Delete(ctx, vrg)).To(Succeed())

				return errors.New("tenant create was not denied yet")
			}

			if k8serrors.IsForbidden(err) {
				return nil
			}

			return err
		}, enforceTimeout, enforceInterval).Should(Succeed())
	}

	BeforeAll(func() {
		ctx = context.Background()

		for _, ns := range []string{drClusterTenantNamespace, drClusterOtherNamespace} {
			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		}

		// The rules OLM v0 aggregates into the built-in admin and edit
		// ClusterRoles for the CRDs owned by the DR cluster CSV.
		Expect(k8sClient.Create(ctx, &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: drClusterRoleName},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{ramendrv1alpha1.GroupVersion.Group},
				Resources: []string{
					"volumereplicationgroups",
					"volumereplicationgroups/status",
					"replicationgroupsources",
					"replicationgroupdestinations",
				},
				Verbs: []string{"create", "get", "list", "watch", "update", "patch", "delete"},
			}},
		})).To(Succeed())

		tenantClient = newUserClient(ctx, "dr-tenant", drClusterRoleName, drClusterTenantNamespace)
		// Stands in for the OCM work agent and the DR cluster operator, which
		// have these permissions in all namespaces.
		agentClient = newUserClient(ctx, "work-agent", drClusterRoleName, "")

		By("checking that RBAC alone lets the tenant create these resources in its namespace")

		// Other specs may have just removed the policy, and the apiserver
		// unloads it asynchronously.
		for _, obj := range drClusterObjects(drClusterTenantNamespace, "before-policy") {
			Eventually(func() error {
				if err := tenantClient.Create(ctx, obj); err != nil {
					return err
				}

				return k8sClient.Delete(ctx, obj)
			}, enforceTimeout, enforceInterval).Should(Succeed(), "%T", obj)
		}

		Expect(admission.DRClusterPolicy.Ensure(ctx, k8sClient)).To(Succeed())
		waitForEnforcement()
	})

	It("denies a namespace-scoped user creating VRGs, RGSs and RGDs in its own namespace", func() {
		for _, obj := range drClusterObjects(drClusterTenantNamespace, "tenant-owned") {
			expectDeniedByPolicy(tenantClient.Create(ctx, obj))
		}
	})

	It("lets a cluster-scoped user create, update and delete them in any namespace", func() {
		for _, ns := range []string{drClusterTenantNamespace, drClusterOtherNamespace} {
			for _, obj := range drClusterObjects(ns, "agent-owned") {
				Expect(agentClient.Create(ctx, obj)).To(Succeed(), "%T", obj)

				obj.SetLabels(map[string]string{"updated": "true"})
				Expect(agentClient.Update(ctx, obj)).To(Succeed(), "%T", obj)

				Expect(agentClient.Delete(ctx, obj)).To(Succeed(), "%T", obj)
			}
		}
	})

	It("denies a namespace-scoped user updating or deleting existing ones", func() {
		for _, obj := range drClusterObjects(drClusterTenantNamespace, "existing") {
			Expect(agentClient.Create(ctx, obj)).To(Succeed(), "%T", obj)

			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(agentClient.Delete(ctx, obj))).To(Succeed())
			})

			obj.SetLabels(map[string]string{"tenant": "change"})
			expectDeniedByPolicy(tenantClient.Update(ctx, obj))

			expectDeniedByPolicy(tenantClient.Delete(ctx, obj))
		}
	})

	It("does not cover the status subresource", func() {
		vrg := newVRG(drClusterTenantNamespace, "status-only")
		Expect(agentClient.Create(ctx, vrg)).To(Succeed())

		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(agentClient.Delete(ctx, vrg))).To(Succeed())
		})

		vrg.Status.State = ramendrv1alpha1.PrimaryState
		Expect(tenantClient.Status().Update(ctx, vrg)).To(Succeed())
	})
})
