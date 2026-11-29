// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"testing"

	. "github.com/onsi/gomega"
	"github.com/simple-container-com/api/pkg/api"
	"github.com/simple-container-com/api/pkg/clouds/k8s"
)

func TestCloudrunContainers_ClientEnvAndSecrets(t *testing.T) {
	RegisterTestingT(t)
	web := k8s.CloudRunContainer{Name: "web", Env: map[string]string{"FROM_COMPOSE": "c", "SHARED": "compose"}}
	sidecar := k8s.CloudRunContainer{Name: "side"}
	deployment := k8s.DeploymentConfig{
		StackConfig: &api.StackConfigCompose{
			Env:     map[string]string{"PLAIN": "p", "SHARED": "client"},
			Secrets: map[string]string{"TOKEN": "s3cr3t"},
		},
		Containers:       []k8s.CloudRunContainer{sidecar, web},
		IngressContainer: &web,
	}

	containers, secrets := cloudrunContainers(deployment, nil, nil)

	Expect(secrets).To(Equal(map[string]string{"TOKEN": "s3cr3t"}), "client.yaml secrets must reach Secret Manager")
	Expect(containers).To(HaveLen(2))
	Expect(containers[0].Env).To(Equal(map[string]string{"FROM_COMPOSE": "c", "SHARED": "client", "PLAIN": "p"}),
		"ingress container gets client.yaml env, which wins over compose")
	Expect(containers[1].Env).To(Equal(map[string]string{"SHARED": "client", "PLAIN": "p"}))
	Expect(containers[0].Env).ToNot(HaveKey("TOKEN"), "a secret must never land in plain env")
}

func TestCloudrunContainers_NoStackConfig(t *testing.T) {
	RegisterTestingT(t)
	web := k8s.CloudRunContainer{Name: "web", Env: map[string]string{"A": "1"}}
	containers, secrets := cloudrunContainers(k8s.DeploymentConfig{Containers: []k8s.CloudRunContainer{web}, IngressContainer: &web}, nil, nil)
	Expect(secrets).To(BeEmpty())
	Expect(containers[0].Env).To(Equal(map[string]string{"A": "1"}))
}
