// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

// Package admission manages the admission policies that the Ramen operators
// install to restrict who can write Ramen custom resources.
package admission

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	ramendrv1alpha1 "github.com/ramendr/ramen/api/v1alpha1"
)

const (
	managedByValue = "ramen"

	managedByLabel = "app.kubernetes.io/managed-by"

	defaultEnforceInterval = 5 * time.Minute
	defaultRetryInterval   = 10 * time.Second
)

// Policy describes a ValidatingAdmissionPolicy, and its binding of the same
// name, that allows writes to some Ramen resources only for users who may
// perform the same verb on those resources in all namespaces.
type Policy struct {
	// Name of both the ValidatingAdmissionPolicy and its binding.
	Name string

	// Resources in the Ramen API group that the policy covers. Their
	// subresources, such as status, are not covered.
	Resources []string

	// Message returned to users whose write is denied.
	Message string
}

// policyExpression allows a write only if the requester may perform the same
// verb on the requested resource cluster-wide. The check names the empty
// namespace on purpose: RBAC answers it from ClusterRoleBindings alone, so
// access granted through a RoleBinding in the object's namespace, such as the
// OLM aggregated admin and edit roles, is not enough.
//
// Admission sees both PUT and PATCH requests as UPDATE, so an update is allowed
// with either the update or the patch verb cluster-wide. RBAC has already
// authorized the request's own verb before admission runs.
func policyExpression() string {
	check := func(verb string) string {
		return "authorizer.group('" + ramendrv1alpha1.GroupVersion.Group + "')" +
			".resource(request.resource.resource)" +
			".namespace('')" +
			".check('" + verb + "')" +
			".allowed()"
	}

	return "request.operation == 'CREATE' ? " + check("create") +
		" : request.operation == 'UPDATE' ? (" + check("update") + " || " + check("patch") + ")" +
		" : " + check("delete")
}

// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,verbs=create

// Ensure creates the ValidatingAdmissionPolicy and its binding, or restores
// them to the desired state if they were changed. Pass a client that reads
// from the API server, not from a cache, so that the operator needs no list or
// watch permissions on admission policies.
func (p Policy) Ensure(ctx context.Context, c client.Client) error {
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: p.Name},
	}

	if _, err := controllerutil.CreateOrUpdate(ctx, c, policy, func() error {
		setManagedByLabel(policy)
		policy.Spec = p.spec()

		return nil
	}); err != nil {
		return fmt.Errorf("failed to ensure ValidatingAdmissionPolicy %s: %w", p.Name, err)
	}

	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: p.Name},
	}

	if _, err := controllerutil.CreateOrUpdate(ctx, c, binding, func() error {
		setManagedByLabel(binding)
		binding.Spec = admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        p.Name,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		}

		return nil
	}); err != nil {
		return fmt.Errorf("failed to ensure ValidatingAdmissionPolicyBinding %s: %w", p.Name, err)
	}

	return nil
}

func (p Policy) spec() admissionregistrationv1.ValidatingAdmissionPolicySpec {
	failurePolicy := admissionregistrationv1.Fail
	reason := metav1.StatusReasonForbidden

	return admissionregistrationv1.ValidatingAdmissionPolicySpec{
		FailurePolicy: &failurePolicy,
		MatchConstraints: &admissionregistrationv1.MatchResources{
			ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionregistrationv1.RuleWithOperations{
					Operations: []admissionregistrationv1.OperationType{
						admissionregistrationv1.Create,
						admissionregistrationv1.Update,
						admissionregistrationv1.Delete,
					},
					Rule: admissionregistrationv1.Rule{
						APIGroups:   []string{ramendrv1alpha1.GroupVersion.Group},
						APIVersions: []string{"*"},
						Resources:   p.Resources,
					},
				},
			}},
		},
		Validations: []admissionregistrationv1.Validation{{
			Expression: policyExpression(),
			Message:    p.Message,
			Reason:     &reason,
		}},
	}
}

func setManagedByLabel(obj metav1.Object) {
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}

	labels[managedByLabel] = managedByValue
	obj.SetLabels(labels)
}

// Remove deletes the binding and the policy, if they exist.
func (p Policy) Remove(ctx context.Context, c client.Client) error {
	objects := []client.Object{
		&admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: p.Name}},
		&admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: p.Name}},
	}

	for _, obj := range objects {
		if err := client.IgnoreNotFound(c.Delete(ctx, obj)); err != nil {
			return fmt.Errorf("failed to delete %T %s: %w", obj, p.Name, err)
		}
	}

	return nil
}

type policyState int

const (
	policyStateUnknown policyState = iota
	policyStateEnforced
	policyStateDisabled
)

// PolicyEnforcer is a manager Runnable that keeps an admission policy in the
// state the Ramen config asks for. It checks at start and again every
// Interval: while enabled it restores the policy if it was deleted or changed,
// and while disabled it removes the policy. On clusters without the
// ValidatingAdmissionPolicy API (Kubernetes older than 1.30) it logs that the
// policy is not enforced and stops.
type PolicyEnforcer struct {
	Policy Policy
	Client client.Client
	Log    logr.Logger

	// Disabled reports whether admission policies are disabled in the Ramen
	// config. If it fails, the enforcer leaves the policy as it is and
	// retries. A nil Disabled means the policy is always enforced.
	Disabled func(ctx context.Context) (bool, error)

	// Interval between checks after a success. Defaults to 5 minutes.
	Interval time.Duration

	// RetryInterval between attempts after a failure. Defaults to 10 seconds.
	RetryInterval time.Duration
}

// Start implements manager.Runnable.
func (e *PolicyEnforcer) Start(ctx context.Context) error {
	interval := durationOrDefault(e.Interval, defaultEnforceInterval)
	retryInterval := durationOrDefault(e.RetryInterval, defaultRetryInterval)
	lastState := policyStateUnknown

	for {
		wait := interval

		state, err := e.sync(ctx)

		switch {
		case err == nil:
			if state != lastState {
				e.logState(state)

				lastState = state
			}
		case meta.IsNoMatchError(err):
			e.Log.Info("ValidatingAdmissionPolicy API is not available; admission policy is not enforced",
				"name", e.Policy.Name)

			return nil
		default:
			e.Log.Error(err, "Failed to reconcile admission policy", "name", e.Policy.Name)

			wait = retryInterval
		}

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

func (e *PolicyEnforcer) sync(ctx context.Context) (policyState, error) {
	if e.Disabled != nil {
		disabled, err := e.Disabled(ctx)
		if err != nil {
			return policyStateUnknown, fmt.Errorf("failed to read whether admission policies are disabled: %w", err)
		}

		if disabled {
			return policyStateDisabled, e.Policy.Remove(ctx, e.Client)
		}
	}

	return policyStateEnforced, e.Policy.Ensure(ctx, e.Client)
}

func (e *PolicyEnforcer) logState(state policyState) {
	switch state {
	case policyStateEnforced:
		e.Log.Info("Admission policy enforced", "name", e.Policy.Name)
	case policyStateDisabled:
		e.Log.Info("Admission policies are disabled in the Ramen config; admission policy removed",
			"name", e.Policy.Name)
	case policyStateUnknown:
	}
}

func durationOrDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}

	return d
}
