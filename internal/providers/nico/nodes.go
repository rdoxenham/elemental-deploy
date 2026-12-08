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

package nico

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/suse/elemental/v3/pkg/log"
	"go.yaml.in/yaml/v3"

	"github.com/suse/elemental-deploy/internal/progress"
	"github.com/suse/elemental-deploy/internal/spec"
)

const (
	// labelCluster marks the instances of a cluster, labelNode the node an instance is.
	labelCluster = "elemental-deploy.suse.com/cluster"
	labelNode    = "elemental-deploy.suse.com/node"

	// DefaultCredentials is the API credentials file used unless cloud.nico.credentials says
	// otherwise. A missing default file means no credentials (an API without authentication).
	DefaultCredentials = "~/.config/elemental-deploy/nico.yaml"
	// envToken is a bearer token that takes precedence over the credentials file.
	envToken = "NICO_TOKEN"
)

// Polling of instance states; tests shorten them. Provisioning boots the installer, installs,
// and boots the system.
var (
	pollInterval     = 15 * time.Second
	provisionTimeout = 90 * time.Minute
	deleteTimeout    = 30 * time.Minute
)

// api is what the provider does with NICo. Tests point the client at a fake server.
type api interface {
	tenantID(ctx context.Context) (string, error)
	listInstances(ctx context.Context, vpc string) ([]instance, error)
	getInstance(ctx context.Context, id string) (*instance, error)
	createInstance(ctx context.Context, r createRequest) (*instance, error)
	deleteInstance(ctx context.Context, id string) error
	getMachine(ctx context.Context, id string) (*machine, error)
	getInstanceType(ctx context.Context, id string) (*instanceType, error)
	getOperatingSystem(ctx context.Context, id string) error
	name(ctx context.Context, path string) string
}

// describeSite says where the instances go: the API, the org, the VPC and the network, with
// the names NICo knows them by.
func describeSite(ctx context.Context, a api, s *spec.Spec) string {
	n := s.Cloud.NICo
	named := func(kind, path, id string) string {
		if name := a.name(ctx, path+url.PathEscape(id)); name != "" && name != id {
			return fmt.Sprintf("%s %s (%s)", kind, name, id)
		}
		return kind + " " + id
	}
	network := "the VPC's automatic network"
	switch {
	case n.Subnet != "":
		network = named("subnet", "/subnet/", n.Subnet)
	case n.VPCPrefix != "":
		network = named("VPC prefix", "/vpc-prefix/", n.VPCPrefix)
	}
	return fmt.Sprintf("NICo %s, org %s, %s, %s", n.Endpoint, n.Org, named("VPC", "/vpc/", n.VPC), network)
}

// loadCredentials reads the API credentials: $NICO_TOKEN, else the credentials file.
func loadCredentials(s *spec.Spec) (credentials, error) {
	if t := os.Getenv(envToken); t != "" {
		return credentials{Token: t}, nil
	}
	path, explicit := DefaultCredentials, false
	if s.Cloud.NICo != nil && s.Cloud.NICo.Credentials != "" {
		path, explicit = s.Cloud.NICo.Credentials, true
	}
	data, err := os.ReadFile(expandHome(path))
	if errors.Is(err, os.ErrNotExist) && !explicit {
		return credentials{}, nil
	}
	if err != nil {
		return credentials{}, fmt.Errorf("the NICo API credentials (cloud.nico.credentials): %w", err)
	}
	var c credentials
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return credentials{}, fmt.Errorf("the NICo API credentials %s: %w", path, err)
	}
	oauth := c.TokenURL != "" || c.ClientID != "" || c.ClientSecret != ""
	switch {
	case c.Token != "" && oauth:
		return credentials{}, fmt.Errorf("the NICo API credentials %s: set token, or tokenURL, clientID and clientSecret, not both", path)
	case oauth && (c.TokenURL == "" || c.ClientID == "" || c.ClientSecret == ""):
		return credentials{}, fmt.Errorf("the NICo API credentials %s: OAuth client credentials need tokenURL, clientID and clientSecret", path)
	case (c.Username != "" || c.Password != "") && (!oauth || c.Username == "" || c.Password == ""):
		return credentials{}, fmt.Errorf("the NICo API credentials %s: a password grant needs username and password, with tokenURL, clientID and clientSecret", path)
	case oauth && !httpURL(c.TokenURL):
		return credentials{}, fmt.Errorf("the NICo API credentials %s: tokenURL must be an http(s) URL", path)
	}
	return c, nil
}

