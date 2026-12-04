// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ramendr/ramen/internal/controller/util"
)

// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups=oadp.openshift.io,resources=dataprotectionapplications,verbs=get;list;watch;update;patch

// ensureKubeVirtVeleroPluginEnabled runs the kubevirt-velero-plugin enablement
// check for a VRG protecting VM workloads: cluster/capability detection,
// Velero/OADP patching, runtime validation, and VRG status reporting. It is
// idempotent and safe to call on every reconcile. Returns true only once the
// plugin is confirmed mounted and loaded in the target Velero installation.
func (v *VRGInstance) ensureKubeVirtVeleroPluginEnabled() bool {
	ctx := v.ctx
	apiReader := v.reconciler.APIReader
	generation := v.instance.Generation
	conditions := &v.instance.Status.Conditions

	// Stage 1: cluster & capability detection.
	if !util.IsKubeVirtInstalled(ctx, apiReader) {
		setVRGKubeVirtBackupErrorCondition(conditions, generation,
			"VRG is configured to protect VM workloads but KubeVirt CRDs are not installed")

		return false
	}

	oadpInstalled := util.IsOADPInstalled(ctx, apiReader)
	if !oadpInstalled && !util.IsVeleroInstalled(ctx, apiReader) {
		setVRGKubeVirtBackupErrorCondition(conditions, generation,
			"Neither OADP nor standalone Velero detected; cannot enable kubevirt-velero-plugin")

		return false
	}

	veleroNamespace := v.veleroNamespaceName()

	// Stage 2: configuration / patching.
	changed, err := v.patchVeleroForKubeVirtPlugin(oadpInstalled, veleroNamespace)
	if err != nil {
		setVRGKubeVirtBackupErrorCondition(conditions, generation,
			fmt.Sprintf("Failed to enable kubevirt-velero-plugin: %v", err))

		return false
	}

	if changed {
		setVRGKubeVirtBackupPatchingCondition(conditions, generation,
			"kubevirt-velero-plugin was just enabled; waiting for Velero to reload")

		return false
	}

	// Stage 3: runtime validation.
	ready, message, err := v.validateKubeVirtPluginRuntime(veleroNamespace)
	if err != nil {
		setVRGKubeVirtBackupErrorCondition(conditions, generation,
			fmt.Sprintf("Failed to validate kubevirt-velero-plugin: %v", err))

		return false
	}

	// Stage 4: status reporting.
	if !ready {
		setVRGKubeVirtBackupNotReadyCondition(conditions, generation, message)

		return false
	}

	setVRGKubeVirtBackupReadyCondition(conditions, generation, message)

	return true
}

// patchVeleroForKubeVirtPlugin injects the kubevirt-velero-plugin into the target
// Velero resource: the DataProtectionApplication CR when OADP manages Velero, or
// the Velero Deployment directly otherwise. Returns true only if a change was made.
func (v *VRGInstance) patchVeleroForKubeVirtPlugin(oadpInstalled bool, veleroNamespace string) (bool, error) {
	if oadpInstalled {
		return v.patchOADPForKubeVirtPlugin(veleroNamespace)
	}

	return v.patchVeleroDeploymentForKubeVirtPlugin(veleroNamespace)
}

