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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"text/template"
	"time"

	"github.com/suse/elemental/v3/pkg/log"

	"github.com/suse/elemental-deploy/internal/spec"
)

const base = `cluster: {name: lab}
cloud: {provider: nico, nico: {endpoint: "ENDPOINT", org: org-1, vpc: vpc-1}}
network: {apiVIP: 192.168.126.20, ingressVIP: 192.168.126.21}
controlPlane: {count: 1, instanceType: lab-x86}
pools: [{name: worker, count: 2, instanceType: lab-x86}]
image: {mode: prebuilt, id: os-1}
`

func parse(t *testing.T, yaml string) *spec.Spec {
	t.Helper()
	s, err := spec.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestValidate(t *testing.T) {
	if err := (provider{}).Validate(parse(t, strings.Replace(base, "ENDPOINT", "https://nico.example.com", 1))); err != nil {
		t.Fatalf("valid spec rejected: %v", err)
	}
	valid := strings.Replace(base, "ENDPOINT", "https://nico.example.com", 1)
	for name, change := range map[string][2]string{
		"no endpoint":    {`endpoint: "https://nico.example.com"`, `endpoint: ""`},
		"no vpc":         {"vpc: vpc-1", "vpc: ''"},
		"prefix+subnet":  {"vpc: vpc-1", "vpc: vpc-1, vpcPrefix: p, subnet: s"},
		"bad config url": {"vpc: vpc-1", "vpc: vpc-1, clusterConfigURL: s3://bucket"},
		"bad arch":       {"vpc: vpc-1", "vpc: vpc-1, arch: riscv"},
		"no type":        {"controlPlane: {count: 1, instanceType: lab-x86}", "controlPlane: {count: 1, hostSelector: {matchLabels: {a: b}}}"},
		"bmh":            {"controlPlane: {count: 1, instanceType: lab-x86}", "controlPlane: {hosts: [{bmh: x}]}"},
		"type+hosts":     {"controlPlane: {count: 1, instanceType: lab-x86}", "controlPlane: {instanceType: t, hosts: [{machine: m}]}"},
		"vip":            {"apiVIP: 192.168.126.20", "apiVIP: nope"},
		"build":          {"mode: prebuilt", "mode: build"},
		"url image":      {"id: os-1", "id: http://x/e.iso"},
		"no image":       {"id: os-1", "id: ''"},
		"checksum":       {"id: os-1", "id: os-1, checksum: abc"},
		"metal3 too":     {"vpc: vpc-1}", "vpc: vpc-1}, metal3: {}"},
	} {
		s, err := spec.Parse([]byte(strings.Replace(valid, change[0], change[1], 1)))
		if err == nil {
			err = provider{}.Validate(s)
		}
		if err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	// Listed machines and selectors are valid.
	for _, cp := range []string{"controlPlane: {hosts: [{machine: m-1}]}", "controlPlane: {count: 1, instanceType: t, hostSelector: {matchLabels: {rack: r1}}}"} {
		s := parse(t, strings.Replace(valid, "controlPlane: {count: 1, instanceType: lab-x86}", cp, 1))
		if err := (provider{}).Validate(s); err != nil {
			t.Errorf("%s rejected: %v", cp, err)
		}
	}
}

func TestEndpointsAndInfra(t *testing.T) {
	s := parse(t, strings.Replace(base, "vpc: vpc-1}", "vpc: vpc-1, arch: arm64, clusterConfigURL: http://h:8090/clusters/}", 1))
	ph := provider{}.PlaceholderInfra(s)
	if ph.Endpoints.APIVIP != "192.168.126.20" || ph.Endpoints.APIVIPMode != "managed" || ph.Platform != "linux/arm64" ||
		ph.ClusterConfigURL != "http://h:8090/clusters/lab/cluster.ign" {
		t.Errorf("unexpected placeholder infra %+v", ph)
	}
	vars := provider{}.InfraVars(s)
	out := map[string]json.RawMessage{}
	for k, v := range vars {
		out[k], _ = json.Marshal(v)
	}
	infra, err := provider{}.Infra(out)
	if err != nil || infra.ClusterConfigURL != ph.ClusterConfigURL || infra.Endpoints.IngressHost != "192.168.126.21.sslip.io" {
		t.Errorf("unexpected infra %+v (%v)", infra, err)
	}
	delete(out, "cluster_config_url") // an older infra state
	if infra, err := (provider{}).Infra(out); err != nil || infra.ClusterConfigURL != "" {
		t.Errorf("unexpected infra without cluster_config_url %+v (%v)", infra, err)
	}
	if _, _, err := (provider{}).EncodeUserData(make([]byte, userDataLimit+1)); err == nil || !strings.Contains(err.Error(), "clusterConfigURL") {
		t.Errorf("expected the user data limit, got %v", err)
	}
}

func TestSpecTemplate(t *testing.T) {
	var buf bytes.Buffer
	if err := template.Must(template.New("").Parse(provider{}.SpecTemplate())).Execute(&buf, map[string]any{
		"Name": "lab", "NICoEndpoint": "http://192.168.126.1:8090", "NICoOrg": "lab", "NICoVPC": "vpc-lab",
		"ControlPlanes": 1, "ControlPlaneType": "lab-x86",
		"Pools":  []map[string]any{{"Name": "worker", "Count": 2, "InstanceType": "lab-x86"}},
		"APIVIP": "192.168.126.20", "IngressVIP": "192.168.126.21", "ImageID": "os-elemental",
	}); err != nil {
		t.Fatal(err)
	}
	s, err := spec.Parse(buf.Bytes())
	if err != nil {
		t.Fatalf("%v\n%s", err, buf.String())
	}
	if err := (provider{}).Validate(s); err != nil {
		t.Errorf("init's deploy.yaml must be valid: %v\n%s", err, buf.String())
	}
	if n := s.Nodes(); len(n) != 3 || n[2].InstanceType != "lab-x86" {
		t.Errorf("unexpected nodes %+v", n)
	}
	// examples/nico-lab/08-cluster.sh sets it.
	if c := strings.Count(buf.String(), "\n    # clusterConfigURL: "); c != 1 {
		t.Errorf("deploy.yaml must have one commented clusterConfigURL line, has %d", c)
	}

	// Machines picked by ID: init --control-plane-hosts m-1 --pool worker=m-2,m-3.
	buf.Reset()
	if err := template.Must(template.New("").Parse(provider{}.SpecTemplate())).Execute(&buf, map[string]any{
		"Name": "lab", "NICoEndpoint": "http://192.168.126.1:8090", "NICoOrg": "lab", "NICoVPC": "vpc-lab",
		"ControlPlanes": 1, "ControlPlaneHosts": []string{"m-1"}, "NICoClusterConfigURL": "http://192.168.126.1:8090/public/blobs/clusters",
		"Pools":  []map[string]any{{"Name": "worker", "Hosts": []string{"m-2", "m-3"}}},
		"APIVIP": "192.168.126.20", "IngressVIP": "192.168.126.21", "ImageID": "os-elemental",
	}); err != nil {
		t.Fatal(err)
	}
	if s, err = spec.Parse(buf.Bytes()); err != nil {
		t.Fatalf("%v\n%s", err, buf.String())
	}
	if err := (provider{}).Validate(s); err != nil {
		t.Errorf("init's deploy.yaml with machines must be valid: %v\n%s", err, buf.String())
	}
	if s.Cloud.NICo.ClusterConfigURL != "http://192.168.126.1:8090/public/blobs/clusters" {
		t.Errorf("clusterConfigURL %q\n%s", s.Cloud.NICo.ClusterConfigURL, buf.String())
	}
	var machines []string
	for _, n := range s.Nodes() {
		if n.Host != nil {
			machines = append(machines, n.Host.Machine)
		}
	}
	if !reflect.DeepEqual(machines, []string{"m-1", "m-2", "m-3"}) {
		t.Errorf("nodes on machines %v, want m-1, m-2, m-3\n%s", machines, buf.String())
	}
}

// fakeNICo is NICo's REST API for org-1: instances move one status further at every read
// (Pending, Provisioning, Ready), deleted ones are gone after one read.
type fakeNICo struct {
	t         *testing.T
	mu        sync.Mutex
	token     string
	instances map[string]*instance
	machines  map[string]*machine
	types     map[string]int // usable machines per instance type
	creates   []createRequest
	deletes   []string
	next      int
	failNode  string // instances of this node go to Error
}

func newFake(t *testing.T) (*fakeNICo, *httptest.Server) {
	f := &fakeNICo{t: t, instances: map[string]*instance{}, machines: map[string]*machine{},
		types: map[string]int{"lab-x86": 3}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeNICo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	if f.token != "" && r.Header.Get("Authorization") != "Bearer "+f.token {
		reply(http.StatusUnauthorized, map[string]string{"message": "an access token is required"})
		return
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/v2/org/org-1/nico")
	if !ok {
		reply(http.StatusNotFound, map[string]string{"message": "unknown org"})
		return
	}
	switch {
	case r.Method == http.MethodGet && path == "/tenant/current":
		reply(http.StatusOK, map[string]string{"id": "tenant-1"})
	case r.Method == http.MethodGet && path == "/vpc/vpc-1":
		reply(http.StatusOK, map[string]string{"id": "vpc-1", "name": "lab-vpc"})
	case r.Method == http.MethodGet && path == "/operating-system/os-1":
		reply(http.StatusOK, map[string]string{"id": "os-1"})
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/instance/type/"):
		id := strings.TrimPrefix(path, "/instance/type/")
		n, ok := f.types[id]
		if !ok {
			reply(http.StatusNotFound, map[string]string{"message": "instance type not found"})
			return
		}
		reply(http.StatusOK, map[string]any{"id": id, "allocationStats": map[string]int{"unusedUsable": n}})
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/machine/"):
		m, ok := f.machines[strings.TrimPrefix(path, "/machine/")]
		if !ok {
			reply(http.StatusNotFound, map[string]string{"message": "machine not found"})
			return
		}
		reply(http.StatusOK, m)
	case r.Method == http.MethodGet && path == "/instance":
		if r.URL.Query().Get("vpcId") != "vpc-1" {
			f.t.Errorf("instances listed without the VPC: %s", r.URL.RawQuery)
		}
		var list []instance
		for _, id := range slices.Sorted(mapsKeys(f.instances)) {
			list = append(list, *f.instances[id])
		}
		if r.URL.Query().Get("pageNumber") != "1" {
			list = nil
		}
		reply(http.StatusOK, list)
	case r.Method == http.MethodPost && path == "/instance":
		var req createRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			reply(http.StatusBadRequest, map[string]string{"message": "malformed"})
			return
		}
		f.creates = append(f.creates, req)
		f.next++
		id := fmt.Sprintf("inst-%d", f.next)
		i := &instance{ID: id, Name: req.Name, Status: "Pending", Labels: req.Labels, OperatingSystemID: &req.OperatingSystemID}
		if req.MachineID != "" {
			i.MachineID = &req.MachineID
			f.machines[req.MachineID].InstanceID = &id
		}
		f.instances[id] = i
		reply(http.StatusCreated, i)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/instance/"):
		i, ok := f.instances[strings.TrimPrefix(path, "/instance/")]
		if !ok {
			reply(http.StatusNotFound, map[string]string{"message": "instance not found"})
			return
		}
		switch i.Status {
		case "Pending":
			i.Status = "Provisioning"
		case "Provisioning":
			if i.Labels[labelNode] == f.failNode {
				msg := "PXE boot failed"
				i.Status, i.StatusHistory = "Error", []statusDetail{{Status: "Error", Message: &msg}}
			} else {
				i.Status, i.Interfaces = "Ready", []iface{{IPAddresses: []string{"192.168.126." + strings.TrimPrefix(i.ID, "inst-")}}}
			}
		case "Terminating":
			delete(f.instances, i.ID)
		}
		reply(http.StatusOK, i)
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/instance/"):
		id := strings.TrimPrefix(path, "/instance/")
		i, ok := f.instances[id]
		if !ok {
			reply(http.StatusNotFound, map[string]string{"message": "instance not found"})
			return
		}
		f.deletes = append(f.deletes, id)
		i.Status = "Terminating"
		reply(http.StatusAccepted, map[string]string{})
	default:
		reply(http.StatusNotFound, map[string]string{"message": "no route " + r.Method + " " + path})
	}
}

func mapsKeys[V any](m map[string]V) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

func setup(t *testing.T, yaml string) (*fakeNICo, *spec.Spec) {
	t.Helper()
	pollInterval = time.Millisecond
	t.Setenv("HOME", t.TempDir())
	t.Setenv(envToken, "")
	f, srv := newFake(t)
	return f, parse(t, strings.Replace(yaml, "ENDPOINT", srv.URL, 1))
}

func userData(s *spec.Spec) map[string]string {
	out := map[string]string{}
	for _, n := range s.Nodes() {
		out[n.Hostname] = `{"ignition":{"version":"3.5.0"},"node":"` + n.Hostname + `"}`
	}
	return out
}

func TestApplyAndDestroyNodes(t *testing.T) {
	f, s := setup(t, strings.Replace(base, "vpc: vpc-1}", "vpc: vpc-1, vpcPrefix: prefix-1, sshKeyGroups: [keys-1]}", 1))
	ctx, logger := context.Background(), log.New(log.WithDiscardAll())
	p := provider{}

	changes, err := p.Changes(ctx, s)
	if err != nil || len(changes) != 3 || !strings.Contains(changes[0], "lab-cp-01 (instance type lab-x86, operating system os-1)") {
		t.Fatalf("unexpected changes %q (%v)", changes, err)
	}
	if err := p.ApplyNodes(ctx, s, s.Image, userData(s), logger); err != nil {
		t.Fatal(err)
	}
	if len(f.creates) != 3 {
		t.Fatalf("expected 3 instances, got %d", len(f.creates))
	}
	c := f.creates[0]
	if c.Name != "lab-cp-01" || c.TenantID != "tenant-1" || c.VPCID != "vpc-1" || c.OperatingSystemID != "os-1" ||
		c.InstanceTypeID != "lab-x86" || c.MachineID != "" || c.AutoNetwork || c.PhoneHomeEnabled ||
		len(c.Interfaces) != 1 || c.Interfaces[0].VPCPrefixID != "prefix-1" || !slices.Equal(c.SSHKeyGroupIDs, []string{"keys-1"}) ||
		c.Labels[labelCluster] != "lab" || c.Labels[labelNode] != "lab-cp-01" || !strings.Contains(c.UserData, `"node":"lab-cp-01"`) {
		t.Errorf("unexpected create request %+v", c)
	}
	if exists, err := p.NodesExist(ctx, s); err != nil || !exists {
		t.Errorf("NodesExist = %v, %v", exists, err)
	}

	// A second apply changes nothing: Ignition only runs once.
	if err := p.ApplyNodes(ctx, s, s.Image, userData(s), logger); err != nil || len(f.creates) != 3 {
		t.Errorf("a second apply must not create instances (%d, %v)", len(f.creates), err)
	}

	// Scale in: the second worker's instance goes.
	smaller := parse(t, strings.Replace(strings.Replace(base, "ENDPOINT", "http://x", 1), "count: 2", "count: 1", 1))
	smaller.Cloud.NICo = s.Cloud.NICo
	changes, err = p.Changes(ctx, smaller)
	if err != nil || len(changes) != 1 || !strings.Contains(changes[0], "delete instance inst-3 (lab-worker-02)") {
		t.Errorf("unexpected scale-in changes %q (%v)", changes, err)
	}
	if err := p.ApplyNodes(ctx, smaller, s.Image, userData(smaller), logger); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.deletes, []string{"inst-3"}) {
		t.Errorf("unexpected deletes %v", f.deletes)
	}

	if err := p.DestroyNodes(ctx, s, logger); err != nil {
		t.Fatal(err)
	}
	if len(f.instances) != 0 || len(f.deletes) != 3 {
		t.Errorf("destroy left %d instances (deleted %v)", len(f.instances), f.deletes)
	}
	if exists, _ := p.NodesExist(ctx, s); exists {
		t.Error("no instance must be left")
	}
}

func TestDescribeSite(t *testing.T) {
	_, s := setup(t, strings.Replace(base, "vpc: vpc-1}", "vpc: vpc-1, subnet: subnet-1}", 1))
	a, err := newAPI(s)
	if err != nil {
		t.Fatal(err)
	}
	// The fake knows the VPC's name, not the subnet's: the subnet is shown by its ID.
	got := describeSite(context.Background(), a, s)
	want := fmt.Sprintf("NICo %s, org org-1, VPC lab-vpc (vpc-1), subnet subnet-1", s.Cloud.NICo.Endpoint)
	if got != want {
		t.Fatalf("describeSite = %q, want %q", got, want)
	}
	s.Cloud.NICo.Subnet = ""
	if got := describeSite(context.Background(), a, s); !strings.HasSuffix(got, "VPC lab-vpc (vpc-1), the VPC's automatic network") {
		t.Fatalf("describeSite without a network = %q", got)
	}
}

func TestMachinesAndSelectors(t *testing.T) {
	f, s := setup(t, strings.Replace(base, "controlPlane: {count: 1, instanceType: lab-x86}",
		"controlPlane: {hosts: [{machine: m-1}]}", 1))
	s.Pools[0].HostSelector = &spec.HostSelector{MatchLabels: map[string]string{"rack": "r1"}}
	f.machines["m-1"] = &machine{ID: "m-1", Status: "Ready"}
	ctx, logger := context.Background(), log.New(log.WithDiscardAll())
	if err := (provider{}).ApplyNodes(ctx, s, s.Image, userData(s), logger); err != nil {
		t.Fatal(err)
	}
	if c := f.creates[0]; c.MachineID != "m-1" || c.InstanceTypeID != "" || !c.AutoNetwork {
		t.Errorf("unexpected targeted create %+v", c)
	}
	if c := f.creates[1]; c.InstanceTypeID != "lab-x86" || c.MachineLabelSelector["rack"] != "r1" {
		t.Errorf("unexpected selected create %+v", c)
	}
}

func TestRefusals(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		yaml    string
		prepare func(*fakeNICo)
		message string
	}{
		"machine in use": {
			strings.Replace(base, "controlPlane: {count: 1, instanceType: lab-x86}", "controlPlane: {hosts: [{machine: m-1}]}", 1),
			func(f *fakeNICo) {
				id := "other"
				f.machines["m-1"] = &machine{ID: "m-1", Status: "InUse", InstanceID: &id}
			},
			"machine m-1 is in use by instance other",
		},
		"no machine":   {strings.Replace(base, "controlPlane: {count: 1, instanceType: lab-x86}", "controlPlane: {hosts: [{machine: m-9}]}", 1), nil, "machine m-9 not found"},
		"too few":      {base, func(f *fakeNICo) { f.types["lab-x86"] = 2 }, "instance type lab-x86 has 2 usable machines left, 3 nodes need one"},
		"unknown type": {strings.Replace(base, "pools: [{name: worker, count: 2, instanceType: lab-x86}]", "pools: [{name: worker, count: 1, instanceType: gpu}]", 1), nil, "instance type gpu not found"},
		"unknown os":   {strings.Replace(base, "id: os-1", "id: os-9", 1), nil, "operating system os-9 (image.id) not found"},
		"unauthorized": {base, func(f *fakeNICo) { f.token = "secret" }, "401 an access token is required"},
	} {
		f, s := setup(t, tc.yaml)
		if tc.prepare != nil {
			tc.prepare(f)
		}
		err := (provider{}).CheckNodes(ctx, s)
		if err == nil || !strings.Contains(err.Error(), tc.message) {
			t.Errorf("%s: expected %q, got %v", name, tc.message, err)
		}
		if len(f.creates) != 0 {
			t.Errorf("%s: nothing must be created", name)
		}
	}
}

func TestProvisioningError(t *testing.T) {
	f, s := setup(t, base)
	f.failNode = "lab-worker-01"
	err := (provider{}).ApplyNodes(context.Background(), s, s.Image, userData(s), log.New(log.WithDiscardAll()))
	if err == nil || !strings.Contains(err.Error(), "of lab-worker-01 failed: PXE boot failed") {
		t.Errorf("expected the instance's error, got %v", err)
	}
	// An apply after the failure refuses to go on with the instance in error.
	err = (provider{}).ApplyNodes(context.Background(), s, s.Image, userData(s), log.New(log.WithDiscardAll()))
	if err == nil || !strings.Contains(err.Error(), "is in error: PXE boot failed") {
		t.Errorf("expected a refusal, got %v", err)
	}
}

func TestCredentials(t *testing.T) {
	f, s := setup(t, base)
	f.token = "secret"
	ctx := context.Background()

	// $NICO_TOKEN.
	t.Setenv(envToken, "secret")
	if err := (provider{}).CheckNodes(ctx, s); err != nil {
		t.Errorf("token from the environment: %v", err)
	}
	t.Setenv(envToken, "")

	// The credentials file.
	file := filepath.Join(t.TempDir(), "nico.yaml")
	s.Cloud.NICo.Credentials = file
	if err := (provider{}).CheckNodes(ctx, s); err == nil || !strings.Contains(err.Error(), "cloud.nico.credentials") {
		t.Errorf("a missing explicit file must fail, got %v", err)
	}
	if err := os.WriteFile(file, []byte("token: secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (provider{}).CheckNodes(ctx, s); err != nil {
		t.Errorf("token from the file: %v", err)
	}
	for content, message := range map[string]string{
		"token: a\nclientID: b\n": "not both",
		"clientID: b\n":           "need tokenURL, clientID and clientSecret",
		"pasword: x\n":            "field pasword not found",
		"username: u\n":           "a password grant needs username and password",
	} {
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadCredentials(s); err == nil || !strings.Contains(err.Error(), message) {
			t.Errorf("%q: expected %q, got %v", content, message, err)
		}
	}
}

func TestOAuthClientCredentials(t *testing.T) {
	f, s := setup(t, base)
	f.token = "issued"
	var grants int
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, secret, _ := r.BasicAuth()
		if r.FormValue("grant_type") != "client_credentials" || id != "elemental" || secret != "s3cret" {
			http.Error(w, "denied", http.StatusUnauthorized)
			return
		}
		grants++
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "issued", "expires_in": 300})
	}))
	t.Cleanup(issuer.Close)
	file := filepath.Join(t.TempDir(), "nico.yaml")
	if err := os.WriteFile(file, []byte("tokenURL: "+issuer.URL+"\nclientID: elemental\nclientSecret: s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.Cloud.NICo.Credentials = file
	if err := (provider{}).ApplyNodes(context.Background(), s, s.Image, userData(s), log.New(log.WithDiscardAll())); err != nil {
		t.Fatal(err)
	}
	if grants != 1 {
		t.Errorf("the token must be reused until it expires, got %d grants", grants)
	}
}

func TestOAuthPasswordGrant(t *testing.T) {
	f, s := setup(t, base)
	f.token = "issued"
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, secret, _ := r.BasicAuth()
		if r.FormValue("grant_type") != "password" || r.FormValue("username") != "admin@example.com" ||
			r.FormValue("password") != "adminpassword" || id != "nico-api" || secret != "nico-local-secret" {
			http.Error(w, "denied", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "issued", "expires_in": 300})
	}))
	t.Cleanup(issuer.Close)
	file := filepath.Join(t.TempDir(), "nico.yaml")
	if err := os.WriteFile(file, []byte("tokenURL: "+issuer.URL+"\nclientID: nico-api\nclientSecret: nico-local-secret\n"+
		"username: admin@example.com\npassword: adminpassword\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.Cloud.NICo.Credentials = file
	if err := (provider{}).CheckNodes(context.Background(), s); err != nil {
		t.Fatal(err)
	}
}

func TestClusterConfig(t *testing.T) {
	_, s := setup(t, base)
	var stored []byte
	var methods []string
	files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method+" "+r.URL.Path)
		switch r.Method {
		case http.MethodPut:
			stored, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusCreated)
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(files.Close)
	ctx, logger := context.Background(), log.New(log.WithDiscardAll())
	if err := (provider{}).UploadClusterConfig(ctx, s, []byte("{}"), logger); err == nil {
		t.Error("an upload without clusterConfigURL must fail")
	}
	s.Cloud.NICo.ClusterConfigURL = files.URL + "/clusters"
	if err := (provider{}).UploadClusterConfig(ctx, s, []byte(`{"ignition":{}}`), logger); err != nil {
		t.Fatal(err)
	}
	if string(stored) != `{"ignition":{}}` {
		t.Errorf("unexpected upload %q", stored)
	}
	if err := (provider{}).DestroyNodes(ctx, s, logger); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(methods, []string{"PUT /clusters/lab/cluster.ign", "DELETE /clusters/lab/cluster.ign"}) {
		t.Errorf("unexpected requests %v", methods)
	}
}