// newAPI connects to the NICo site of deploy.yaml. Tests replace it.
var newAPI = func(s *spec.Spec) (api, error) {
	if s.Cloud.NICo == nil {
		return nil, errors.New("cloud.nico is required")
	}
	creds, err := loadCredentials(s)
	if err != nil {
		return nil, err
	}
	return newClient(s.Cloud.NICo, creds)
}

// ours lists the cluster's instances that are not terminated.
func ours(ctx context.Context, a api, s *spec.Spec) ([]instance, error) {
	all, err := a.listInstances(ctx, s.Cloud.NICo.VPC)
	if err != nil {
		return nil, err
	}
	var out []instance
	for _, i := range all {
		if i.Labels[labelCluster] == s.Cluster.Name && !i.gone() {
			out = append(out, i)
		}
	}
	slices.SortFunc(out, func(x, y instance) int { return strings.Compare(x.Labels[labelNode], y.Labels[labelNode]) })
	return out, nil
}

// slot is a node and its instance, nil when it is to be created.
type slot struct {
	node     spec.Node
	instance *instance
}

// placement describes where a node's instance goes, for messages.
func placement(n spec.Node) string {
	if n.Host != nil {
		return "machine " + n.Host.Machine
	}
	p := "instance type " + n.InstanceType
	if len(n.HostSelector) > 0 {
		var parts []string
		for _, k := range slices.Sorted(maps.Keys(n.HostSelector)) {
			parts = append(parts, k+"="+n.HostSelector[k])
		}
		p += " (" + strings.Join(parts, ",") + ")"
	}
	return p
}

// plan pairs every node with its instance, if it has one, and checks that the others can be
// created: the operating system exists, listed machines are ready and free, instance types have
// enough usable machines. It changes nothing. Every problem is reported at once.
func plan(ctx context.Context, a api, s *spec.Spec) ([]slot, []instance, error) {
	if _, err := a.tenantID(ctx); err != nil {
		return nil, nil, err
	}
	existing, err := ours(ctx, a, s)
	if err != nil {
		return nil, nil, err
	}
	byNode := map[string]*instance{}
	for i := range existing {
		byNode[existing[i].Labels[labelNode]] = &existing[i]
	}

	var errs []error
	var slots []slot
	wanted := map[string]bool{}
	needed := map[string]int{}
	for _, n := range s.Nodes() {
		wanted[n.Hostname] = true
		sl := slot{node: n, instance: byNode[n.Hostname]}
		slots = append(slots, sl)
		switch {
		case sl.instance != nil:
			if n.Host != nil && sl.instance.MachineID != nil && *sl.instance.MachineID != n.Host.Machine {
				errs = append(errs, fmt.Errorf("node %s is on machine %s, not %s: nodes cannot change machines", n.Hostname, *sl.instance.MachineID, n.Host.Machine))
			}
		case n.Host != nil:
			m, err := a.getMachine(ctx, n.Host.Machine)
			switch {
			case errors.Is(err, errNotFound):
				errs = append(errs, fmt.Errorf("node %s: machine %s not found", n.Hostname, n.Host.Machine))
			case err != nil:
				errs = append(errs, err)
			case m.InstanceID != nil && *m.InstanceID != "":
				errs = append(errs, fmt.Errorf("node %s: machine %s is in use by instance %s", n.Hostname, m.ID, *m.InstanceID))
			case !strings.EqualFold(m.Status, machineReady):
				errs = append(errs, fmt.Errorf("node %s: machine %s is %s, not Ready", n.Hostname, m.ID, m.Status))
			}
		default:
			needed[n.InstanceType]++
		}
	}
	for _, t := range slices.Sorted(maps.Keys(needed)) {
		it, err := a.getInstanceType(ctx, t)
		switch {
		case errors.Is(err, errNotFound):
			errs = append(errs, fmt.Errorf("instance type %s not found", t))
		case err != nil:
			errs = append(errs, err)
		case it.AllocationStats != nil && it.AllocationStats.UnusedUsable != nil && *it.AllocationStats.UnusedUsable < needed[t]:
			errs = append(errs, fmt.Errorf("instance type %s has %d usable machines left, %d nodes need one",
				t, *it.AllocationStats.UnusedUsable, needed[t]))
		}
	}
	if len(needed) > 0 || slices.ContainsFunc(slots, func(sl slot) bool { return sl.instance == nil }) {
		if err := a.getOperatingSystem(ctx, s.Image.ID); errors.Is(err, errNotFound) {
			errs = append(errs, fmt.Errorf("operating system %s (image.id) not found", s.Image.ID))
		} else if err != nil {
			errs = append(errs, err)
		}
	}

	var removed []instance
	for _, i := range existing {
		if !wanted[i.Labels[labelNode]] {
			removed = append(removed, i)
		}
	}
	return slots, removed, errors.Join(errs...)
}

