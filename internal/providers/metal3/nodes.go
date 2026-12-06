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

package metal3

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/suse/elemental/v3/pkg/log"

	"github.com/suse/elemental-deploy/internal/kube"
	"github.com/suse/elemental-deploy/internal/progress"
	"github.com/suse/elemental-deploy/internal/spec"
)

const (
	// labelCluster marks the BareMetalHosts (and Secrets) of a cluster.
	labelCluster = "elemental-deploy.suse.com/cluster"
	// annotationNode is the node a BareMetalHost is.
	annotationNode = "elemental-deploy.suse.com/node"
	// annotationEnrolled marks a BareMetalHost elemental3-deploy enrolled: destroy removes it.
	annotationEnrolled = "elemental-deploy.suse.com/enrolled"
	fieldManager       = "elemental3-deploy"
)

// Polling of BareMetalHost states; tests shorten them.
var (
	pollInterval     = 15 * time.Second
	provisionTimeout = 60 * time.Minute
)

// api is what the provider does with the management cluster. Tests replace it.
type api interface {
	GetHost(ctx context.Context, name string) (*bmh, error)
	// ListHosts lists the BareMetalHosts matching a label selector ("k=v,k2=v2").
	ListHosts(ctx context.Context, selector string) ([]bmh, error)
	// CreateHost creates (or updates) a BareMetalHost by server-side apply.
	CreateHost(ctx context.Context, object map[string]any) error
	PatchHost(ctx context.Context, name string, patch any) error
	DeleteHost(ctx context.Context, name string) error
	ApplySecret(ctx context.Context, name, cluster string, data map[string]string) error
	DeleteSecret(ctx context.Context, name string) error
	Namespace() string
}

// errHostNotFound is a missing BareMetalHost.
var errHostNotFound = errors.New("not found")

// bmh is the part of a BareMetalHost the provider reads.
type bmh struct {
	Metadata struct {
		Name        string            `json:"name"`
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		BootMACAddress string `json:"bootMACAddress"`
		BMC            struct {
			Address string `json:"address"`
		} `json:"bmc"`
		Image *struct {
			URL string `json:"url"`
		} `json:"image"`
		ConsumerRef *struct {
			Kind string `json:"kind"`
			Name string `json:"name"`
		} `json:"consumerRef"`
	} `json:"spec"`
	Status struct {
		Provisioning struct {
			State string `json:"state"`
		} `json:"provisioning"`
		OperationalStatus string `json:"operationalStatus"`
		ErrorType         string `json:"errorType"`
		ErrorMessage      string `json:"errorMessage"`
	} `json:"status"`
}

func (h *bmh) state() string { return h.Status.Provisioning.State }

// failed is the host's error, "" when none.
func (h *bmh) failed() string {
	if h.Status.OperationalStatus != "error" && h.Status.ErrorType == "" {
		return ""
	}
	return strings.TrimSpace(h.Status.ErrorType + ": " + h.Status.ErrorMessage)
}

// newAPI connects to the management cluster of deploy.yaml. Tests replace it.
var newAPI = func(s *spec.Spec) (api, error) {
	m := s.Cloud.Metal3
	if m == nil {
		m = &spec.Metal3{}
	}
	c, err := kube.Load(m.Kubeconfig, m.Context)
	if err != nil {
		return nil, fmt.Errorf("the Metal3 management cluster (cloud.metal3.kubeconfig): %w", err)
	}
	ns := m.Namespace
	if ns == "" {
		ns = "default"
	}
	return kubeAPI{c: c, ns: ns}, nil
}

type kubeAPI struct {
	c  *kube.Client
	ns string
}

func (k kubeAPI) Namespace() string { return k.ns }

func (k kubeAPI) hosts() string {
	return "/apis/metal3.io/v1alpha1/namespaces/" + url.PathEscape(k.ns) + "/baremetalhosts"
}