func (v *VRGInstance) patchOADPForKubeVirtPlugin(veleroNamespace string) (bool, error) {
	dpaList := &unstructured.UnstructuredList{}
	dpaList.SetGroupVersionKind(schema.GroupVersionKind{
		Group: "oadp.openshift.io", Version: "v1alpha1", Kind: "DataProtectionApplicationList",
	})

	if err := v.reconciler.Client.List(v.ctx, dpaList, client.InNamespace(veleroNamespace)); err != nil {
		return false, fmt.Errorf("failed to list DataProtectionApplications in namespace %s: %w", veleroNamespace, err)
	}

	if len(dpaList.Items) == 0 {
		return false, fmt.Errorf("no DataProtectionApplication found in namespace %s", veleroNamespace)
	}

	dpa := dpaList.Items[0]
	original := dpa.DeepCopy()

	plugins, _, err := unstructured.NestedStringSlice(dpa.Object, "spec", "configuration", "velero", "defaultPlugins")
	if err != nil {
		return false, fmt.Errorf("failed to read defaultPlugins from DataProtectionApplication %s: %w",
			dpa.GetName(), err)
	}

	for _, plugin := range plugins {
		if plugin == util.OADPKubeVirtPluginName {
			return false, nil
		}
	}

	plugins = append(plugins, util.OADPKubeVirtPluginName)

	if err := unstructured.SetNestedStringSlice(dpa.Object, plugins,
		"spec", "configuration", "velero", "defaultPlugins"); err != nil {
		return false, fmt.Errorf("failed to set defaultPlugins on DataProtectionApplication %s: %w", dpa.GetName(), err)
	}

	if err := v.reconciler.Client.Patch(v.ctx, &dpa, client.MergeFrom(original)); err != nil {
		return false, fmt.Errorf("failed to patch DataProtectionApplication %s: %w", dpa.GetName(), err)
	}

	v.log.Info("Enabled kubevirt-velero-plugin on DataProtectionApplication", "name", dpa.GetName())

	return true, nil
}

func (v *VRGInstance) patchVeleroDeploymentForKubeVirtPlugin(veleroNamespace string) (bool, error) {
	deployment := &appsv1.Deployment{}
	key := types.NamespacedName{Namespace: veleroNamespace, Name: util.VeleroDeploymentName}

	if err := v.reconciler.Client.Get(v.ctx, key, deployment); err != nil {
		return false, fmt.Errorf("failed to get Velero Deployment %s: %w", key, err)
	}

	// Detect by image, not by the name Ramen itself would give the container: other
	// installers (e.g. OADP's defaultPlugins) use a different naming convention for
	// the same plugin image, and patching again on top would add a duplicate,
	// independently-versioned init container.
	if kubeVirtVeleroPluginInitContainerPresent(deployment.Spec.Template.Spec.InitContainers) {
		return false, nil
	}

	pluginImage := v.ramenConfig.KubeObjectProtection.KubeVirtVeleroPluginImage
	if pluginImage == "" {
		return false, fmt.Errorf(
			"kubevirt-velero-plugin is not installed on Velero Deployment %s and no image is configured; "+
				"set kubeObjectProtection.kubeVirtVeleroPluginImage in the Ramen config to enable it", key)
	}

	podSpec := &deployment.Spec.Template.Spec

	podSpec.InitContainers = append(podSpec.InitContainers, corev1.Container{
		Name:    util.KubeVirtVeleroPluginName,
		Image:   pluginImage,
		Command: []string{"cp", "-r", "/plugins/.", util.KubeVirtVeleroPluginMountPath},
		VolumeMounts: []corev1.VolumeMount{
			{Name: util.KubeVirtVeleroPluginVolumeName, MountPath: util.KubeVirtVeleroPluginMountPath},
		},
	})

	ensureVeleroContainerHasPluginsMount(podSpec)
	ensurePluginsVolume(podSpec)

	if err := v.reconciler.Client.Update(v.ctx, deployment); err != nil {
		return false, fmt.Errorf("failed to patch Velero Deployment %s: %w", key, err)
	}

	v.log.Info("Enabled kubevirt-velero-plugin on Velero Deployment", "name", key, "image", pluginImage)

	return true, nil
}

// kubeVirtVeleroPluginInitContainerPresent reports whether any init container's image
// identifies it as the kubevirt-velero-plugin, regardless of container name/version.
func kubeVirtVeleroPluginInitContainerPresent(initContainers []corev1.Container) bool {
	for i := range initContainers {
		if strings.Contains(initContainers[i].Image, util.KubeVirtVeleroPluginName) {
			return true
		}
	}

	return false
}

