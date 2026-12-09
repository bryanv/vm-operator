// © Broadcom. All Rights Reserved.
// The term “Broadcom” refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package manifestbuilders

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vmware-tanzu/vm-operator/pkg/util/ptr"
)

type PodVMTemplateConfig struct {
	Name                           string
	Namespace                      string
	PrivateKeySecretName           string `json:"privateKeySecretName,omitempty"`
	CustomUserPrivateKeySecretName string `json:"customUserPrivateKeySecretName,omitempty"`
	MemoryRequest                  string `json:"memoryRequest,omitempty"`
	MemoryLimit                    string `json:"memoryLimit,omitempty"`
	CPURequest                     string `json:"cpuRequest,omitempty"`
	CPULimit                       string `json:"cpuLimit,omitempty"`
}

const podVMScript = `rm -f /etc/yum.repos.d/photon-updates.repo /etc/yum.repos.d/photon-extras.repo
yum install -y iputils openssh-server sshpass
mkdir /root/.ssh
echo > /root/.completed
while true; do sleep 30; done
`

// PodVM returns the jumpbox Pod described by inputConfig. The name defaults to
// jumpbox. An error is returned if a resource quantity is invalid.
func PodVM(inputConfig PodVMTemplateConfig) (*corev1.Pod, error) {
	name := inputConfig.Name
	if name == "" {
		name = "jumpbox"
	}

	container := corev1.Container{
		Name:  name,
		Image: "dockerhub.packages.vcfd.broadcom.net/library/photon:3.0",
		SecurityContext: &corev1.SecurityContext{
			RunAsUser: ptr.To(int64(0)),
		},
		Command: []string{"/bin/bash", "-c", "--"},
		Args:    []string{podVMScript},
	}

	requests := corev1.ResourceList{}
	limits := corev1.ResourceList{}

	for _, q := range []struct {
		list  corev1.ResourceList
		name  corev1.ResourceName
		value string
	}{
		{requests, corev1.ResourceMemory, inputConfig.MemoryRequest},
		{requests, corev1.ResourceCPU, inputConfig.CPURequest},
		{limits, corev1.ResourceMemory, inputConfig.MemoryLimit},
		{limits, corev1.ResourceCPU, inputConfig.CPULimit},
	} {
		if q.value == "" {
			continue
		}

		quantity, err := resource.ParseQuantity(q.value)
		if err != nil {
			return nil, fmt.Errorf("invalid %s quantity %q for PodVM %s: %w", q.name, q.value, name, err)
		}

		q.list[q.name] = quantity
	}

	if len(requests) > 0 || len(limits) > 0 {
		container.Resources = corev1.ResourceRequirements{}
		if len(requests) > 0 {
			container.Resources.Requests = requests
		}

		if len(limits) > 0 {
			container.Resources.Limits = limits
		}
	}

	pod := &corev1.Pod{
		TypeMeta: typeMeta("v1", "Pod"),
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: inputConfig.Namespace,
		},
	}

	for _, s := range []struct{ volume, secret, path string }{
		{"cluster-private-key", inputConfig.PrivateKeySecretName, "/secrets/luster-private-key"},
		{"custom-user-private-key", inputConfig.CustomUserPrivateKeySecretName, "/secrets/custom-user-private-key"},
	} {
		if s.secret == "" {
			continue
		}

		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
			Name: s.volume,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName:  s.secret,
					DefaultMode: ptr.To(int32(0o600)),
				},
			},
		})
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name:      s.volume,
			MountPath: s.path,
		})
	}

	pod.Spec.Containers = []corev1.Container{container}

	return pod, nil
}