func (k kubeAPI) secret(name string) string {
	return "/api/v1/namespaces/" + url.PathEscape(k.ns) + "/secrets/" + url.PathEscape(name)
}

func (k kubeAPI) GetHost(ctx context.Context, name string) (*bmh, error) {
	var h bmh
	if err := k.c.Get(ctx, k.hosts()+"/"+url.PathEscape(name), &h); err != nil {
		if errors.Is(err, kube.ErrNotFound) {
			return nil, fmt.Errorf("BareMetalHost %s in namespace %s: %w", name, k.ns, errHostNotFound)
		}
		return nil, err
	}
	return &h, nil
}

func (k kubeAPI) ListHosts(ctx context.Context, selector string) ([]bmh, error) {
	var list struct {
		Items []bmh `json:"items"`
	}
	err := k.c.Get(ctx, k.hosts()+"?labelSelector="+url.QueryEscape(selector), &list)
	return list.Items, err
}

func (k kubeAPI) CreateHost(ctx context.Context, object map[string]any) error {
	name := object["metadata"].(map[string]any)["name"].(string)
	return k.c.Apply(ctx, k.hosts()+"/"+url.PathEscape(name), fieldManager, object)
}

func (k kubeAPI) PatchHost(ctx context.Context, name string, patch any) error {
	return k.c.MergePatch(ctx, k.hosts()+"/"+url.PathEscape(name), patch)
}

func (k kubeAPI) DeleteHost(ctx context.Context, name string) error {
	return k.c.Delete(ctx, k.hosts()+"/"+url.PathEscape(name))
}

func (k kubeAPI) ApplySecret(ctx context.Context, name, cluster string, data map[string]string) error {
	encoded := map[string]string{}
	for key, v := range data {
		encoded[key] = base64.StdEncoding.EncodeToString([]byte(v))
	}
	return k.c.Apply(ctx, k.secret(name), fieldManager, map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"type":       "Opaque",
		"metadata":   map[string]any{"name": name, "namespace": k.ns, "labels": map[string]string{labelCluster: cluster}},
		"data":       encoded,
	})
}

func (k kubeAPI) DeleteSecret(ctx context.Context, name string) error {
	return k.c.Delete(ctx, k.secret(name))
}

// userDataSecret is the Secret holding a node's Ignition config; bmcSecret the one holding the
// BMC credentials of a host elemental3-deploy enrolled.
func userDataSecret(node string) string { return node + "-userdata" }
func bmcSecret(host string) string      { return host + "-bmc" }

func clusterSelector(cluster string) string { return labelCluster + "=" + cluster }

// selector is a label selector of match labels, in a stable order.
func selector(labels map[string]string) string {
	var parts []string
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		parts = append(parts, k+"="+labels[k])
	}
	return strings.Join(parts, ",")
}

// slot is a node and the BareMetalHost it is, or is to be, provisioned on.
type slot struct {
	node spec.Node
	host string
	// enrol is the server to enrol as host, when its BareMetalHost does not exist yet.
	enrol *spec.Host
	// provision is set when the host is not provisioned yet.
	provision bool
	// adopted is set for a server to enrol that was enrolled already, under another name.
	adopted bool
	// pending is set for a host on its way to available (being registered, inspected, cleaned):
	// apply waits for it.
	pending bool
}

// pendingStates are the states a free host passes through on its way to available.
var pendingStates = []string{"registering", "inspecting", "preparing", "deprovisioning"}

// hostState is a host's provisioning state, for messages.
func hostState(ctx context.Context, a api, name string) string {
	if h, err := a.GetHost(ctx, name); err == nil {
		return h.state()
	}
	return "unknown"
}

// sameMAC compares MAC addresses, ignoring case.
func sameMAC(a, b string) bool { return a != "" && strings.EqualFold(a, b) }

