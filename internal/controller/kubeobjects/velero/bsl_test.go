// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

package velero_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	veleroapi "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	corev1 "k8s.io/api/core/v1"

	ramen "github.com/ramendr/ramen/api/v1alpha1"
	"github.com/ramendr/ramen/internal/controller/kubeobjects"
	"github.com/ramendr/ramen/internal/controller/kubeobjects/velero"
)

func TestVelero(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Velero Suite")
}

var _ = Describe("BSLSpec", func() {
	secretKeyRef := &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: "s3-secret"},
		Key:                  "aws",
	}

	DescribeTable("configures access mode and sync period by replication state",
		func(replicationState string, expectedMode veleroapi.BackupStorageLocationAccessMode, expectedSyncSeconds float64) {
			loc := kubeobjects.StorageLocation{
				S3URL:            "https://s3.example.com",
				Bucket:           "bucket",
				Region:           "us-east-1",
				KeyPrefix:        "ns/vrg/kube-objects/1/",
				SecretKeyRef:     secretKeyRef,
				CACertificates:   []byte("ca-bundle"),
				ReplicationState: replicationState,
			}

			spec := velero.BSLSpec(loc)

			Expect(spec.Provider).To(Equal("aws"))
			Expect(spec.ObjectStorage).NotTo(BeNil())
			Expect(spec.ObjectStorage.Bucket).To(Equal("bucket"))
			Expect(spec.ObjectStorage.Prefix).To(Equal("ns/vrg/kube-objects/1/velero/"))
			Expect(spec.ObjectStorage.CACert).To(Equal([]byte("ca-bundle")))
			Expect(spec.Config).To(Equal(map[string]string{
				"region":            "us-east-1",
				"s3ForcePathStyle":  "true",
				"s3Url":             "https://s3.example.com",
				"checksumAlgorithm": "",
			}))
			Expect(spec.Credential).To(BeIdenticalTo(secretKeyRef))

			Expect(spec.AccessMode).To(Equal(expectedMode))
			Expect(spec.BackupSyncPeriod).NotTo(BeNil())
			Expect(spec.BackupSyncPeriod.Seconds()).To(Equal(expectedSyncSeconds))
		},
		Entry("Primary: ReadWrite access, no backup sync (0s)",
			string(ramen.Primary), veleroapi.BackupStorageLocationAccessModeReadWrite, 0.0),
		Entry("Secondary: ReadOnly access, no sync in steady state (0s)",
			string(ramen.Secondary), veleroapi.BackupStorageLocationAccessModeReadOnly, 0.0),
		Entry("SecondaryRestore: ReadOnly access, sync enabled during restore (1s)",
			kubeobjects.ReplicationStateSecondaryRestore, veleroapi.BackupStorageLocationAccessModeReadOnly, 1.0),
		Entry("Unspecified replication state: defaults to Primary behavior",
			"", veleroapi.BackupStorageLocationAccessModeReadWrite, 0.0),
	)
})