// CheckNodes checks that every node has, or can get, an instance. It changes nothing.
func (provider) CheckNodes(ctx context.Context, s *spec.Spec) error {
	a, err := newAPI(s)
	if err != nil {
		return err
	}
	_, _, err = plan(ctx, a, s)
	return err
}

// Changes describes what an apply would do to the instances, for plan.
func (provider) Changes(ctx context.Context, s *spec.Spec) ([]string, error) {
	a, err := newAPI(s)
	if err != nil {
		return nil, err
	}
	slots, removed, err := plan(ctx, a, s)
	if err != nil {
		return nil, err
	}
	var changes []string
	for _, sl := range slots {
		if sl.instance == nil {
			changes = append(changes, fmt.Sprintf("create the instance of %s (%s, operating system %s)", sl.node.Hostname, placement(sl.node), s.Image.ID))
		}
	}
	for _, i := range removed {
		changes = append(changes, fmt.Sprintf("delete instance %s (%s): no longer in %s", i.ID, i.Labels[labelNode], spec.FileName))
	}
	return changes, nil
}

// request is the instance creation of a node.
func request(s *spec.Spec, tenant string, image spec.Image, n spec.Node, userData string) createRequest {
	cfg := s.Cloud.NICo
	r := createRequest{
		Name:              n.Hostname,
		Description:       fmt.Sprintf("Node %s of cluster %s (elemental3-deploy)", n.Hostname, s.Cluster.Name),
		TenantID:          tenant,
		VPCID:             cfg.VPC,
		OperatingSystemID: image.ID,
		UserData:          userData,
		Labels:            map[string]string{labelCluster: s.Cluster.Name, labelNode: n.Hostname},
		SSHKeyGroupIDs:    cfg.SSHKeyGroups,
	}
	switch {
	case cfg.VPCPrefix != "":
		r.Interfaces = []interfaceRequest{{VPCPrefixID: cfg.VPCPrefix}}
	case cfg.Subnet != "":
		r.Interfaces = []interfaceRequest{{SubnetID: cfg.Subnet}}
	default:
		r.AutoNetwork = true
	}
	if n.Host != nil {
		r.MachineID = n.Host.Machine
	} else {
		r.InstanceTypeID = n.InstanceType
		r.MachineLabelSelector = n.HostSelector
	}
	return r
}

