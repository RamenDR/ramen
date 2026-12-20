// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

package admission_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	ramendrv1alpha1 "github.com/ramendr/ramen/api/v1alpha1"
	"github.com/ramendr/ramen/internal/controller/admission"
)

const (
	tenantNamespace = "tenant-app"
	otherNamespace  = "other-app"
	drpcRoleName    = "drpc-editor"

	// The apiserver loads a new ValidatingAdmissionPolicy asynchronously.
	enforceTimeout  = 30 * time.Second
	enforceInterval = 250 * time.Millisecond
)

var _ = Describe("DRPlacementControl admission policy", Ordered, func() {
	var (
		ctx          context.Context
		tenantClient client.Client
		adminClient  client.Client
	)

	newDRPC := func(namespace, name string) *ramendrv1alpha1.DRPlacementControl {
		return &ramendrv1alpha1.DRPlacementControl{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: ramendrv1alpha1.DRPlacementControlSpec{
				PlacementRef: corev1.ObjectReference{Name: "placement"},
				DRPolicyRef:  corev1.ObjectReference{Name: "drpolicy"},
				PVCSelector: metav1.LabelSelector{
					MatchLabels: map[string]string{"app": name},
				},
			},
		}
	}

	// userClient returns a client for a new user, bound to the DRPC editor
	// role in one namespace through a RoleBinding (namespace != "") or in all
	// namespaces through a ClusterRoleBinding (namespace == "").
	userClient := func(name, namespace string) client.Client {
		user, err := testEnv.AddUser(envtest.User{Name: name}, cfg)
		Expect(err).NotTo(HaveOccurred())

		subjects := []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: name}}
		roleRef := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: drpcRoleName}

		if namespace == "" {
			Expect(k8sClient.Create(ctx, &rbacv1.ClusterRoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				Subjects:   subjects,
				RoleRef:    roleRef,
			})).To(Succeed())
		} else {
			Expect(k8sClient.Create(ctx, &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
				Subjects:   subjects,
				RoleRef:    roleRef,
			})).To(Succeed())
		}

		c, err := client.New(user.Config(), client.Options{Scheme: scheme})
		Expect(err).NotTo(HaveOccurred())

		return c
	}

	expectDeniedByPolicy := func(err error) {
		GinkgoHelper()
		Expect(k8serrors.IsForbidden(err)).To(BeTrue(), "expected Forbidden, got: %v", err)
		Expect(err.Error()).To(ContainSubstring(admission.DRPCPolicyMessage))
	}

	// waitForEnforcement waits until the apiserver has loaded the policy, by
	// retrying a tenant create until the policy denies it. A create that slips
	// in before the policy is loaded is removed by the admin.
	waitForEnforcement := func() {
		GinkgoHelper()

		probe := 0

		Eventually(func() error {
			probe++
			drpc := newDRPC(tenantNamespace, fmt.Sprintf("probe-%d", probe))

			err := tenantClient.Create(ctx, drpc)
			if err == nil {
				Expect(k8sClient.Delete(ctx, drpc)).To(Succeed())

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

		for _, ns := range []string{tenantNamespace, otherNamespace} {
			Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		}

		// The rules OLM v0 aggregates into the built-in admin and edit
		// ClusterRoles for an owned CRD.
		Expect(k8sClient.Create(ctx, &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: drpcRoleName},
			Rules: []rbacv1.PolicyRule{{
				APIGroups: []string{ramendrv1alpha1.GroupVersion.Group},
				Resources: []string{"drplacementcontrols"},
				Verbs:     []string{"create", "get", "list", "watch", "update", "patch", "delete"},
			}},
		})).To(Succeed())

		tenantClient = userClient("tenant", tenantNamespace)
		adminClient = userClient("dr-admin", "")

		By("checking that RBAC alone lets the tenant create a DRPC in its namespace")

		drpc := newDRPC(tenantNamespace, "before-policy")
		Expect(tenantClient.Create(ctx, drpc)).To(Succeed())
		Expect(k8sClient.Delete(ctx, drpc)).To(Succeed())

		Expect(admission.DRPCPolicy.Ensure(ctx, k8sClient)).To(Succeed())
		waitForEnforcement()
	})

	It("denies a namespace-scoped user creating a DRPC in its own namespace", func() {
		expectDeniedByPolicy(tenantClient.Create(ctx, newDRPC(tenantNamespace, "tenant-drpc")))
	})

	It("lets a cluster-scoped user create, update and delete DRPCs in any namespace", func() {
		for _, ns := range []string{tenantNamespace, otherNamespace} {
			drpc := newDRPC(ns, "admin-drpc")
			Expect(adminClient.Create(ctx, drpc)).To(Succeed())

			drpc.Spec.PreferredCluster = "cluster-1"
			Expect(adminClient.Update(ctx, drpc)).To(Succeed())

			Expect(adminClient.Delete(ctx, drpc)).To(Succeed())
		}
	})

	It("denies a namespace-scoped user updating or deleting an existing DRPC", func() {
		drpc := newDRPC(tenantNamespace, "existing-drpc")
		Expect(adminClient.Create(ctx, drpc)).To(Succeed())

		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(adminClient.Delete(ctx, drpc))).To(Succeed())
		})

		tenantCopy := &ramendrv1alpha1.DRPlacementControl{}
		Expect(tenantClient.Get(ctx, client.ObjectKeyFromObject(drpc), tenantCopy)).To(Succeed())

		tenantCopy.Annotations = map[string]string{
			"drplacementcontrol.ramendr.openshift.io/app-namespace": otherNamespace,
		}
		expectDeniedByPolicy(tenantClient.Update(ctx, tenantCopy))

		expectDeniedByPolicy(tenantClient.Delete(ctx, tenantCopy))
	})

	It("restores the binding when it is weakened and the policy when it is deleted", func() {
		binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: admission.DRPCPolicy.Name}, binding)).To(Succeed())

		binding.Spec.ValidationActions = []admissionregistrationv1.ValidationAction{admissionregistrationv1.Warn}
		Expect(k8sClient.Update(ctx, binding)).To(Succeed())

		Expect(k8sClient.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: admission.DRPCPolicy.Name},
		})).To(Succeed())

		Expect(admission.DRPCPolicy.Ensure(ctx, k8sClient)).To(Succeed())

		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: admission.DRPCPolicy.Name}, binding)).To(Succeed())
		Expect(binding.Spec.ValidationActions).To(ConsistOf(admissionregistrationv1.Deny))

		policy := &admissionregistrationv1.ValidatingAdmissionPolicy{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: admission.DRPCPolicy.Name}, policy)).To(Succeed())

		waitForEnforcement()
		expectDeniedByPolicy(tenantClient.Create(ctx, newDRPC(tenantNamespace, "after-restore")))
	})

	It("keeps enforcing the policy through the enforcer runnable", func() {
		Expect(k8sClient.Delete(ctx, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{Name: admission.DRPCPolicy.Name},
		})).To(Succeed())

		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)

		go func() {
			defer GinkgoRecover()

			done <- (&admission.PolicyEnforcer{
				Policy:   admission.DRPCPolicy,
				Client:   k8sClient,
				Log:      GinkgoLogr,
				Interval: 100 * time.Millisecond,
			}).Start(runCtx)
		}()

		Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKey{Name: admission.DRPCPolicy.Name},
				&admissionregistrationv1.ValidatingAdmissionPolicyBinding{})
		}, enforceTimeout, enforceInterval).Should(Succeed())

		cancel()
		Eventually(done, enforceTimeout).Should(Receive(BeNil()))
	})

	It("removes the policy while disabled in the Ramen config and restores it when re-enabled", func() {
		var disabled atomic.Bool

		disabled.Store(true)

		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)

		go func() {
			defer GinkgoRecover()

			done <- (&admission.PolicyEnforcer{
				Policy:   admission.DRPCPolicy,
				Client:   k8sClient,
				Log:      GinkgoLogr,
				Interval: 100 * time.Millisecond,
				Disabled: func(context.Context) (bool, error) { return disabled.Load(), nil },
			}).Start(runCtx)
		}()

		DeferCleanup(func() {
			cancel()
			Eventually(done, enforceTimeout).Should(Receive(BeNil()))
		})

		By("removing the binding and the policy while disabled")

		policyKey := client.ObjectKey{Name: admission.DRPCPolicy.Name}

		Eventually(func() bool {
			return k8serrors.IsNotFound(k8sClient.Get(ctx, policyKey,
				&admissionregistrationv1.ValidatingAdmissionPolicyBinding{})) &&
				k8serrors.IsNotFound(k8sClient.Get(ctx, policyKey,
					&admissionregistrationv1.ValidatingAdmissionPolicy{}))
		}, enforceTimeout, enforceInterval).Should(BeTrue())

		Eventually(func() error {
			drpc := newDRPC(tenantNamespace, "while-disabled")

			err := tenantClient.Create(ctx, drpc)
			if err == nil {
				Expect(k8sClient.Delete(ctx, drpc)).To(Succeed())
			}

			return err
		}, enforceTimeout, enforceInterval).Should(Succeed())

		By("restoring the policy when re-enabled")

		disabled.Store(false)

		Eventually(func() error {
			return k8sClient.Get(ctx, policyKey, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{})
		}, enforceTimeout, enforceInterval).Should(Succeed())

		waitForEnforcement()
		expectDeniedByPolicy(tenantClient.Create(ctx, newDRPC(tenantNamespace, "after-reenable")))
	})
})

