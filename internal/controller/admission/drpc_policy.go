// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

package admission

// DRPCPolicyMessage is returned to users whose DRPlacementControl write is
// denied.
const DRPCPolicyMessage = "DRPlacementControl can only be created, updated or deleted by users " +
	"allowed to do so in all namespaces (hub DR administrators)"

// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,resourceNames=ramen-drpc-admin-only,verbs=get;update;delete

// DRPCPolicy lets only users with cluster-wide DRPlacementControl permissions
// write DRPCs on the hub.
var DRPCPolicy = Policy{
	Name:      "ramen-drpc-admin-only",
	Resources: []string{"drplacementcontrols"},
	Message:   DRPCPolicyMessage,
}