// ApplyNodes creates an instance for every node that has none: the operating system that
// installs Elemental, the node's Ignition config as user data, the cluster and node as labels.
// It waits until every instance is ready, then deletes the instances of nodes no longer in
// deploy.yaml. Existing instances are left alone: Ignition only runs at first boot.
func (provider) ApplyNodes(ctx context.Context, s *spec.Spec, image spec.Image, userData map[string]string, logger log.Logger) error {
	a, err := newAPI(s)
	if err != nil {
		return err
	}
	slots, removed, err := plan(ctx, a, s)
	if err != nil {
		return err
	}
	logger.Info("%s", describeSite(ctx, a, s))
	tenant, err := a.tenantID(ctx)
	if err != nil {
		return err
	}

	var todo []string
	nodes := map[string]string{}
	for _, sl := range slots {
		if sl.instance != nil {
			if strings.EqualFold(sl.instance.Status, statusError) {
				return fmt.Errorf("instance %s of %s is in error: %s (delete it to provision the node again)",
					sl.instance.ID, sl.node.Hostname, sl.instance.message())
			}
			if !strings.EqualFold(sl.instance.Status, statusReady) {
				todo = append(todo, sl.instance.ID) // an earlier apply's, still provisioning
				nodes[sl.instance.ID] = sl.node.Hostname
			}
			continue
		}
		created, err := a.createInstance(ctx, request(s, tenant, image, sl.node, userData[sl.node.Hostname]))
		if err != nil {
			return fmt.Errorf("creating the instance of %s: %w", sl.node.Hostname, err)
		}
		logger.Info("Provisioning %s: instance %s (%s)", sl.node.Hostname, created.ID, placement(sl.node))
		todo = append(todo, created.ID)
		nodes[created.ID] = sl.node.Hostname
	}
	if len(todo) > 0 {
		if err := waitReady(ctx, a, todo, nodes, logger); err != nil {
			return err
		}
	}

	// Scale down: nodes no longer in deploy.yaml. Their Kubernetes nodes are not drained or
	// deleted (as on the other providers).
	for _, i := range removed {
		logger.Warn("Node %s is no longer in %s: deleting instance %s (its Kubernetes node is not drained: "+
			"kubectl drain and kubectl delete node it)", i.Labels[labelNode], spec.FileName, i.ID)
	}
	if err := release(ctx, a, removed, logger); err != nil {
		return err
	}
	if len(todo) == 0 && len(removed) == 0 {
		logger.Info("Every node has its instance already")
	}
	return nil
}

// DestroyNodes deletes every instance of the cluster (NICo cleans the machines) and waits until
// they are gone, then deletes the shared cluster configuration if it was uploaded.
func (provider) DestroyNodes(ctx context.Context, s *spec.Spec, logger log.Logger) error {
	a, err := newAPI(s)
	if err != nil {
		return err
	}
	instances, err := ours(ctx, a, s)
	if err != nil {
		return err
	}
	logger.Info("%s", describeSite(ctx, a, s))
	if err := release(ctx, a, instances, logger); err != nil {
		return err
	}
	if u := clusterConfigURL(s); u != "" {
		if err := deleteClusterConfig(ctx, u); err != nil {
			logger.Warn("Could not delete the shared cluster configuration %s: %v", u, err)
		}
	}
	return nil
}

// release deletes instances and waits until they are gone.
func release(ctx context.Context, a api, instances []instance, logger log.Logger) error {
	if len(instances) == 0 {
		return nil
	}
	var ids []string
	nodes := map[string]string{}
	for _, i := range instances {
		if !strings.EqualFold(i.Status, statusTerminating) {
			if err := a.deleteInstance(ctx, i.ID); err != nil && !errors.Is(err, errNotFound) {
				return fmt.Errorf("deleting instance %s of %s: %w", i.ID, i.Labels[labelNode], err)
			}
		}
		logger.Info("Deleting instance %s of %s", i.ID, i.Labels[labelNode])
		ids = append(ids, i.ID)
		nodes[i.ID] = i.Labels[labelNode]
	}
	return waitGone(ctx, a, ids, nodes, logger)
}

// NodesExist reports whether the cluster has any instance.
func (provider) NodesExist(ctx context.Context, s *spec.Spec) (bool, error) {
	a, err := newAPI(s)
	if err != nil {
		return false, err
	}
	instances, err := ours(ctx, a, s)
	return len(instances) > 0, err
}

