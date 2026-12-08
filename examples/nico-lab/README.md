# NICo lab on a libvirt host

A stand-in for an NVIDIA Infra Controller (NICo) site on libvirt VMs, for the `nico` provider:
`fake-nico.py` serves what NICo's PXE service (nico-pxe) and REST API do for a tenant, with the
VMs as its machines. `elemental3-deploy apply` provisions a multi-node cluster on it exactly as it
would on NICo: one instance per node, of an operating system that installs Elemental, with the
node's Ignition config as user data.

```
 your machine                         libvirt host                    lab network 192.168.126.0/24 (NAT)
 elemental3-deploy ── sshuttle ──┐    ├─ dnsmasq   DHCP, TFTP ipxe.efi ───┐  .1    the host
   (REST API, kubectl)           └──> ├─ fake-nico.py :8090               │  .20   API VIP, .21 ingress VIP
                                      │    /v2/org/lab/nico/...  REST API │  .50+  servers (fixed DHCP addresses)
                                      │    /api/v0/pxe/boot.ipxe          │  .200+ other DHCP
                                      │    /api/v0/cloud-init/tenant/     │
                                      │    /public/blobs/   ISO, kernel, initrd, clusters/
                                      └─ VMs nico-host-0..2 = machines ───┘
                                           machine-nico-host-N, instance type lab-x86
```

## What it reproduces of NICo

| NICo | Lab |
|---|---|
| Machines discovered by site explorer and Scout, with an instance type | the VMs, `state/machines.json` (`04-hosts.sh`) |
| REST API: tenant, instance types (allocation stats), machines, operating systems, instances | `fake-nico.py`, one org (`lab`), tenant and VPC (`vpc-lab`) |
| `POST /instance`: allocate a machine (by instance type and labels, or `machineId`), keep the user data (≤ 32 KiB), power-cycle the machine | the same, power cycle with `virsh` |
| Instance `Pending` → `Provisioning` → `Ready` | `Provisioning` once the custom iPXE is served, `Ready` once the installed system's Ignition fetched the user data |
| `DELETE /instance`: the machine is cleaned and freed | the VM powered off, its disk recreated |
| DHCP (Kea, relayed) hands iPXE the nico-pxe boot script | libvirt's dnsmasq: `ipxe.efi` over TFTP, then iPXE to `boot.ipxe`; leases by MAC only |
| nico-pxe identifies the host by the connection's source address | the same; servers have DHCP reservations |
| Templated iPXE OS (`kernel-initrd`: kernel, initrd, `kernel_params`), custom iPXE **once**, then exit to disk | `state/os.json` (`02-image.sh`), the same |
| `${tenant-cloudinit-url}user-data` serves the instance's user data as is | the same path |

Elemental's side: an installer ISO with netboot artifacts (`image build --provider nico`). iPXE
boots its kernel and initrd with `root=live:<ISO URL>`; the live system's `elemental-autoinstall`
installs to `/dev/vda` and reboots. The installed system's kernel command line carries
`ignition.platform.id=metal ignition.config.url=<tenant URL>user-data`.

## Setting up (on the libvirt host)

Needs podman, `virt-install`, `python3`, iPXE's EFI binary (`ipxe-bootimgs` or `ipxe`), and
three VMs' worth of room next to anything else (4 vCPUs, 8 GiB each: `HOST_VCPUS`,
`HOST_MEMORY_MIB`, `HOSTS` in `lab.env`).

```shell
cd ~/nico-lab
./01-network.sh          # libvirt network nico-lab
./02-image.sh <release manifest>   # installer ISO + netboot, state/os.json (~15 min); or copy a built one, below
./03-pxe.sh              # fake NICo on 192.168.126.1:8090
./04-hosts.sh            # nico-host-0..2 (powered off) = machines machine-nico-host-0..2
```