func ensureVeleroContainerHasPluginsMount(podSpec *corev1.PodSpec) {
	for i := range podSpec.Containers {
		if podSpec.Containers[i].Name != util.VeleroDeploymentName {
			continue
		}

		for _, volumeMount := range podSpec.Containers[i].VolumeMounts {
			if volumeMount.Name == util.KubeVirtVeleroPluginVolumeName {
				return
			}
		}

		podSpec.Containers[i].VolumeMounts = append(podSpec.Containers[i].VolumeMounts, corev1.VolumeMount{
			Name:      util.KubeVirtVeleroPluginVolumeName,
			MountPath: util.KubeVirtVeleroPluginMountPath,
		})
	}
}

func ensurePluginsVolume(podSpec *corev1.PodSpec) {
	for _, volume := range podSpec.Volumes {
		if volume.Name == util.KubeVirtVeleroPluginVolumeName {
			return
		}
	}

	podSpec.Volumes = append(podSpec.Volumes, corev1.Volume{
		Name: util.KubeVirtVeleroPluginVolumeName,
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	})
}

// validateKubeVirtPluginRuntime inspects the live Velero Deployment and Pod status
// to confirm the kubevirt-velero-plugin binary is mounted and loaded without errors.
func (v *VRGInstance) validateKubeVirtPluginRuntime(veleroNamespace string) (bool, string, error) {
	deployment := &appsv1.Deployment{}
	key := types.NamespacedName{Namespace: veleroNamespace, Name: util.VeleroDeploymentName}

	if err := v.reconciler.Client.Get(v.ctx, key, deployment); err != nil {
		return false, "", fmt.Errorf("failed to get Velero Deployment %s: %w", key, err)
	}

	if !veleroDeploymentRolloutComplete(deployment) {
		return false, "Velero Deployment rollout in progress", nil
	}

	podList, err := v.listVeleroPods(deployment, veleroNamespace)
	if err != nil {
		return false, "", err
	}

	if len(podList.Items) == 0 {
		return false, "No Velero pods found", nil
	}

	for i := range podList.Items {
		if ready, message := kubeVirtPluginPodReady(&podList.Items[i]); !ready {
			return false, message, nil
		}
	}

	return true, "kubevirt-velero-plugin mounted and loaded", nil
}

func veleroDeploymentRolloutComplete(deployment *appsv1.Deployment) bool {
	desiredReplicas := int32(1)
	if deployment.Spec.Replicas != nil {
		desiredReplicas = *deployment.Spec.Replicas
	}

	return deployment.Status.ObservedGeneration >= deployment.Generation &&
		deployment.Status.UpdatedReplicas >= desiredReplicas &&
		deployment.Status.ReadyReplicas >= 1
}

func (v *VRGInstance) listVeleroPods(deployment *appsv1.Deployment, veleroNamespace string) (*corev1.PodList, error) {
	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil {
		return nil, fmt.Errorf("failed to parse Velero Deployment selector: %w", err)
	}

	podList := &corev1.PodList{}
	if err := v.reconciler.Client.List(v.ctx, podList,
		client.InNamespace(veleroNamespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, fmt.Errorf("failed to list Velero pods: %w", err)
	}

	return podList, nil
}

func kubeVirtPluginPodReady(pod *corev1.Pod) (bool, string) {
	foundInitContainer := false

	for _, containerStatus := range pod.Status.InitContainerStatuses {
		if !strings.Contains(containerStatus.Image, util.KubeVirtVeleroPluginName) {
			continue
		}

		foundInitContainer = true

		if containerStatus.State.Terminated == nil {
			return false, fmt.Sprintf("kubevirt-velero-plugin init container not yet complete on pod %s", pod.Name)
		}

		if containerStatus.State.Terminated.ExitCode != 0 {
			return false, fmt.Sprintf("kubevirt-velero-plugin init container failed on pod %s: exit code %d",
				pod.Name, containerStatus.State.Terminated.ExitCode)
		}
	}

	if !foundInitContainer {
		return false, fmt.Sprintf("kubevirt-velero-plugin init container not found on pod %s", pod.Name)
	}

	for _, containerStatus := range pod.Status.ContainerStatuses {
		if containerStatus.Name == util.VeleroDeploymentName && !containerStatus.Ready {
			return false, fmt.Sprintf("velero container not ready on pod %s", pod.Name)
		}
	}

	return true, ""
}
