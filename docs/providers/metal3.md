# metal3 provider (bare metal through Metal3)

Deploys a cluster on bare-metal servers through Metal3, as SUSE Edge does. It expects a
**management cluster running Metal3** (the SUSE Edge `metal3` chart). The servers are
**BareMetalHosts**, which a pool takes in any of three ways:

| In deploy.yaml | For | deploy |
|---|---|---|
| `hosts: [{bmh: server-1}]` | hosts an admin enrolled, by name | checks they are free, provisions them |
| `count: 2` + `hostSelector: {matchLabels: {cluster-role: worker}}` | hosts an admin enrolled, by label | picks free matching hosts (by name), provisions them |
| `hosts: [{bmc: <address>, bootMACAddress: <mac>}]` | servers not enrolled yet | **enrols** them (BMC credentials Secret, BareMetalHost), waits while Metal3 registers and inspects them, provisions them |

Provisioning a host:

- each node's Ignition config goes into a Secret (`<node>-userdata`) next to its BareMetalHost;
- the BareMetalHost gets the image, that Secret as user data, power on, root device hints, the
  label `elemental-deploy.suse.com/cluster=<cluster>`, the annotation
  `elemental-deploy.suse.com/node=<node>` and a consumer reference (so that nothing else claims
  it);
- Ironic writes the image to disk and a config drive with the user data; Ignition reads it at
  first boot (`ignition.platform.id=openstack`);
- `apply` waits until every host is `provisioned`, then (`--watch`) for the cluster.

A free host is unclaimed and `available`, or on its way there (`registering`, `inspecting`,
`preparing`, `deprovisioning`): `apply` waits for it. Hosts in error, or in any other state, are
refused.

A server to enrol that is enrolled already, under another name (a BareMetalHost with the same
boot MAC or BMC address), is used as it is, as with `bmh:`: it is not enrolled twice (Ironic
would refuse it), it must be `available`, and `destroy` releases it rather than removing it.

`plan` checks every host (exists, `available` or already this cluster's, enough matching hosts
for a selector, BMC credentials for the servers to enrol) and changes nothing; `apply` checks the
same before touching anything. Nodes keep their hosts: picks are found again by the node
annotation, and a listed host cannot change nodes.

**Scaling:** add hosts at the end of a pool's list, raise a selector pool's `count`, or add a
pool: `apply` provisions only the new nodes, which join with the cluster's token. Remove hosts
(or lower a `count`) and `apply` deprovisions the hosts of the nodes no longer in deploy.yaml, as
`destroy` does (their Kubernetes nodes are not drained or deleted: do that first). `plan` lists
what it would enrol, provision and deprovision. Hostnames follow the list order, so inserting a
host in the middle would move nodes between hosts: that is refused.

`destroy` deprovisions the cluster's hosts (Ironic cleans their disks) and waits until they are
`available` again. Hosts that were enrolled already are released (label, annotation, consumer
reference removed; their own labels kept) and stay enrolled; hosts deploy enrolled are removed,
with their BMC credentials. Later `apply`s leave provisioned hosts alone: Ignition only runs at
first boot, and upgrades are Elemental's job.

## Prerequisites

1. **A Metal3 management cluster** and a kubeconfig for it with a client certificate or a token
   (exec credential plugins are not supported). The machine running elemental3-deploy must reach
   its API, and the nodes' API address for `watch` and `kubeconfig`.
2. **The servers**, on one L2 network (Elemental's MetalLB holds the Kubernetes API and ingress
   addresses there): enrolled BareMetalHosts that are `available` (`kubectl get bmh`), or the
   BMC addresses, boot MACs and BMC credentials of servers to enrol.
3. **Two free addresses** on that network, outside its DHCP range: `network.apiVIP` and
   `network.ingressVIP`.
4. **A generic image for bare metal**, on an HTTP server Ironic reaches:

   ```shell
   elemental3-deploy image build --provider metal3 --release <manifest> -o ~/images
   sha256sum ~/images/elemental-generic-*-metal3-x86_64.qcow2
   ```

   `image.id` is its URL, `image.checksum` its SHA-256 (or the URL of a checksum file). Build mode
   (an image per cluster) is not supported yet.

## deploy.yaml

```yaml
cloud:
  provider: metal3
  metal3:
    kubeconfig: ~/metal3.kubeconfig
    namespace: default            # of the BareMetalHosts
network:
  apiVIP: 192.168.125.20
  ingressVIP: 192.168.125.21
controlPlane:
  hosts: [{bmh: server-1}]        # 1, 3 or 5
  rootDeviceHints: {deviceName: /dev/nvme0n1}   # optional; per host too
pools:
  - name: worker
    hosts: [{bmh: server-2}, {bmh: server-3}]
image:
  mode: prebuilt
  id: http://images.example.com/elemental-generic-rke2-1.37.2-metal3-x86_64.qcow2
  checksum: <sha256>
```

`init --provider metal3` writes it from `--metal3-kubeconfig`, `--metal3-namespace`,
`--control-plane-hosts <host>,<host>` or `--control-planes <n> --control-plane-selector
<label>=<value>`, `--pool <name>=<host>,<host>` or `--pool <name>=<count>:<label>=<value>`,
`--api-vip`, `--ingress-vip`, `--image-id` and `--image-checksum`. Servers to enrol are added by
editing `hosts:` (see the comments it writes). `plan` checks that every host exists and is `available`
(or already this cluster's) without changing anything.

Node hostnames are `<cluster>-cp-01`, `<cluster>-<pool>-01`... in the order of the hosts.

## BMC credentials

Servers to enrol need their BMC's username and password. They never go in `deploy.yaml`, but in
a file outside the configuration directory, `cloud.metal3.bmcCredentials` (default
`~/.config/elemental-deploy/bmc.yaml`, mode 0600):

```yaml
username: admin           # for every BMC
password: secret
bmcs:                     # optional, per BMC address (its host, or the whole address)
  10.0.0.101: {username: root, password: other}
```

Without the file (e.g. in CI), `ELEMENTAL_DEPLOY_BMC_USERNAME` and
`ELEMENTAL_DEPLOY_BMC_PASSWORD` are used. Each enrolled host gets a `<host>-bmc` Secret, removed
with it. BMC certificates are not verified (BMCs mostly have self-signed ones) unless a host sets
`verifyBMCCertificate: true`.

## Notes

- The config drive stays on each node's disk (a 64 MiB `config-2` partition) with its user data,
  secrets included, as cloud user data stays readable from the metadata service.
- Static addressing (Metal3 `networkData`, Elemental's network directory) is not supported yet:
  the nodes need DHCP on their network.
- For a lab without real servers: a one-node management cluster with the SUSE Edge `metal3` chart
  (e.g. deployed with the libvirt provider), sushy-tools as Redfish BMCs for libvirt VMs, and an
  HTTP server for the images; that is how this provider was developed and tested.
