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
	// DRPCPolicyName names both the ValidatingAdmissionPolicy and its binding.
	DRPCPolicyName = "ramen-drpc-admin-only"

	// DRPCPolicyMessage is returned to users whose DRPlacementControl write
	// is denied.
	DRPCPolicyMessage = "DRPlacementControl can only be created, updated or deleted by users " +
		"allowed to do so in all namespaces (hub DR administrators)"

	managedByValue = "ramen"

	managedByLabel = "app.kubernetes.io/managed-by"

	defaultEnforceInterval = 5 * time.Minute
	defaultRetryInterval   = 10 * time.Second
)

// drpcPolicyExpression allows a DRPlacementControl write only if the requester
// may perform the same verb on DRPlacementControls cluster-wide. The check
// names the empty namespace on purpose: RBAC answers it from
// ClusterRoleBindings alone, so access granted through a RoleBinding in the
// DRPC's namespace, such as the OLM aggregated admin and edit roles, is not
// enough.
func drpcPolicyExpression() string {
	return "authorizer.group('" + ramendrv1alpha1.GroupVersion.Group + "')" +
		".resource('drplacementcontrols')" +
		".namespace('')" +
		".check(request.operation == 'CREATE' ? 'create' : request.operation == 'UPDATE' ? 'update' : 'delete')" +
		".allowed()"
}

// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,verbs=create
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,resourceNames=ramen-drpc-admin-only,verbs=get;update;delete

// EnsureDRPCPolicy creates the ValidatingAdmissionPolicy and binding that
// limit DRPlacementControl writes to users with cluster-wide
// DRPlacementControl permissions, or restores them to the desired state if
// they were changed. Pass a client that reads from the API server, not from a
// cache, so that the operator needs no list or watch permissions on admission
// policies.
func EnsureDRPCPolicy(ctx context.Context, c client.Client) error {
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: DRPCPolicyName},
	}

	if _, err := controllerutil.CreateOrUpdate(ctx, c, policy, func() error {
		setManagedByLabel(policy)
		policy.Spec = drpcPolicySpec()

		return nil
	}); err != nil {
		return fmt.Errorf("failed to ensure ValidatingAdmissionPolicy %s: %w", DRPCPolicyName, err)
	}

	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: DRPCPolicyName},
	}

	if _, err := controllerutil.CreateOrUpdate(ctx, c, binding, func() error {
		setManagedByLabel(binding)
		binding.Spec = admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        DRPCPolicyName,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
		}

		return nil
	}); err != nil {
		return fmt.Errorf("failed to ensure ValidatingAdmissionPolicyBinding %s: %w", DRPCPolicyName, err)
	}

	return nil
}

func drpcPolicySpec() admissionregistrationv1.ValidatingAdmissionPolicySpec {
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
						Resources:   []string{"drplacementcontrols"},
					},
				},
			}},
		},
		Validations: []admissionregistrationv1.Validation{{
			Expression: drpcPolicyExpression(),
			Message:    DRPCPolicyMessage,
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

// RemoveDRPCPolicy deletes the DRPlacementControl admission policy binding
// and policy, if they exist.
func RemoveDRPCPolicy(ctx context.Context, c client.Client) error {
	objects := []client.Object{
		&admissionregistrationv1.ValidatingAdmissionPolicyBinding{ObjectMeta: metav1.ObjectMeta{Name: DRPCPolicyName}},
		&admissionregistrationv1.ValidatingAdmissionPolicy{ObjectMeta: metav1.ObjectMeta{Name: DRPCPolicyName}},
	}

	for _, obj := range objects {
		if err := client.IgnoreNotFound(c.Delete(ctx, obj)); err != nil {
			return fmt.Errorf("failed to delete %T %s: %w", obj, DRPCPolicyName, err)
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

// DRPCPolicyEnforcer is a manager Runnable that keeps the DRPlacementControl
// admission policy in the state the Ramen config asks for. It checks at start
// and again every Interval: while enabled it restores the policy if it was
// deleted or changed, and while disabled it removes the policy. On clusters
// without the ValidatingAdmissionPolicy API (Kubernetes older than 1.30) it
// logs that the policy is not enforced and stops.
type DRPCPolicyEnforcer struct {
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
func (e *DRPCPolicyEnforcer) Start(ctx context.Context) error {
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
			e.Log.Info("ValidatingAdmissionPolicy API is not available; "+
				"DRPlacementControl admission policy is not enforced", "name", DRPCPolicyName)

			return nil
		default:
			e.Log.Error(err, "Failed to reconcile DRPlacementControl admission policy")

			wait = retryInterval
		}

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

func (e *DRPCPolicyEnforcer) sync(ctx context.Context) (policyState, error) {
	if e.Disabled != nil {
		disabled, err := e.Disabled(ctx)
		if err != nil {
			return policyStateUnknown, fmt.Errorf("failed to read whether admission policies are disabled: %w", err)
		}

		if disabled {
			return policyStateDisabled, RemoveDRPCPolicy(ctx, e.Client)
		}
	}

	return policyStateEnforced, EnsureDRPCPolicy(ctx, e.Client)
}

func (e *DRPCPolicyEnforcer) logState(state policyState) {
	switch state {
	case policyStateEnforced:
		e.Log.Info("DRPlacementControl admission policy enforced", "name", DRPCPolicyName)
	case policyStateDisabled:
		e.Log.Info("Admission policies are disabled in the Ramen config; "+
			"DRPlacementControl admission policy removed", "name", DRPCPolicyName)
	case policyStateUnknown:
	}
}

func durationOrDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}

	return d
}