An image built elsewhere (`image build --provider nico ... --netboot-url
http://192.168.126.1:8090/public/blobs/elemental-nico-lab.iso --config-url
http://192.168.126.1:8090/api/v0/cloud-init/tenant/user-data --install-device /dev/vda
--kernel-arg rd.neednet=1 --kernel-arg ip=dhcp --name elemental-nico-lab`) goes into `images/`,
with `state/os.json` made from its metadata:

```shell
python3 - images/elemental-nico-lab.json state/os.json <<'EOF'
import json, sys
nb = json.load(open(sys.argv[1]))["netboot"]
json.dump({"id": "os-elemental-lab", "kernel": nb["kernel"], "initrd": nb["initrd"],
           "kernel_params": nb["cmdline"]}, open(sys.argv[2], "w"), indent=2)
EOF
```

## Deploying a cluster (from your machine)

Like the metal3 lab: the lab network through sshuttle, Terraform installed, elemental3-deploy
built (`make build`) with this repository's release manifest.

```shell
sshuttle -r <user>@<kvm-host> 192.168.126.0/24 &      # with the metal3 lab's network too, if you use both
export ELEMENTAL_DEPLOY=~/work/elemental-deploy/build/elemental3-deploy
cd ~/work/elemental-deploy/examples/nico-lab
./08-cluster.sh ~/clusters/nico                       # 1 control plane, 2 workers (CONTROL_PLANES, WORKERS)
cd ~/clusters/nico && $ELEMENTAL_DEPLOY plan && $ELEMENTAL_DEPLOY apply --watch
```

`plan` lists the three instances to create (instance type `lab-x86`, operating system
`os-elemental-lab`). `apply` uploads the cluster configuration to
`http://192.168.126.1:8090/public/blobs/clusters/nico/cluster.ign` (a node's configuration with
charts exceeds NICo's 32 KiB of user data), creates the instances, waits until they are `Ready`,
then watches the cluster come up. On the libvirt host, follow the servers:

```shell
tail -f ~/nico-lab/state/events.log                  # per server: custom iPXE, kernel, initrd, ISO, exit, user-data
curl -s http://192.168.126.1:8090/v2/org/lab/nico/instance | python3 -m json.tool
virsh -c qemu:///system console nico-host-0
```

Scale with `count` in `deploy.yaml` and `apply` again; `destroy --yes` deletes the instances
(disks wiped) and the uploaded configuration. Set `NICO_TOKEN` before `03-pxe.sh` to make the
fake REST API require it, and export the same before `plan`/`apply`, to test authentication.

## One server by hand

```shell
./05-instance.sh nico-host-0     # an instance through the REST API, with a small Ignition config (SSH key, sshd)
./06-check.sh nico-host-0        # waits for SSH; checks boot sequence, Ignition, EFI boot order
./07-reset.sh nico-host-0        # deletes its instance (disk wiped); --all for every server
./99-teardown.sh                 # servers, network, fake NICo, state (images stay)
```

`05-instance.sh <server> <ignition.json>` uses your own Ignition config as the user data.

## What the lab does not show

- **The EFI boot order on real hardware.** libvirt imposes its device order through fw_cfg, so
  the network stays first whatever the installer does. Elemental's default auto-installer creates
  no EFI entry: firmware boots the disk by its fallback path (`06-check.sh` prints the entries).
- **NICo itself**: DHCP relay, site explorer, Scout discovery, Redfish power and boot override,
  machine cleanup. The next step: NICo's Tilt stack on kind, these VMs behind one sushy-tools
  instance each, `dpu_policy = "ignore"`, a Flat VPC with `autoNetwork: true`, the operating
  system registered from `state/os.json`; the provider is unchanged.
- **DPUs**: no metadata service (`169.254.169.254:7777`), no routed /31s, no BGP; the VIPs use
  MetalLB L2, which DPU-backed VPCs do not carry.
- **aarch64**: GB200 trays are Grace (arm64). Build with `--arch arm64`, set `cloud.nico.arch:
  arm64`, and run on an arm64 host; emulating arm64 on x86 is too slow for this.
