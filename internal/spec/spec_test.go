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

package spec

import (
	"reflect"
	"strings"
	"testing"
)

const valid = `
cluster: {name: demo}
cloud: {provider: aws, region: eu-west-1}
controlPlane: {count: 3, instanceType: m7i.xlarge}
pools:
  - {name: gpu, count: 2, instanceType: g6.xlarge, diskSizeGB: 200}
`

func TestParseDefaultsAndNodes(t *testing.T) {
	s, err := Parse([]byte(valid))
	if err != nil {
		t.Fatal(err)
	}
	if s.Network.VPCCIDR != defaultVPCCIDR || s.ControlPlane.DiskSizeGB != defaultDiskSizeGB {
		t.Errorf("defaults not applied: %+v", s)
	}
	if s.ZoneCount() != 3 {
		t.Errorf("ZoneCount = %d", s.ZoneCount())
	}

	nodes := s.Nodes()
	want := []Node{
		{Hostname: "demo-cp-01", Pool: "cp", Type: NodeTypeServer, Init: true, InstanceType: "m7i.xlarge", DiskSizeGB: 100, Zone: 0},
		{Hostname: "demo-cp-02", Pool: "cp", Type: NodeTypeServer, InstanceType: "m7i.xlarge", DiskSizeGB: 100, Zone: 1},
		{Hostname: "demo-cp-03", Pool: "cp", Type: NodeTypeServer, InstanceType: "m7i.xlarge", DiskSizeGB: 100, Zone: 2},
		{Hostname: "demo-gpu-01", Pool: "gpu", Type: NodeTypeAgent, InstanceType: "g6.xlarge", DiskSizeGB: 200, Zone: 0},
		{Hostname: "demo-gpu-02", Pool: "gpu", Type: NodeTypeAgent, InstanceType: "g6.xlarge", DiskSizeGB: 200, Zone: 1},
	}
	if len(nodes) != len(want) {
		t.Fatalf("got %d nodes, want %d", len(nodes), len(want))
	}
	for i := range want {
		if !reflect.DeepEqual(nodes[i], want[i]) {
			t.Errorf("node %d = %+v, want %+v", i, nodes[i], want[i])
		}
	}
}

func TestSingleNodeUsesOneZone(t *testing.T) {
	s, err := Parse([]byte(strings.Replace(valid, "count: 3", "count: 1", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if s.ZoneCount() != 1 {
		t.Errorf("ZoneCount = %d", s.ZoneCount())
	}
}

func TestParseErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		yaml, message string
	}{
		"unknown field":      {valid + "typo: 1\n", "field typo not found"},
		"bad cluster name":   {strings.Replace(valid, "name: demo", "name: Demo_1", 1), "cluster.name"},
		"even control plane": {strings.Replace(valid, "count: 3", "count: 2", 1), "must be odd"},
		"reserved pool":      {strings.Replace(valid, "name: gpu", "name: cp", 1), "used more than once"},
		"bad cidr":           {valid + "network: {apiCIDRs: [nope]}\n", "invalid CIDR"},
		"ipv6 vpc":           {valid + "network: {vpcCIDR: 2001:db8::/32}\n", "IPv4 CIDR"},
		"image id and name":  {valid + "image: {id: ami-1, owner: '1', name: x}\n", "either id"},
		"image name only":    {valid + "image: {name: x}\n", "set together"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Errorf("expected error containing %q, got %v", tc.message, err)
			}
		})
	}
}

func TestHostnames(t *testing.T) {
	base := "cluster: {name: demo}\ncloud: {provider: aws, region: eu-west-1}\ncontrolPlane: {count: 1, instanceType: m7i.xlarge}\n"
	for _, v := range []string{"", "network: {hostnames: sslip}\n", "network: {hostnames: loadBalancer}\n"} {
		if _, err := Parse([]byte(base + v)); err != nil {
			t.Errorf("%q: %v", v, err)
		}
	}
	if _, err := Parse([]byte(base + "network: {hostnames: route53}\n")); err == nil {
		t.Error("expected an error for an unknown scheme")
	}
}

func TestHosts(t *testing.T) {
	s, err := Parse([]byte(`cluster: {name: lab}
cloud: {provider: metal3}
controlPlane:
  hosts: [{bmh: host-0}]
  rootDeviceHints: {deviceName: /dev/vda}
pools:
  - name: worker
    hosts: [{bmh: host-1}, {bmh: host-2, rootDeviceHints: {deviceName: /dev/sdb}}]
`))
	if err != nil {
		t.Fatal(err)
	}
	nodes := s.Nodes()
	if len(nodes) != 3 || nodes[0].Host.BMH != "host-0" || !nodes[0].Init || nodes[2].Host.BMH != "host-2" || nodes[2].Hostname != "lab-worker-02" {
		t.Fatalf("unexpected nodes %+v", nodes)
	}
	if nodes[0].RootDeviceHints["deviceName"] != "/dev/vda" || nodes[2].RootDeviceHints["deviceName"] != "/dev/sdb" || nodes[1].RootDeviceHints != nil {
		t.Errorf("root device hints: pool default, host override: %+v", nodes)
	}
	if !s.UsesHosts() {
		t.Error("expected hosts")
	}
	if _, err := Parse([]byte("cluster: {name: lab}\ncloud: {provider: metal3}\ncontrolPlane: {hosts: [{bmh: a}, {bmh: b}]}\n")); err == nil {
		t.Error("two control-plane hosts: expected the odd count error")
	}
	if _, err := Parse([]byte("cluster: {name: lab}\ncloud: {provider: metal3}\ncontrolPlane: {hosts: [{bmh: a}, {bmh: a}, {bmh: b}]}\n")); err == nil {
		t.Error("expected an error for a host listed twice")
	}
}

func TestHostForms(t *testing.T) {
	base := "cluster: {name: lab}\ncloud: {provider: metal3}\n"
	s, err := Parse([]byte(base + `controlPlane:
  hosts: [{bmc: "redfish-virtualmedia://10.0.0.1/redfish/v1/Systems/1", bootMACAddress: "aa:bb:cc:dd:ee:01"}]
pools:
  - name: worker
    count: 2
    hostSelector: {matchLabels: {cluster-role: worker}}
`))
	if err != nil {
		t.Fatal(err)
	}
	nodes := s.Nodes()
	if len(nodes) != 3 || nodes[0].Host.BMC == "" || nodes[1].HostSelector["cluster-role"] != "worker" || nodes[1].Host != nil {
		t.Errorf("unexpected nodes %+v", nodes)
	}
	for name, yaml := range map[string]string{
		"bmc without mac":   `controlPlane: {hosts: [{bmc: "redfish://h/1"}]}`,
		"neither":           `controlPlane: {hosts: [{rootDeviceHints: {deviceName: /dev/sda}}]}`,
		"selector and list": `controlPlane: {hosts: [{bmh: a}], hostSelector: {matchLabels: {r: c}}}`,
		"empty selector":    `controlPlane: {count: 1, hostSelector: {matchLabels: {}}}`,
		"selector no count": "controlPlane: {hosts: [{bmh: a}]}\npools: [{name: w, hostSelector: {matchLabels: {r: w}}}]",
	} {
		if _, err := Parse([]byte(base + yaml + "\n")); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}