// waitReady polls instances until each is ready, showing their states; an instance in error
// fails it.
func waitReady(ctx context.Context, a api, ids []string, nodes map[string]string, logger log.Logger) error {
	return poll(ctx, ids, nodes, provisionTimeout, "ready", logger, func(id string) (string, bool, error) {
		i, err := a.getInstance(ctx, id)
		if err != nil {
			return "", false, err
		}
		switch {
		case strings.EqualFold(i.Status, statusError):
			return i.Status, false, fmt.Errorf("instance %s of %s failed: %s", id, nodes[id], i.message())
		case i.gone() || strings.EqualFold(i.Status, statusTerminating):
			return i.Status, false, fmt.Errorf("instance %s of %s is %s", id, nodes[id], strings.ToLower(i.Status))
		case strings.EqualFold(i.Status, statusReady):
			st := i.Status
			if addr := i.address(); addr != "" {
				st += " (" + addr + ")"
			}
			return st, true, nil
		}
		return i.Status, false, nil
	})
}

// waitGone polls instances until each is gone (not found, or terminated).
func waitGone(ctx context.Context, a api, ids []string, nodes map[string]string, logger log.Logger) error {
	return poll(ctx, ids, nodes, deleteTimeout, "gone", logger, func(id string) (string, bool, error) {
		i, err := a.getInstance(ctx, id)
		if errors.Is(err, errNotFound) {
			return "gone", true, nil
		}
		if err != nil {
			return "", false, err
		}
		return i.Status, i.gone(), nil
	})
}

// poll checks instances until check reports each done, logging state changes.
func poll(ctx context.Context, ids []string, nodes map[string]string, timeout time.Duration, goal string, logger log.Logger,
	check func(id string) (state string, done bool, err error)) error {
	names := func(ids []string) string {
		var out []string
		for _, id := range ids {
			out = append(out, nodes[id])
		}
		slices.Sort(out)
		return strings.Join(out, ", ")
	}
	spinner := progress.Start(logger, "waiting for "+names(ids))
	defer spinner.Stop()
	last := map[string]string{}
	deadline := time.Now().Add(timeout)
	for {
		var pending, status []string
		for _, id := range ids {
			st, done, err := check(id)
			if err != nil {
				return err
			}
			if st != last[id] {
				spinner.Log(func() { logger.Info("  %s: %s", nodes[id], st) })
				last[id] = st
			}
			if !done {
				pending = append(pending, id)
				status = append(status, nodes[id]+" "+st)
			}
		}
		if len(pending) == 0 {
			return nil
		}
		slices.Sort(status)
		spinner.Status("waiting for " + strings.Join(status, ", "))
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out after %s waiting for the instances of %s to be %s", timeout, names(pending), goal)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// clusterConfigClient uploads and deletes the shared configuration.
var clusterConfigClient = &http.Client{Timeout: 5 * time.Minute}

// UploadClusterConfig puts the shared configuration at its URL (HTTP PUT), where the nodes fetch
// it (verified by its SHA-512).
func (provider) UploadClusterConfig(ctx context.Context, s *spec.Spec, config []byte, logger log.Logger) error {
	u := clusterConfigURL(s)
	if u == "" {
		return errors.New("the configuration does not fit NICo's user data: set cloud.nico.clusterConfigURL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(config))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := clusterConfigClient.Do(req)
	if err != nil {
		return fmt.Errorf("uploading the cluster configuration to %s: %w", u, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("uploading the cluster configuration to %s: %s %s", u, resp.Status, strings.TrimSpace(string(body)))
	}
	logger.Info("Uploaded the shared cluster configuration (%.1f KiB) to %s", float64(len(config))/1024, u)
	return nil
}

func deleteClusterConfig(ctx context.Context, u string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	resp, err := clusterConfigClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode >= 200 && resp.StatusCode <= 299) {
		return nil
	}
	return fmt.Errorf("%s", resp.Status)
}