// plan decides the host of every node and checks it, changing nothing: the cluster's hosts keep
// their nodes, listed hosts are used as named, servers to enrol get the node's hostname (or
// their bmh name), and nodes of a host selector get available matching hosts no other node has.
// Every problem is reported at once.
func plan(ctx context.Context, a api, s *spec.Spec) ([]slot, error) {
	ours, err := a.ListHosts(ctx, clusterSelector(s.Cluster.Name))
	if err != nil {
		return nil, err
	}
	byNode := map[string]*bmh{}
	for i := range ours {
		byNode[ours[i].Metadata.Annotations[annotationNode]] = &ours[i]
	}

	var slots []slot
	var errs []error
	taken := map[string]bool{}
	for _, n := range s.Nodes() {
		sl := slot{node: n}
		switch {
		case byNode[n.Hostname] != nil:
			sl.host = byNode[n.Hostname].Metadata.Name
			if n.Host != nil && n.Host.BMC == "" && n.Host.BMH != sl.host {
				errs = append(errs, fmt.Errorf("node %s is on BareMetalHost %s, not %s: hosts cannot change places", n.Hostname, sl.host, n.Host.BMH))
			}
		case n.Host != nil && n.Host.BMC != "":
			sl.host = n.Host.BMH
			if sl.host == "" {
				sl.host = n.Hostname
			}
			sl.enrol = n.Host
		case n.Host != nil:
			sl.host = n.Host.BMH
		}
		if sl.host != "" {
			taken[sl.host] = true
		}
		slots = append(slots, sl)
	}

	// Servers to enrol that are enrolled already (another BareMetalHost with the same boot MAC or
	// BMC address): used as they are, as with bmh:. Ironic would refuse a second enrolment.
	var all []bmh
	for i := range slots {
		sl := &slots[i]
		if sl.enrol == nil {
			continue
		}
		if all == nil {
			if all, err = a.ListHosts(ctx, ""); err != nil {
				return nil, err
			}
		}
		for _, h := range all {
			if h.Metadata.Name == sl.host {
				continue // a name clash: checked below
			}
			if sameMAC(h.Spec.BootMACAddress, sl.enrol.BootMACAddress) || (h.Spec.BMC.Address != "" && h.Spec.BMC.Address == sl.enrol.BMC) {
				delete(taken, sl.host)
				sl.host, sl.enrol, sl.adopted = h.Metadata.Name, nil, true
				taken[sl.host] = true
				break
			}
		}
	}

	// Host selectors: available, unclaimed matching hosts, by name.
	for i := range slots {
		sl := &slots[i]
		if sl.host != "" || sl.node.HostSelector == nil {
			continue
		}
		candidates, err := a.ListHosts(ctx, selector(sl.node.HostSelector))
		if err != nil {
			return nil, err
		}
		slices.SortFunc(candidates, func(x, y bmh) int { return strings.Compare(x.Metadata.Name, y.Metadata.Name) })
		for _, c := range candidates {
			free := c.state() == "available" || slices.Contains(pendingStates, c.state())
			if !taken[c.Metadata.Name] && free && c.failed() == "" && c.Spec.ConsumerRef == nil && c.Metadata.Labels[labelCluster] == "" {
				sl.host = c.Metadata.Name
				taken[sl.host] = true
				break
			}
		}
		if sl.host == "" {
			errs = append(errs, fmt.Errorf("no available BareMetalHost matching %s is left for node %s", selector(sl.node.HostSelector), sl.node.Hostname))
		}
	}

	for i := range slots {
		sl := &slots[i]
		if sl.host == "" {
			continue
		}
		h, err := a.GetHost(ctx, sl.host)
		switch {
		case errors.Is(err, errHostNotFound) && sl.enrol != nil:
			sl.provision = true // enrolled, then provisioned
			continue
		case err != nil:
			errs = append(errs, err)
			continue
		}
		if sl.enrol != nil && h.Metadata.Labels[labelCluster] != s.Cluster.Name {
			errs = append(errs, fmt.Errorf("a BareMetalHost named %s exists already: name the server to enrol differently (bmh:), or use the existing one (bmh: without bmc)", sl.host))
			continue
		}
		sl.enrol = nil // exists
		pending, err := checkHost(h, s.Cluster.Name, sl.node.Hostname)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		sl.provision = h.Spec.Image == nil
		sl.pending = pending
	}
	return slots, errors.Join(errs...)
}

