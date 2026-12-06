/*
Copyright © 2026 SUSE LLC
SPDX-License-Identifier: Apache-2.0

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package capi

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental/v3/pkg/log"

	"github.com/suse/elemental-deploy/internal/kube"
	"github.com/suse/elemental-deploy/internal/progress"
	"github.com/suse/elemental-deploy/internal/spec"
)

const fieldManager = "elemental3-deploy"

var pollInterval = 10 * time.Second

func mgmtClient(s *spec.Spec) (*kube.Client, error) {
	c, err := kube.Load(s.Cloud.CAPI.Kubeconfig, s.Cloud.CAPI.Context)
	if err != nil {
		return nil, fmt.Errorf("the Rancher/CAPI management cluster (cloud.capi.kubeconfig): %w", err)
	}
	return c, nil
}

func clusterPath(ns, name string) string {
	return "/apis/cluster.x-k8s.io/v1beta2/namespaces/" + url.PathEscape(ns) + "/clusters/" + url.PathEscape(name)
}

func (provider) CheckManagementCluster(ctx context.Context, s *spec.Spec, logger log.Logger) error {
	c, err := mgmtClient(s)
	if err != nil {
		return err
	}
	required := []string{
		"cluster.x-k8s.io/v1beta2",
		s.Cloud.CAPI.ControlPlaneAPIVersion,
		s.Cloud.CAPI.BootstrapAPIVersion,
		s.Cloud.CAPI.Infrastructure.APIVersion,
	}
	for _, gv := range required {
		if _, err := c.Discover(ctx, gv); err != nil {
			return fmt.Errorf("management cluster check failed for %s: %w", gv, err)
		}
	}
	logger.Info("Management cluster verified: CAPI, CAPRKE2 and %s CRDs are served", s.Cloud.CAPI.Infrastructure.Name)
	return nil
}

func (provider) ClusterExists(ctx context.Context, s *spec.Spec) (bool, error) {
	c, err := mgmtClient(s)
	if err != nil {
		return false, nil
	}
	var out map[string]any
	err = c.Get(ctx, clusterPath(s.Cloud.CAPI.Namespace, s.Cluster.Name), &out)
	if errors.Is(err, kube.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (provider) ApplyManifests(ctx context.Context, s *spec.Spec, manifests []byte, logger log.Logger) error {
	c, err := mgmtClient(s)
	if err != nil {
		return err
	}
	ns := s.Cloud.CAPI.Namespace
	var nsObj map[string]any
	if err := c.Get(ctx, "/api/v1/namespaces/"+url.PathEscape(ns), &nsObj); errors.Is(err, kube.ErrNotFound) {
		nsYAML, _ := yaml.Marshal(map[string]any{
			"apiVersion": "v1",
			"kind":       "Namespace",
			"metadata":   map[string]any{"name": ns},
		})
		if err := c.ApplyYAML(ctx, "/api/v1/namespaces/"+url.PathEscape(ns), fieldManager, nsYAML); err != nil {
			return fmt.Errorf("creating namespace %s: %w", ns, err)
		}
	}

	cache := map[string][]kube.APIResource{}
	dec := yaml.NewDecoder(bytes.NewReader(manifests))
	for {
		var raw map[string]any
		err := dec.Decode(&raw)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if len(raw) == 0 {
			continue
		}
		apiVer, _ := raw["apiVersion"].(string)
		kind, _ := raw["kind"].(string)
		meta, _ := raw["metadata"].(map[string]any)
		name, _ := meta["name"].(string)
		docNS, _ := meta["namespace"].(string)

		objPath, err := c.ObjectPath(ctx, cache, apiVer, kind, docNS, name)
		if err != nil {
			return err
		}
		docBytes, err := yaml.Marshal(raw)
		if err != nil {
			return err
		}
		if err := c.ApplyYAML(ctx, objPath, fieldManager, docBytes); err != nil {
			return fmt.Errorf("applying %s %s/%s: %w", kind, docNS, name, err)
		}
		logger.Info("Applied %s %s/%s", kind, docNS, name)
	}
	return nil
}

func (provider) FetchKubeconfig(ctx context.Context, s *spec.Spec) ([]byte, error) {
	c, err := mgmtClient(s)
	if err != nil {
		return nil, err
	}
	ns := s.Cloud.CAPI.Namespace
	secretName := s.Cluster.Name + "-kubeconfig"
	var sec struct {
		Data map[string]string `json:"data"`
	}
	p := fmt.Sprintf("/api/v1/namespaces/%s/secrets/%s", url.PathEscape(ns), url.PathEscape(secretName))
	if err := c.Get(ctx, p, &sec); err != nil {
		if errors.Is(err, kube.ErrNotFound) {
			return nil, fmt.Errorf("Secret %s/%s does not exist yet: wait for CAPRKE2 to initialize the control plane", ns, secretName)
		}
		return nil, err
	}
	val, ok := sec.Data["value"]
	if !ok || val == "" {
		return nil, fmt.Errorf("Secret %s/%s has no 'value' key", ns, secretName)
	}
	return base64.StdEncoding.DecodeString(val)
}

// machine is the part of a CAPI Machine the wait reads.
type machine struct {
	Metadata struct {
		Name              string  `json:"name"`
		DeletionTimestamp *string `json:"deletionTimestamp"`
	} `json:"metadata"`
	Status struct {
		Phase   string `json:"phase"`
		NodeRef *struct {
			Name string `json:"name"`
		} `json:"nodeRef"`
		Deprecated struct {
			V1Beta1 struct {
				FailureMessage string `json:"failureMessage"`
			} `json:"v1beta1"`
		} `json:"deprecated"`
	} `json:"status"`
}

// machineStates summarises the cluster's machines: the node names of those running, and a
// stable "name: phase" line per machine for logging changes.
func machineStates(ms []machine) (nodes, lines []string, pending int) {
	for _, m := range ms {
		if m.Metadata.DeletionTimestamp != nil {
			continue
		}
		phase := m.Status.Phase
		if phase == "" {
			phase = "Pending"
		}
		if phase == "Running" && m.Status.NodeRef != nil && m.Status.NodeRef.Name != "" {
			nodes = append(nodes, m.Status.NodeRef.Name)
			phase += " as node " + m.Status.NodeRef.Name
		} else {
			pending++
		}
		if msg := m.Status.Deprecated.V1Beta1.FailureMessage; msg != "" {
			phase += " (" + msg + ")"
		}
		lines = append(lines, m.Metadata.Name+": "+phase)
	}
	slices.Sort(nodes)
	slices.Sort(lines)
	return nodes, lines, pending
}

func (provider) WaitMachines(ctx context.Context, s *spec.Spec, logger log.Logger) ([]string, error) {
	c, err := mgmtClient(s)
	if err != nil {
		return nil, err
	}
	ns := s.Cloud.CAPI.Namespace
	want := len(s.Nodes())
	machinesPath := "/apis/cluster.x-k8s.io/v1beta2/namespaces/" + url.PathEscape(ns) + "/machines?labelSelector=" +
		url.QueryEscape("cluster.x-k8s.io/cluster-name="+s.Cluster.Name)
	spinner := progress.Start(logger, fmt.Sprintf("waiting for the %d machines of CAPI Cluster %s/%s", want, ns, s.Cluster.Name))
	defer spinner.Stop()

	var lastPhase string
	var last []string
	for {
		var cl struct {
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		}
		if err := c.Get(ctx, clusterPath(ns, s.Cluster.Name), &cl); err == nil && cl.Status.Phase != "" && cl.Status.Phase != lastPhase {
			spinner.Log(func() { logger.Info("CAPI Cluster phase: %s", cl.Status.Phase) })
			lastPhase = cl.Status.Phase
		}
		var list struct {
			Items []machine `json:"items"`
		}
		if err := c.Get(ctx, machinesPath, &list); err == nil {
			nodes, lines, pending := machineStates(list.Items)
			if !slices.Equal(lines, last) {
				spinner.Log(func() {
					for _, l := range lines {
						if !slices.Contains(last, l) {
							logger.Info("Machine %s", l)
						}
					}
				})
				last = lines
			}
			if pending == 0 && len(nodes) == want {
				spinner.Stop()
				logger.Info("CAPI machines running: %d/%d", len(nodes), want)
				return nodes, nil
			}
			spinner.Status(fmt.Sprintf("waiting for CAPI machines: %d/%d running", len(nodes), want))
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("CAPI machines of %s/%s are not all running: %w", ns, s.Cluster.Name, ctx.Err())
		case <-time.After(pollInterval):
		}
	}
}

func (provider) DestroyCluster(ctx context.Context, s *spec.Spec, logger log.Logger) error {
	c, err := mgmtClient(s)
	if err != nil {
		return err
	}
	ns := s.Cloud.CAPI.Namespace
	p := clusterPath(ns, s.Cluster.Name)
	logger.Info("Deleting CAPI Cluster %s/%s (cascading to machines and infrastructure)", ns, s.Cluster.Name)
	if err := c.Delete(ctx, p); err != nil {
		return err
	}
	spinner := progress.Start(logger, fmt.Sprintf("waiting for CAPI Cluster %s/%s deletion", ns, s.Cluster.Name))
	defer spinner.Stop()
	for {
		var out map[string]any
		err := c.Get(ctx, p, &out)
		if errors.Is(err, kube.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}
