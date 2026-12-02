// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

package util

import (
	"context"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// OADPDataProtectionApplicationCRDName is the CRD that signals Velero is
	// managed by the OADP operator rather than installed standalone.
	OADPDataProtectionApplicationCRDName = "dataprotectionapplications.oadp.openshift.io"

	// KubeVirtVirtualMachineCRDName is the CRD that signals KubeVirt is installed.
	KubeVirtVirtualMachineCRDName = "virtualmachines.kubevirt.io"

	// VeleroBackupCRDName is one of the core Velero CRDs; its presence signals a
	// standalone (non-OADP) Velero installation when OADP isn't present.
	VeleroBackupCRDName = "backups.velero.io"

	// VeleroDeploymentName is the conventional name of the Velero server Deployment,
	// used both for standalone Velero and for the Deployment OADP creates.
	VeleroDeploymentName = "velero"

	// KubeVirtVeleroPluginName identifies the kubevirt-velero-plugin init container.
	// It serves two purposes: Ramen uses it verbatim as the container Name when it
	// adds the init container itself (patching a standalone Velero Deployment), and
	// it's matched as a substring against any init container's Image to detect the
	// plugin regardless of what name the installer (OADP, `velero plugin add`, or
	// Ramen itself) gave the container — e.g. OADP's defaultPlugins names its init
	// container "kubevirt-<image-name>", not this value.
	KubeVirtVeleroPluginName = "kubevirt-velero-plugin"

	// KubeVirtVeleroPluginVolumeName is the shared emptyDir volume the plugin binary
	// is copied into and loaded from.
	KubeVirtVeleroPluginVolumeName = "plugins"

	// KubeVirtVeleroPluginMountPath is where Velero loads plugin binaries from.
	KubeVirtVeleroPluginMountPath = "/plugins"

	// OADPKubeVirtPluginName is the short name OADP uses in
	// spec.configuration.velero.defaultPlugins to enable the kubevirt-velero-plugin.
	OADPKubeVirtPluginName = "kubevirt"
)

// IsKubeVirtInstalled reports whether the KubeVirt VirtualMachine CRD is installed.
func IsKubeVirtInstalled(ctx context.Context, apiReader client.Reader) bool {
	return IsCRDInstalled(ctx, apiReader, KubeVirtVirtualMachineCRDName)
}

// IsOADPInstalled reports whether Velero is managed by the OADP operator, i.e. the
// DataProtectionApplication CRD is installed.
func IsOADPInstalled(ctx context.Context, apiReader client.Reader) bool {
	return IsCRDInstalled(ctx, apiReader, OADPDataProtectionApplicationCRDName)
}

// IsVeleroInstalled reports whether standalone Velero CRDs are installed.
func IsVeleroInstalled(ctx context.Context, apiReader client.Reader) bool {
	return IsCRDInstalled(ctx, apiReader, VeleroBackupCRDName)
}