// checkHost checks that a BareMetalHost can be (or is) the node's. pending is set when it is on
// its way to available: to be waited for.
func checkHost(h *bmh, cluster, node string) (pending bool, err error) {
	name, owner := h.Metadata.Name, h.Metadata.Labels[labelCluster]
	if msg := h.failed(); msg != "" && h.Spec.Image == nil {
		return false, fmt.Errorf("BareMetalHost %s is in error: %s (kubectl describe bmh %s)", name, msg, name)
	}
	switch {
	case owner == cluster && h.Metadata.Annotations[annotationNode] != node:
		return false, fmt.Errorf("BareMetalHost %s is node %s of this cluster, not %s", name, h.Metadata.Annotations[annotationNode], node)
	case owner == cluster && h.Spec.Image != nil:
		return false, nil // provisioned already
	case owner != "" && owner != cluster:
		return false, fmt.Errorf("BareMetalHost %s belongs to cluster %s", name, owner)
	case owner == "" && h.Spec.ConsumerRef != nil:
		return false, fmt.Errorf("BareMetalHost %s is in use by %s %s", name, h.Spec.ConsumerRef.Kind, h.Spec.ConsumerRef.Name)
	case h.state() == "available":
		return false, nil
	case slices.Contains(pendingStates, h.state()):
		return true, nil
	}
	return false, fmt.Errorf("BareMetalHost %s is %q, not available: only enrolled hosts that are, or are becoming, available can be provisioned", name, h.state())
}

// CheckNodes checks that every node has a host it can be provisioned on, and the BMC credentials
// of the servers to enrol. It changes nothing.
func (provider) CheckNodes(ctx context.Context, s *spec.Spec) error {
	a, err := newAPI(s)
	if err != nil {
		return err
	}
	slots, err := plan(ctx, a, s)
	if err != nil {
		return err
	}
	if err := checkCredentials(s, slots); err != nil {
		return err
	}
	return nil
}

// Changes describes what an apply would do to the hosts, for plan.
func (provider) Changes(ctx context.Context, s *spec.Spec) ([]string, error) {
	a, err := newAPI(s)
	if err != nil {
		return nil, err
	}
	slots, err := plan(ctx, a, s)
	if err != nil {
		return nil, err
	}
	var changes []string
	for _, sl := range slots {
		switch {
		case sl.enrol != nil:
			changes = append(changes, fmt.Sprintf("enrol %s as BareMetalHost %s and provision it", sl.node.Hostname, sl.host))
		case sl.provision:
			change := fmt.Sprintf("provision %s on BareMetalHost %s", sl.node.Hostname, sl.host)
			if sl.adopted {
				change += " (its server is enrolled already)"
			}
			if sl.pending {
				change += " once it is available (now " + hostState(ctx, a, sl.host) + ")"
			}
			changes = append(changes, change)
		}
	}
	removed, err := removedHosts(ctx, a, s)
	if err != nil {
		return nil, err
	}
	for _, h := range removed {
		changes = append(changes, fmt.Sprintf("deprovision %s (BareMetalHost %s): no longer in %s", h.Metadata.Annotations[annotationNode], h.Metadata.Name, spec.FileName))
	}
	return changes, nil
}

func checkCredentials(s *spec.Spec, slots []slot) error {
	var creds *credentials
	for _, sl := range slots {
		if sl.enrol == nil {
			continue
		}
		if creds == nil {
			var err error
			if creds, err = loadCredentials(s); err != nil {
				return err
			}
		}
		if _, err := creds.For(sl.enrol.BMC); err != nil {
			return err
		}
	}
	return nil
}

