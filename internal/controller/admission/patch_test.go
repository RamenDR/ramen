// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

package admission_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ramendrv1alpha1 "github.com/ramendr/ramen/api/v1alpha1"
	"github.com/ramendr/ramen/internal/controller/admission"
)

var _ = Describe("Admission policies and the patch verb", Ordered, func() {
	const (
		namespace     = "patch-app"
		patchOnlyRole = "ramen-patch-only"
	)

	var (
		ctx              context.Context
		clusterPatcher   client.Client
		namespacePatcher client.Client
		objects          []client.Object
	)

	// labelPatch sends a JSON merge patch, which admission sees as an UPDATE.
	labelPatch := func(c client.Client, obj client.Object, value string) error {
		patch := client.RawPatch(types.MergePatchType,
			[]byte(`{"metadata":{"labels":{"patched-by":"`+value+`"}}}`))

		return c.Patch(ctx, obj, patch)
	}

	BeforeAll(func() {
		ctx = context.Background()

		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())

		Expect(k8sClient.Create(ctx, &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: patchOnlyRole},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{ramendrv1alpha1.GroupVersion.Group},
				Resources: []string{"drplacementcontrols", "volumereplicationgroups"},
				Verbs:     []string{"get", "patch"},
			}},
		})).To(Succeed())

		clusterPatcher = newUserClient(ctx, "cluster-patcher", patchOnlyRole, "")
		namespacePatcher = newUserClient(ctx, "namespace-patcher", patchOnlyRole, namespace)

		objects = []client.Object{
			&ramendrv1alpha1.DRPlacementControl{
				ObjectMeta: metav1.ObjectMeta{Name: "patched", Namespace: namespace},
				Spec: ramendrv1alpha1.DRPlacementControlSpec{
					PlacementRef: corev1.ObjectReference{Name: "placement"},
					DRPolicyRef:  corev1.ObjectReference{Name: "drpolicy"},
					PVCSelector:  metav1.LabelSelector{MatchLabels: map[string]string{"app": "patched"}},
				},
			},
			newVRG(namespace, "patched"),
		}

		for _, obj := range objects {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		}

		Expect(admission.DRPCPolicy.Ensure(ctx, k8sClient)).To(Succeed())
		Expect(admission.DRClusterPolicy.Ensure(ctx, k8sClient)).To(Succeed())

		// Wait until the apiserver enforces both policies: a user who may
		// patch only in the namespace is then denied.
		for _, obj := range objects {
			Eventually(func() bool {
				return k8serrors.IsForbidden(labelPatch(namespacePatcher, obj, "namespace"))
			}, enforceTimeout, enforceInterval).Should(BeTrue(), "%T", obj)
		}
	})

	AfterAll(func() {
		Expect(admission.DRPCPolicy.Remove(ctx, k8sClient)).To(Succeed())
		Expect(admission.DRClusterPolicy.Remove(ctx, k8sClient)).To(Succeed())
	})

	It("lets a user with only cluster-wide patch permission patch DRPCs and VRGs", func() {
		for _, obj := range objects {
			Expect(labelPatch(clusterPatcher, obj, "cluster")).To(Succeed(), "%T", obj)
		}
	})
})
