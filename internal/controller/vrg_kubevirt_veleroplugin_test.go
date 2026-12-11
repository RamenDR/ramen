// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

package controllers //nolint:testpackage

import (
	"context"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	ramendrv1alpha1 "github.com/ramendr/ramen/api/v1alpha1"
	"github.com/ramendr/ramen/internal/controller/util"
)

const (
	kubeVirtTestVeleroNamespace = "velero"
	// testKubeVirtVeleroPluginImage stands in for an admin-configured image; production
	// code must never hardcode a specific image/tag (see KubeVirtVeleroPluginImage).
	testKubeVirtVeleroPluginImage = "quay.io/kubevirt/kubevirt-velero-plugin:v0.9.1"
)

func kubeVirtVeleroPluginTestVRG(objects ...client.Object) *VRGInstance {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		corev1.AddToScheme, appsv1.AddToScheme, apiextensionsv1.AddToScheme,
	} {
		Expect(add(scheme)).To(Succeed())
	}

	dpaGVK := schema.GroupVersionKind{Group: "oadp.openshift.io", Version: "v1alpha1", Kind: "DataProtectionApplication"}
	dpaListGVK := dpaGVK.GroupVersion().WithKind("DataProtectionApplicationList")
	scheme.AddKnownTypeWithName(dpaGVK, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(dpaListGVK, &unstructured.UnstructuredList{})

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()

	ramenConfig := &ramendrv1alpha1.RamenConfig{}
	ramenConfig.KubeObjectProtection.KubeVirtVeleroPluginImage = testKubeVirtVeleroPluginImage

	return &VRGInstance{
		reconciler:  &VolumeReplicationGroupReconciler{Client: fakeClient, APIReader: fakeClient},
		ctx:         context.TODO(),
		log:         logr.Discard(),
		ramenConfig: ramenConfig,
		instance: &ramendrv1alpha1.VolumeReplicationGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "vrg", Namespace: "app-ns", Generation: 1},
		},
	}
}

func kubeVirtAndVeleroCRDs() []client.Object {
	return []client.Object{
		&apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: util.KubeVirtVirtualMachineCRDName}},
		&apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: util.VeleroBackupCRDName}},
	}
}

func veleroDeploymentNotReady() *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: util.VeleroDeploymentName, Namespace: kubeVirtTestVeleroNamespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "velero"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "velero"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "velero"}}},
			},
		},
	}
}

func veleroDeploymentReady(generation int64) *appsv1.Deployment {
	d := veleroDeploymentNotReady()
	d.Generation = generation
	d.Status = appsv1.DeploymentStatus{
		ObservedGeneration: generation,
		UpdatedReplicas:    1,
		ReadyReplicas:      1,
	}

	return d
}

// veleroPod uses OADP's "kubevirt-<image-name>" init container naming convention
// (rather than the name Ramen itself would give the container) to prove that
// readiness is detected by image, not by a hardcoded container name.
func veleroPod(initExitCode int32, veleroReady bool) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "velero-xyz", Namespace: kubeVirtTestVeleroNamespace,
			Labels: map[string]string{"app": "velero"},
		},
		Status: corev1.PodStatus{
			InitContainerStatuses: []corev1.ContainerStatus{
				{
					Name:  "kubevirt-kubevirt-velero-plugin",
					Image: testKubeVirtVeleroPluginImage,
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{ExitCode: initExitCode},
					},
				},
			},
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "velero", Ready: veleroReady},
			},
		},
	}
}

var _ = Describe("kubeVirtPluginPodReady", func() {
	It("is ready when the init container exited 0 and velero is ready", func() {
		ready, msg := kubeVirtPluginPodReady(veleroPod(0, true))
		Expect(ready).To(BeTrue())
		Expect(msg).To(BeEmpty())
	})

	It("is not ready when the init container failed", func() {
		ready, msg := kubeVirtPluginPodReady(veleroPod(1, true))
		Expect(ready).To(BeFalse())
		Expect(msg).To(ContainSubstring("exit code 1"))
	})

	It("is not ready when the init container is missing", func() {
		pod := veleroPod(0, true)
		pod.Status.InitContainerStatuses = nil
		ready, msg := kubeVirtPluginPodReady(pod)
		Expect(ready).To(BeFalse())
		Expect(msg).To(ContainSubstring("not found"))
	})

	It("is not ready when the velero container isn't ready", func() {
		ready, msg := kubeVirtPluginPodReady(veleroPod(0, false))
		Expect(ready).To(BeFalse())
		Expect(msg).To(ContainSubstring("not ready"))
	})
})

var _ = Describe("ensureVeleroContainerHasPluginsMount and ensurePluginsVolume", func() {
	It("adds the mount and volume once and is idempotent on a second call", func() {
		podSpec := &corev1.PodSpec{Containers: []corev1.Container{{Name: util.VeleroDeploymentName}}}

		ensureVeleroContainerHasPluginsMount(podSpec)
		ensurePluginsVolume(podSpec)
		Expect(podSpec.Containers[0].VolumeMounts).To(HaveLen(1))
		Expect(podSpec.Volumes).To(HaveLen(1))

		ensureVeleroContainerHasPluginsMount(podSpec)
		ensurePluginsVolume(podSpec)
		Expect(podSpec.Containers[0].VolumeMounts).To(HaveLen(1))
		Expect(podSpec.Volumes).To(HaveLen(1))
	})
})