// ApplyNodes enrols the servers to enrol and waits until Metal3 inspected them, then provisions
// every host not provisioned yet: a Secret with the node's Ignition config, and on its
// BareMetalHost the image, that Secret as user data, power on, root device hints, the cluster
// label and a consumer reference (so that nothing else claims it). It waits until every host is
// provisioned. Provisioned hosts are left alone: Ignition only runs at first boot.
func (provider) ApplyNodes(ctx context.Context, s *spec.Spec, image spec.Image, userData map[string]string, logger log.Logger) error {
	a, err := newAPI(s)
	if err != nil {
		return err
	}
	slots, err := plan(ctx, a, s)
	if err != nil {
		return err
	}
	if err := checkCredentials(s, slots); err != nil {
		return err
	}

	// Enrol, and wait for the enrolled hosts (also those of an interrupted earlier apply).
	var enrolled []string
	for _, sl := range slots {
		if sl.adopted && sl.provision {
			logger.Info("The server of %s is enrolled already, as BareMetalHost %s: using it", sl.node.Hostname, sl.host)
		}
		if sl.enrol != nil {
			if err := enrol(ctx, a, s, sl); err != nil {
				return err
			}
			logger.Info("Enrolling %s as BareMetalHost %s (%s)", sl.node.Hostname, sl.host, sl.enrol.BMC)
			enrolled = append(enrolled, sl.host)
			continue
		}
		if sl.provision && sl.pending {
			enrolled = append(enrolled, sl.host)
		}
	}
	if len(enrolled) > 0 {
		logger.Info("Waiting while Metal3 registers and inspects %s (several minutes)", strings.Join(enrolled, ", "))
		if err := wait(ctx, a, enrolled, "available", logger); err != nil {
			return err
		}
	}

	var todo []string
	for _, sl := range slots {
		if !sl.provision {
			continue
		}
		if err := provision(ctx, a, s, sl, image, userData[sl.node.Hostname]); err != nil {
			return err
		}
		logger.Info("Provisioning %s on BareMetalHost %s", sl.node.Hostname, sl.host)
		todo = append(todo, sl.host)
	}
	if len(todo) > 0 {
		if err := wait(ctx, a, todo, "provisioned", logger); err != nil {
			return err
		}
	}

	// Scale down: nodes no longer in deploy.yaml. Their Kubernetes nodes are not drained or
	// deleted (as on the other providers).
	removed, err := removedHosts(ctx, a, s)
	if err != nil {
		return err
	}
	for _, h := range removed {
		logger.Warn("Node %s is no longer in %s: deprovisioning BareMetalHost %s (its Kubernetes node is not drained: "+
			"kubectl drain and kubectl delete node it)", h.Metadata.Annotations[annotationNode], spec.FileName, h.Metadata.Name)
	}
	if err := release(ctx, a, removed, logger); err != nil {
		return err
	}
	if len(todo) == 0 && len(removed) == 0 {
		logger.Info("Every host is provisioned already")
	}
	return nil
}

