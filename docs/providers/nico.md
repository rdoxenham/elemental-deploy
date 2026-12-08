# nico provider (bare metal through NVIDIA Infra Controller)

Deploys a cluster on bare-metal servers managed by **NVIDIA Infra Controller (NICo)**, as a
tenant of its REST API. NICo has discovered the servers (BMC, Scout) as **machines**;
elemental3-deploy provisions one **instance** per node, as the metal3 provider provisions
BareMetalHosts. A pool takes its machines in any of three ways:

| In deploy.yaml | For | deploy |
|---|---|---|
| `count: 2` + `instanceType: <id>` | any free machine of an instance type | NICo allocates them |
| `count: 2` + `instanceType: <id>` + `hostSelector: {matchLabels: {rack: r01}}` | free machines of an instance type with those machine labels | NICo allocates matching ones (`machineLabelSelector`) |
| `hosts: [{machine: <machine ID>}]` | specific machines | targeted instance creation (`machineId`; the tenant needs that capability) |

Provisioning a node creates an instance with:

- the operating system `image.id`: a NICo **templated iPXE operating system** (`kernel-initrd`
  template) that boots the Elemental installer (below);
- the node's Ignition config as **user data** (NICo serves it to the machine; at most 32 KiB, see
  below), and phone-home off (Ignition is not cloud-init);
- the VPC `cloud.nico.vpc`, on `vpcPrefix` or `subnet`, or the VPC's automatic network (Flat VPCs);
- the labels `elemental-deploy.suse.com/cluster=<cluster>` and `elemental-deploy.suse.com/node=<node>`,
  by which later runs find the cluster's instances.

`apply` waits until every instance is `Ready`, then (`--watch`) for the cluster. An instance in
`Error` fails the apply with NICo's message; delete the instance (or the node from deploy.yaml)
to provision it again. `plan` checks the tenant, the operating system, listed machines (exist,
`Ready`, free) and the instance types (enough usable machines, from their allocation stats), and
changes nothing; `apply` checks the same before touching anything.

**Scaling** is as on metal3: raise a pool's `count` or add a pool, and `apply` creates only the
new nodes' instances; lower it and `apply` deletes the instances of the nodes no longer in
deploy.yaml (their Kubernetes nodes are not drained or deleted: do that first). **destroy**
deletes every instance of the cluster (NICo cleans the machines) and the uploaded cluster
configuration.

## How Elemental gets on the machines

NICo boots instances with iPXE, once (unless `alwaysBootWithCustomIpxe`): later boots exit to the
disk. Its image-based operating systems expect Ubuntu-style cloud images (its imager runs
`update-grub`, grows an ext4 root, writes a cloud-init seed), so Elemental installs itself:

1. `elemental3-deploy image build --provider nico` builds an installer ISO and, with
   `--netboot-url`, its netboot kernel and initrd ([image-build.md](../image-build.md)). The
   installed system has `ignition.platform.id=metal` and, with `--config-url`,
   `ignition.config.url=<url>` on its kernel command line.
2. Register an operating system in NICo with the `kernel-initrd` template: the netboot kernel and
   initrd as its artifacts, `netboot.cmdline` of the image's metadata as `kernel_params` (it
   fetches the ISO from the netboot URL). Its ID is deploy.yaml's `image.id`.
3. An instance boots the installer, which installs to the image's install device and reboots;
   iPXE exits to the disk, and Ignition fetches the node's configuration from the config URL.

For the config URL, nico-pxe's NoCloud data source works on every site:
`http://<nico-pxe>/api/v0/cloud-init/tenant/user-data` (the `${tenant-cloudinit-url}` of iPXE
scripts) serves the user data of the instance at the caller's address, unchanged. Hosts behind a
DPU also have it at `http://169.254.169.254:7777/latest/user-data`.

## The user data limit

NICo takes at most **32 KiB** of user data. A node's configuration with charts is usually larger:
set `cloud.nico.clusterConfigURL` to an http(s) directory that accepts `PUT` (e.g. nginx with
`dav_methods PUT DELETE`) and that the nodes can reach. `apply` then uploads the shared
configuration to `<clusterConfigURL>/<cluster>/cluster.ign`, and each node's user data keeps
only its own files and a reference to it, verified by its SHA-512 (as on AWS with S3).

## Addresses

As on metal3: `network.apiVIP` and `network.ingressVIP` are addresses of the nodes' network,
outside its DHCP range, held by Elemental's MetalLB in L2 mode. That needs the nodes on one L2
network: Flat VPCs, or NICo's lab. On DPU-backed (FNN) VPCs every host has its own routed /31
link to its DPU: VIPs must be announced over BGP to the DPU instead (MetalLB in BGP mode or
kube-vip, peering with the default gateway, the ASN from the metadata service's `meta-data/asn`,
and the VIPs in the VPC routing profile's `allowed_anycast_prefixes`). Not supported yet.

## deploy.yaml

```yaml
cloud:
  provider: nico
  nico:
    endpoint: https://nico.example.com     # the REST API
    org: my-org
    vpc: 7c1e…                              # the instances' VPC
    # vpcPrefix: <id> | subnet: <id>        # default: the VPC's automatic network
    # arch: arm64                           # e.g. GB200 trays (Grace); default amd64
    # sshKeyGroups: [<id>]                  # serial console access
    clusterConfigURL: http://images.example.com/clusters
    # credentials: ~/.config/elemental-deploy/nico.yaml
    # caFile: ~/nico-ca.pem | insecureSkipTLSVerify: true
network: {apiVIP: 10.0.0.20, ingressVIP: 10.0.0.21}
controlPlane: {count: 3, instanceType: gb200-compute}
pools: [{name: worker, count: 16, instanceType: gb200-compute}]
image: {mode: prebuilt, id: <operating system ID>}
```

`elemental3-deploy init --provider nico --nico-endpoint … --nico-org … --nico-vpc … --api-vip …
--ingress-vip … --image-id … --control-plane-type <instance type> [--pool worker=16:<instance type>]`
writes it. To place nodes on chosen machines instead, `--control-plane-hosts <machine ID>,…` and
`--pool worker=<machine ID>,<machine ID>` list them (`hosts: [{machine: <ID>}]`, targeted instance
creation). `--nico-cluster-config-url <URL>` sets `clusterConfigURL`.

**Credentials**, outside the configuration directory: `$NICO_TOKEN` (a bearer token), else the
file `cloud.nico.credentials` (default `~/.config/elemental-deploy/nico.yaml`; missing: no
authentication) with `token: …`, or OAuth client credentials:

```yaml
tokenURL: https://keycloak.example.com/realms/nico/protocol/openid-connect/token
clientID: elemental-deploy
clientSecret: …
# scope: …
```

## Not yet

- `image.mode: build` (an installer per cluster); `image upload` (registering the operating
  system).
- BGP for the VIPs on DPU-backed VPCs (above).
- The EFI boot order on hardware: NICo needs the network first and the installed system after it.
  Elemental's installer creates no EFI entry; firmware boots the disk through its fallback path.
  Check it on the first servers.
- InfiniBand, NVLink partitions and DPU extension services of instances.

The NICo lab in [examples/nico-lab](../../examples/nico-lab) tests all of this on libvirt VMs.