var _ = Describe("DRPlacementControl admission policy enforcer", func() {
	It("stops without an error when the ValidatingAdmissionPolicy API is not available", func() {
		noMatch := &meta.NoKindMatchError{
			GroupKind: schema.GroupKind{Group: admissionregistrationv1.GroupName, Kind: "ValidatingAdmissionPolicy"},
		}

		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithInterceptorFuncs(interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return noMatch
				},
			}).
			Build()

		done := make(chan error, 1)

		go func() {
			defer GinkgoRecover()

			done <- (&admission.PolicyEnforcer{
				Policy: admission.DRPCPolicy, Client: c, Log: GinkgoLogr,
			}).Start(context.Background())
		}()

		Eventually(done, enforceTimeout).Should(Receive(BeNil()))
	})

	It("leaves the policy alone when the Ramen config cannot be read", func() {
		var writes atomic.Int32

		c := fake.NewClientBuilder().
			WithScheme(scheme).
			WithInterceptorFuncs(interceptor.Funcs{
				Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
					writes.Add(1)

					return nil
				},
				Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error {
					writes.Add(1)

					return nil
				},
				Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
					writes.Add(1)

					return nil
				},
			}).
			Build()

		var reads atomic.Int32

		runCtx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)

		go func() {
			defer GinkgoRecover()

			done <- (&admission.PolicyEnforcer{
				Policy:        admission.DRPCPolicy,
				Client:        c,
				Log:           GinkgoLogr,
				RetryInterval: 10 * time.Millisecond,
				Disabled: func(context.Context) (bool, error) {
					reads.Add(1)

					return false, errors.New("config map is not readable")
				},
			}).Start(runCtx)
		}()

		Eventually(reads.Load, enforceTimeout).Should(BeNumerically(">=", 3))
		cancel()
		Eventually(done, enforceTimeout).Should(Receive(BeNil()))
		Expect(writes.Load()).To(BeZero())
	})
})