// enrol creates a server's BMC credentials Secret and BareMetalHost, marked as the cluster's and
// as enrolled by elemental3-deploy.
func enrol(ctx context.Context, a api, s *spec.Spec, sl slot) error {
	creds, err := loadCredentials(s)
	if err != nil {
		return err
	}
	cred, err := creds.For(sl.enrol.BMC)
	if err != nil {
		return err
	}
	if err := a.ApplySecret(ctx, bmcSecret(sl.host), s.Cluster.Name, map[string]string{"username": cred.Username, "password": cred.Password}); err != nil {
		return fmt.Errorf("the BMC credentials of %s: %w", sl.host, err)
	}
	hostSpec := map[string]any{
		"online":         true,
		"bootMode":       "UEFI",
		"bootMACAddress": sl.enrol.BootMACAddress,
		"bmc": map[string]any{
			"address":                        sl.enrol.BMC,
			"credentialsName":                bmcSecret(sl.host),
			"disableCertificateVerification": !sl.enrol.VerifyBMCCertificate,
		},
	}
	if sl.node.RootDeviceHints != nil {
		hostSpec["rootDeviceHints"] = sl.node.RootDeviceHints
	}
	err = a.CreateHost(ctx, map[string]any{
		"apiVersion": "metal3.io/v1alpha1",
		"kind":       "BareMetalHost",
		"metadata": map[string]any{
			"name":        sl.host,
			"namespace":   a.Namespace(),
			"labels":      map[string]string{labelCluster: s.Cluster.Name},
			"annotations": map[string]string{annotationNode: sl.node.Hostname, annotationEnrolled: "true"},
		},
		"spec": hostSpec,
	})
	if err != nil {
		return fmt.Errorf("enrolling BareMetalHost %s: %w", sl.host, err)
	}
	return nil
}

// provision writes the node's user data Secret and sets the BareMetalHost to provision it.
func provision(ctx context.Context, a api, s *spec.Spec, sl slot, image spec.Image, userData string) error {
	secret := userDataSecret(sl.node.Hostname)
	if err := a.ApplySecret(ctx, secret, s.Cluster.Name, map[string]string{"userData": userData}); err != nil {
		return fmt.Errorf("the user data of %s: %w", sl.node.Hostname, err)
	}
	imageSpec := map[string]any{"url": image.ID, "checksum": image.Checksum}
	if t := checksumType(image.Checksum); t != "" {
		imageSpec["checksumType"] = t
	}
	if f := imageFormat(image.ID); f != "" {
		imageSpec["format"] = f
	}
	hostSpec := map[string]any{
		"online":      true,
		"image":       imageSpec,
		"userData":    map[string]string{"name": secret, "namespace": a.Namespace()},
		"consumerRef": map[string]string{"apiVersion": "v1", "kind": "Secret", "name": secret, "namespace": a.Namespace()},
	}
	if sl.node.RootDeviceHints != nil {
		hostSpec["rootDeviceHints"] = sl.node.RootDeviceHints
	}
	patch := map[string]any{
		"metadata": map[string]any{
			"labels":      map[string]string{labelCluster: s.Cluster.Name},
			"annotations": map[string]string{annotationNode: sl.node.Hostname},
		},
		"spec": hostSpec,
	}
	if err := a.PatchHost(ctx, sl.host, patch); err != nil {
		return fmt.Errorf("provisioning BareMetalHost %s: %w", sl.host, err)
	}
	return nil
}

// DestroyNodes deprovisions the cluster's hosts (Ironic cleans their disks) and waits until they
// are available again. Hosts an admin enrolled are released (label, annotation, consumer
// reference removed) and stay enrolled; hosts elemental3-deploy enrolled are removed, with their
// BMC credentials. The user data Secrets are deleted.
func (provider) DestroyNodes(ctx context.Context, s *spec.Spec, logger log.Logger) error {
	a, err := newAPI(s)
	if err != nil {
		return err
	}
	hosts, err := a.ListHosts(ctx, clusterSelector(s.Cluster.Name))
	if err != nil {
		return err
	}
	return release(ctx, a, hosts, logger)
}

