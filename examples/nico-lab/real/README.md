# Phase 2: the NICo lab with real NICo

Phase 1 (`..`) fakes NICo with `fake-nico.py`. Phase 2 runs NICo itself, built from
[NVIDIA/infra-controller](https://github.com/NVIDIA/infra-controller), and lets it manage the same
lab servers: site explorer finds them through Redfish (sushy-tools), Scout discovers them over
PXE, and tenants get instances through the REST API. The `nico` provider and deploy.yaml stay
the same; only `cloud.nico` points at the real API.

```
 libvirt host                                           lab network 192.168.126.0/24 (stage B: no libvirt DHCP)
 ├─ BMCs ×N  192.168.126.101..:443  redfish-shim.py + sushy-tools, one per VM ──┐   .1   the host: DNS (*.forge -> .10),
 ├─ dhcp-relay.py on virbr-nico (giaddr .1) -> Kea on .10                       │        DHCP relay, installer files (:8090)
 └─ VMs                                                                         │   .10  nico-ctl
    ├─ nico-ctl  Ubuntu 24.04, 12 vCPU, 32 GiB, 300 GB ─────────────────────────┤   .20/.21  the cluster's VIPs
    │    kind "nico": NICo Tilt stack (--rest=true) + nico-pxe                  │   .50+ servers (NICo's DHCP, known MACs)
    │      published on .10: 67/udp Kea, 80/8080 nico-pxe, 443/1079 nico-api
    └─ nico-bm-0..N  UEFI, TPM 2.0, SMBIOS serials (the servers) ───────────────┘
```

## Stage A: build and start NICo (hours, unattended)

Shut the metal3 lab down first: 64 GB do not hold both.

```shell
cd ~/nico-lab/real
./20-nico-vm.sh       # nico-ctl: Ubuntu 24.04 cloud image, static .10, your SSH key
./21-nico-build.sh    # in tmux on nico-ctl: bootstrap, kind, Tilt stack, Core image, Scout
ssh -t <user>@192.168.126.10 tmux attach -t nico    # watch (windows: build, tilt)
```

`nico-ctl-build.sh` is re-runnable: finished steps are skipped. It stops after loading the Core
image (for nico-pxe) and the boot-artifact image (Scout) into kind. Tilt keeps running in the
`tilt` window; its UI is on nico-ctl's localhost:10350 (`ssh -L 10350:localhost:10350 ...`).

## Stage B: the lab servers in NICo

NICo manages libvirt VMs as zero-DPU bare-metal servers, following its own docs for hosts
without DPUs ("Flat VPCs and Zero-DPU Hosts", "Shared HostInband", "Testing Hardware Discovery
with Sushy"): Redfish BMCs, network boot into Scout for discovery, then the Elemental installer as
a templated-iPXE operating system and Ignition from nico-pxe's tenant user data.

```
# On the libvirt host (after stage A has built the Core image and the boot artifacts):
./22-nico-site.sh          # nico-ctl: the lab's site config, a fresh kind + Tilt stack, nico-pxe,
                           # NodePorts (~30 min; ssh <nico-ctl> tail -f nico-site.log)
./23-relay.sh              # the lab network relays DHCP to NICo; *.forge -> nico-ctl
./24-bm-hosts.sh           # 3 VMs (TPM, serials) and their sushy-tools BMCs on .101-.103
IMAGE_NAME=elemental-nico-real TENANT_CLOUDINIT_URL=http://192.168.126.10/api/v0/cloud-init/tenant/ \
  ../02-image.sh <release manifest>       # the installer: Ignition from the real nico-pxe
../03-pxe.sh               # keep running: serves the installer and the cluster configuration

# Where you deploy from (tunnel to 18388 and 18082 as above, ssh to nico-ctl):
./32-expected-machines.sh  # register the servers; waits until NICo has ingested them (Ready)
./33-tenant-flat.sh        # instance type, allocation, Flat VPC (+ lab-inband bound), the OS
./34-cluster-bm.sh ~/clusters/nico-bm
cd ~/clusters/nico-bm && elemental3-deploy plan && elemental3-deploy apply --watch
```

| Piece | How |
|---|---|
| Site config | `lab-site.py` edits Tilt's `values.yaml`: the lab's /24 as HostInband network `lab-inband` (addresses from .50; nico-ctl .10, the VIPs .20/.21 and the BMCs stay outside NICo's pool), `[site_explorer] dpu_policy = "ignore"`, the admin network moved to 10.64.0.0/18 (Tilt's default 192.168.64.0/18 contains the lab's /24, and NICo refuses overlaps), DHCP hook: DNS and NTP .1, provisioning server .10. machine-a-tron (and the SSH console, which waits for it) is not deployed |
| Fresh stack | once: NICo seeds networks at first start only, so a new kind cluster and Tilt stack, from Docker's cached images (no compiling) |
| nico-pxe | its chart, image `localhost:5000/nico`, the Scout boot artifacts from `boot-artifacts-x86_64`, boot scripts pointing at `carbide-pxe.forge` and `carbide-api.forge` (in nico-api's certificate) |
| Published | NodePorts with `externalTrafficPolicy: Local`: nico-pxe tells servers apart by source address. kind publishes DHCP 67/udp, PXE 80 and 8080, the API 443 and 1079 on nico-ctl |
| DHCP and names | the lab network keeps dnsmasq for DNS only (`*.forge` -> nico-ctl); `dhcp-relay.py` on its bridge (unit `nico-lab-dhcp-relay`) relays DHCP to Kea on nico-ctl as a switch would (Kea answers relayed requests only, and gives UEFI clients NICo's iPXE over HTTP). `23-relay.sh --revert` brings phase 1's DHCP back |
| BMCs | per VM: sushy-tools on localhost (unit `sushy-nico-bm-<i>`: Redfish over libvirt, NICo's ServiceRoot `Links` patch, the VM's own chassis serial, no `FirmwareInventory` link) behind `redfish-shim.py` on the BMC address, port 443 (unit `redfish-shim-nico-bm-<i>`), which adds what NICo reads and sushy-tools lacks: the BMC's ethernet interface, with the expected machine's BMC MAC. No authentication: NICo's site config allows basic auth for BMCs without a SessionService |
| Servers | UEFI, network boot first, TPM 2.0 (swtpm: NICo requires a TPM for the machine's identity), SMBIOS serials |
| Expected machines | REST: BMC identity, fixed BMC address, serial, credentials kept, `dpuPolicy: Ignore`, lockdown off, the NIC as primary `HostInband` interface (NICo's DHCP answers only known MACs for hosts without DPUs) |
| Tenant | instance type and allocation; a `FLAT` VPC; `lab-inband` bound to it with `nico-admin-cli network-segment attach-vpc` (operator only: not in REST); the installer as a templated iPXE OS (`kernel-initrd`, artifacts `RemoteOnly` from the lab host) |
| Deploy | no subnet: the provider uses `autoNetwork` on the Flat VPC. Instances become Ready without waiting for a DPU |

`22-nico-site.sh` starts NICo afresh: step 1's objects (machine-a-tron hosts, `state/mat.env`)
are gone, the site gets a new ID, and the Keycloak credentials and tunnels stay as they are.

What to watch, in order: `24-bm-hosts.sh` shows each BMC answering with ServiceRoot `Links`;
`32-expected-machines.sh` shows machines appearing and becoming Ready (on nico-ctl:
`kubectl logs -n nico-system deploy/nico-api | grep span_name=explore_site` for the Redfish side,
a VM's console with `virsh console nico-bm-0` for Scout); then the instances in `apply`.
NICo's sushy guide predates its current Redfish client: what that client needs and sushy-tools
lacks (a SessionService, a served FirmwareInventory, the manager's ethernet interfaces) is
covered by the site config, the templates and the shim above.

### A tenant's view: from a VPC to a cluster

`nico.sh` is NICo's REST API at the command line (`nico.sh --help`). With the site onboarded
(machines in an instance type, allocated to the tenant: 32 and 33 above), a tenant needs little
more than a VPC and an operating system, then `init` with what NICo returns (bash or zsh):

```
./nico.sh machines                      # every machine of the site
./nico.sh types                         # the instance types the tenant may use, and free machines
./nico.sh vpc-create demo               # a Flat VPC; the lab network is bound to it
./nico.sh os-create demo-os             # the Elemental installer, from the lab host
eval "$(VPC_NAME=demo OS_NAME=demo-os ./nico.sh info)"     # NICO_ENDPOINT, NICO_ORG, NICO_VPC, OS_ID
read CP W1 W2 <<<"$(./nico.sh pick 3 | xargs)"              # three free machines

elemental3-deploy init --provider nico \
  --release oci://registry.suse.com/elemental/rke2/rke2-manifest:1.37 --enable cert-manager \
  --nico-endpoint "$NICO_ENDPOINT" --nico-org "$NICO_ORG" --nico-vpc "$NICO_VPC" \
  --nico-cluster-config-url http://192.168.126.1:8090/public/blobs/clusters \
  --image-id "$OS_ID" --api-vip 192.168.126.20 --ingress-vip 192.168.126.21 \
  --control-plane-hosts "$CP" --pool "worker=$W1,$W2" \
  ~/clusters/nico-demo
cd ~/clusters/nico-demo && elemental3-deploy plan && elemental3-deploy apply --watch
./nico.sh instances demo                # meanwhile: the instances, their machines and addresses
```

`--control-plane-hosts` and `--pool worker=<id>,<id>` place the nodes on those machines
(targeted instance creation, which the provider allows per tenant: 33-tenant-flat.sh does, or
`nico.sh allow-targeted`; `nico.sh tenant` shows it); `--control-plane-type <instance type>` and
`--pool worker=2:<type>` let NICo choose instead. The cluster configuration does not fit NICo's 32 KiB of user data, hence
`--nico-cluster-config-url` (the lab host's 03-pxe.sh accepts it). For SSH to the nodes, add
`--butane` with a root key, as 08-cluster.sh writes. `35-cluster-demo.sh <dir>` does the same in
one step.

The lab network serves one VPC at a time: `vpc-create` moves it from a VPC without instances, so
destroy the previous cluster first (`elemental3-deploy destroy` in its directory), which also
frees its machines. For a site with only the demo's VPC and operating system, remove the earlier
ones once the lab network has moved: `nico.sh vpc-delete elemental-bm`, `nico.sh os-delete
elemental-bm` (33-tenant-flat.sh makes them again when run). Machines, the instance type and its
allocation stay: they are the site's inventory and the provider's onboarding. The scripts use the `elemental3-deploy` on your PATH, else the one built in
this repository (`make build`); set `ELEMENTAL_DEPLOY` for another.

## Credentials for the real REST API

Tilt's Keycloak dev realm gives its `nico-api` service account no org roles, so the provider
signs in as the dev user `admin@example.com`, which is TENANT_ADMIN in `test-org` (instance
create/delete need that role; reading instance types, machines and OSes is open to tenants).
`~/.config/elemental-deploy/nico.yaml` (mode 0600), with tunnels to nico-ctl's 18082 (Keycloak)
and 18388 (REST API) on localhost, as the token issuer is `localhost:18082`:

```yaml
tokenURL: http://localhost:18082/realms/nico-dev/protocol/openid-connect/token
clientID: nico-api
clientSecret: <the nico-api client's secret>
username: admin@example.com
password: <that user's password>
```

The client secret and the user's password are in NICo's dev realm,
`rest-api/deploy/kustomize/base/keycloak/realm-configmap.yaml` in the infra-controller checkout.
They are NICo's public development defaults: never use them outside a lab.

## Step 1: elemental-deploy on real NICo, machine-a-tron hosts

Once Tilt is green and the REST API lists Ready machines (`machine?pageSize=100`), from the
machine you deploy from, with the credentials file above and nico-ctl's ports 18388 and 18082
forwarded to localhost (`ssh -f -N -L 18388:localhost:18388 -L 18082:localhost:18082 <nico-ctl>`):

```
./30-tenant-mat.sh                         # instance type, allocations, IP block, VPC, subnet, OS
./31-cluster-mat.sh ~/clusters/nico-mat
cd ~/clusters/nico-mat && elemental3-deploy plan && elemental3-deploy apply --watch
```

machine-a-tron's GB200 hosts have DPUs, so the VPC is ETHERNET_VIRTUALIZER with a subnet
(`autoNetwork` needs a Flat VPC with in-band segments: stage B). They do not boot the installer:
this checks the REST contract, allocation, the instance states up to Ready, and destroy. Stop apply
once the instances are Ready, then `elemental3-deploy destroy`. The cluster configuration is still
uploaded to `CLUSTER_CONFIG_URL` (the fake nico-pxe on the lab host, 03-pxe.sh), unless you set it
to another directory that accepts PUT.

## Follow-up: SUSE-native control host

Stage A uses Ubuntu 24.04 because NICo's `setup-build-host.sh` and the Scout boot-artifact build
(mkosi) assume it. Once stage B validates elemental-deploy against real NICo, rebuild nico-ctl on
openSUSE Tumbleweed: a zypper port of the build-host setup, Scout built through mkosi's
ToolsTree, and later the NICo control plane on RKE2/SL Micro instead of kind.
