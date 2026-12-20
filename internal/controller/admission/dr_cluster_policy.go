// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

package admission

// DRClusterPolicyMessage is returned to users whose write to a resource covered
// by DRClusterPolicy is denied.
const DRClusterPolicyMessage = "VolumeReplicationGroup, ReplicationGroupSource and ReplicationGroupDestination " +
	"can only be created, updated or deleted by users allowed to do so in all namespaces " +
	"(the hub through ManifestWork, and the Ramen DR cluster operator)"

// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,resourceNames=ramen-dr-cluster-admin-only,verbs=get;update;delete

// DRClusterPolicy lets only users with cluster-wide permissions write the
// resources that Ramen manages on DR clusters. VolumeReplicationGroups are
// created by the OCM work agent from the hub's ManifestWorks, and
// ReplicationGroupSources and ReplicationGroupDestinations by the DR cluster
// operator, all of which have cluster-wide permissions on them.
var DRClusterPolicy = Policy{
	Name: "ramen-dr-cluster-admin-only",
	Resources: []string{
		"volumereplicationgroups",
		"replicationgroupsources",
		"replicationgroupdestinations",
	},
	Message: DRClusterPolicyMessage,
}