// release deprovisions hosts of the cluster as DestroyNodes describes.
func release(ctx context.Context, a api, hosts []bmh, logger log.Logger) error {
	if len(hosts) == 0 {
		return nil
	}
	var names, removed []string
	nodes := map[string]string{}
	for _, h := range hosts {
		name, node := h.Metadata.Name, h.Metadata.Annotations[annotationNode]
		nodes[name] = node
		patch := map[string]any{"spec": map[string]any{"image": nil, "userData": nil, "consumerRef": nil}}
		enrolled := h.Metadata.Annotations[annotationEnrolled] == "true"
		if enrolled {
			// Still marked as the cluster's until removed, so that an interrupted run finds it.
			removed = append(removed, name)
		} else {
			patch["metadata"] = map[string]any{
				"labels":      map[string]any{labelCluster: nil},
				"annotations": map[string]any{annotationNode: nil},
			}
		}
		if h.Spec.Image == nil && enrolled {
			continue // never provisioned: removed below without deprovisioning
		}
		if err := a.PatchHost(ctx, name, patch); err != nil {
			return fmt.Errorf("deprovisioning BareMetalHost %s: %w", name, err)
		}
		logger.Info("Deprovisioning %s (BareMetalHost %s)", node, name)
		names = append(names, name)
	}
	if len(names) > 0 {
		if err := wait(ctx, a, names, "available", logger); err != nil {
			return err
		}
	}
	for _, name := range removed {
		logger.Info("Removing BareMetalHost %s (enrolled for %s)", name, nodes[name])
		if err := a.DeleteHost(ctx, name); err != nil {
			return fmt.Errorf("removing BareMetalHost %s: %w", name, err)
		}
		if err := a.DeleteSecret(ctx, bmcSecret(name)); err != nil {
			logger.Warn("Could not delete the BMC credentials of %s: %v", name, err)
		}
	}
	for _, node := range nodes {
		if node == "" {
			continue
		}
		if err := a.DeleteSecret(ctx, userDataSecret(node)); err != nil {
			logger.Warn("Could not delete the user data Secret of %s: %v", node, err)
		}
	}
	return nil
}

// removedHosts are the cluster's hosts whose node is no longer in deploy.yaml (a smaller pool, a
// host taken out, a pool removed).
func removedHosts(ctx context.Context, a api, s *spec.Spec) ([]bmh, error) {
	ours, err := a.ListHosts(ctx, clusterSelector(s.Cluster.Name))
	if err != nil {
		return nil, err
	}
	wanted := map[string]bool{}
	for _, n := range s.Nodes() {
		wanted[n.Hostname] = true
	}
	var removed []bmh
	for _, h := range ours {
		if !wanted[h.Metadata.Annotations[annotationNode]] {
			removed = append(removed, h)
		}
	}
	return removed, nil
}

// NodesExist reports whether any host is the cluster's.
func (provider) NodesExist(ctx context.Context, s *spec.Spec) (bool, error) {
	a, err := newAPI(s)
	if err != nil {
		return false, err
	}
	hosts, err := a.ListHosts(ctx, clusterSelector(s.Cluster.Name))
	return len(hosts) > 0, err
}

// wait polls hosts until each reaches state, showing their states; a host in error fails it.
func wait(ctx context.Context, a api, hosts []string, state string, logger log.Logger) error {
	spinner := progress.Start(logger, "waiting for "+strings.Join(hosts, ", "))
	defer spinner.Stop()
	last := map[string]string{}
	deadline := time.Now().Add(provisionTimeout)
	for {
		var pending, status []string
		for _, name := range hosts {
			h, err := a.GetHost(ctx, name)
			if err != nil {
				return err
			}
			if msg := h.failed(); msg != "" {
				return fmt.Errorf("BareMetalHost %s failed: %s (kubectl describe bmh %s -n %s)", name, msg, name, a.Namespace())
			}
			st := h.state()
			if st != last[name] {
				spinner.Log(func() { logger.Info("  %s: %s", name, st) })
				last[name] = st
			}
			if st != state {
				pending = append(pending, name)
				status = append(status, name+" "+st)
			}
		}
		if len(pending) == 0 {
			return nil
		}
		slices.Sort(status)
		spinner.Status("waiting for " + strings.Join(status, ", "))
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out after %s waiting for %s to be %s", provisionTimeout, strings.Join(pending, ", "), state)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}