var _ = Describe("patchVeleroDeploymentForKubeVirtPlugin", func() {
	It("adds the init container, volume and mount on first call and no-ops on the second", func() {
		v := kubeVirtVeleroPluginTestVRG(veleroDeploymentNotReady())

		changed, err := v.patchVeleroDeploymentForKubeVirtPlugin(kubeVirtTestVeleroNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(changed).To(BeTrue())

		deployment := &appsv1.Deployment{}
		Expect(v.reconciler.Get(v.ctx,
			types.NamespacedName{Name: util.VeleroDeploymentName, Namespace: kubeVirtTestVeleroNamespace},
			deployment)).To(Succeed())
		Expect(deployment.Spec.Template.Spec.InitContainers).To(HaveLen(1))
		Expect(deployment.Spec.Template.Spec.InitContainers[0].Name).
			To(Equal(util.KubeVirtVeleroPluginName))

		changed, err = v.patchVeleroDeploymentForKubeVirtPlugin(kubeVirtTestVeleroNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(changed).To(BeFalse())
	})

	It("does not add a duplicate init container when the plugin is already present under a "+
		"different (e.g. OADP-assigned) name", func() {
		deployment := veleroDeploymentNotReady()
		deployment.Spec.Template.Spec.InitContainers = []corev1.Container{
			{Name: "kubevirt-kubevirt-velero-plugin", Image: testKubeVirtVeleroPluginImage},
		}
		v := kubeVirtVeleroPluginTestVRG(deployment)

		changed, err := v.patchVeleroDeploymentForKubeVirtPlugin(kubeVirtTestVeleroNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(changed).To(BeFalse())

		got := &appsv1.Deployment{}
		Expect(v.reconciler.Get(v.ctx,
			types.NamespacedName{Name: util.VeleroDeploymentName, Namespace: kubeVirtTestVeleroNamespace},
			got)).To(Succeed())
		Expect(got.Spec.Template.Spec.InitContainers).To(HaveLen(1))
	})

	It("errors instead of guessing an image when the plugin isn't installed and none is configured", func() {
		v := kubeVirtVeleroPluginTestVRG(veleroDeploymentNotReady())
		v.ramenConfig.KubeObjectProtection.KubeVirtVeleroPluginImage = ""

		_, err := v.patchVeleroDeploymentForKubeVirtPlugin(kubeVirtTestVeleroNamespace)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("kubeVirtVeleroPluginImage"))
	})
})

var _ = Describe("patchOADPForKubeVirtPlugin", func() {
	dpa := func() *unstructured.Unstructured {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(schema.GroupVersionKind{
			Group: "oadp.openshift.io", Version: "v1alpha1", Kind: "DataProtectionApplication",
		})
		obj.SetName("dpa")
		obj.SetNamespace(kubeVirtTestVeleroNamespace)

		return obj
	}

	It("adds the kubevirt plugin to defaultPlugins on first call and no-ops on the second", func() {
		v := kubeVirtVeleroPluginTestVRG(dpa())

		changed, err := v.patchOADPForKubeVirtPlugin(kubeVirtTestVeleroNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(changed).To(BeTrue())

		changed, err = v.patchOADPForKubeVirtPlugin(kubeVirtTestVeleroNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(changed).To(BeFalse())
	})
})

var _ = Describe("validateKubeVirtPluginRuntime", func() {
	It("reports not ready while the Velero rollout is in progress", func() {
		v := kubeVirtVeleroPluginTestVRG(veleroDeploymentNotReady())

		ready, msg, err := v.validateKubeVirtPluginRuntime(kubeVirtTestVeleroNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(ready).To(BeFalse())
		Expect(msg).To(ContainSubstring("rollout"))
	})

	It("reports ready once the deployment rolled out and the pod's plugin init container succeeded", func() {
		v := kubeVirtVeleroPluginTestVRG(veleroDeploymentReady(1), veleroPod(0, true))

		ready, _, err := v.validateKubeVirtPluginRuntime(kubeVirtTestVeleroNamespace)
		Expect(err).NotTo(HaveOccurred())
		Expect(ready).To(BeTrue())
	})
})

var _ = Describe("ensureKubeVirtVeleroPluginEnabled", func() {
	It("sets an error condition when KubeVirt isn't installed", func() {
		v := kubeVirtVeleroPluginTestVRG()

		Expect(v.ensureKubeVirtVeleroPluginEnabled()).To(BeFalse())

		cond := meta.FindStatusCondition(v.instance.Status.Conditions, VRGConditionTypeKubeVirtBackupReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(VRGConditionReasonError))
	})

	It("patches a standalone Velero Deployment and reports Patching, then Ready on a later reconcile", func() {
		objects := append(kubeVirtAndVeleroCRDs(), client.Object(veleroDeploymentNotReady()))
		v := kubeVirtVeleroPluginTestVRG(objects...)

		Expect(v.ensureKubeVirtVeleroPluginEnabled()).To(BeFalse())
		cond := meta.FindStatusCondition(v.instance.Status.Conditions, VRGConditionTypeKubeVirtBackupReady)
		Expect(cond.Reason).To(Equal(VRGConditionReasonKubeVirtPluginPatching))

		// Simulate the rollout completing, then re-run.
		deployment := &appsv1.Deployment{}
		Expect(v.reconciler.Get(v.ctx,
			types.NamespacedName{Name: util.VeleroDeploymentName, Namespace: kubeVirtTestVeleroNamespace},
			deployment)).To(Succeed())
		deployment.Status = appsv1.DeploymentStatus{
			ObservedGeneration: deployment.Generation, UpdatedReplicas: 1, ReadyReplicas: 1,
		}
		Expect(v.reconciler.Status().Update(v.ctx, deployment)).To(Succeed())
		Expect(v.reconciler.Create(v.ctx, veleroPod(0, true))).To(Succeed())

		Expect(v.ensureKubeVirtVeleroPluginEnabled()).To(BeTrue())
		cond = meta.FindStatusCondition(v.instance.Status.Conditions, VRGConditionTypeKubeVirtBackupReady)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal(VRGConditionReasonReady))
	})
})
