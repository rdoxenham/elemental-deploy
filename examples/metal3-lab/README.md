# Metal3 lab on a libvirt host

Emulates a SUSE Edge style bare-metal environment on one Linux host with libvirt, to develop and
test the `metal3` provider without servers:

```
 libvirt host                                      lab network 192.168.125.0/24 (NAT)
 ├─ sushy-tools  :8000  Redfish BMCs for the VMs ──┐   .1   the host: BMCs, image server
 ├─ nginx        :8080  images for Ironic          │   .10  management cluster API (MetalLB)
 └─ VMs ───────────────────────────────────────────┤   .11  its ingress
    ├─ metal3-cp-01   management cluster (RKE2,    │   .12  Ironic (MetalLB)
    │                 Metal3 chart, cert-manager)  │   .20, .21  free for a cluster's VIPs
    └─ lab-host-0..2  "bare-metal servers": UEFI,  │   .100+ DHCP
                      empty disk, powered off ─────┘
```

Metal3 handles the servers as real ones: power and virtual media through Redfish (sushy-tools
drives libvirt), its agent booted from an ISO for inspection, the image written to disk, user
data on a config drive.

Needs: on the libvirt host `kubectl`, `helm`, `virt-install`, `podman`, `openssl`, and about
40 GiB of memory (`lab.env` sizes it); on your machine elemental3-deploy and OpenTofu/Terraform.
Your machine reaches the lab network only through the host: route it with
`sshuttle -r <user>@<kvm-host> 192.168.125.0/24`, or run the commands on the host.

## Steps

On your machine:

```shell
cd examples/metal3-lab
export LIBVIRT_URI=qemu+ssh://<user>@<kvm-host>/system
./01-mgmt-cluster.sh ../manifests/rancher-rke2-1.37.2.yaml   # the management cluster (WATCH=1 to follow it)
scp -r ../metal3-lab ../manifests/rancher-rke2-1.37.2.yaml <user>@<kvm-host>:
```

On the libvirt host:

```shell
mv ~/rancher-rke2-1.37.2.yaml ~/metal3-lab/ && cd ~/metal3-lab
./02-metal3.sh       # waits for the management cluster, installs Metal3 (~5 minutes)
./03-sushy.sh        # Redfish emulator (opens 8000 and 8080 in firewalld's libvirt zone)
./04-hosts.sh        # 3 servers and their BareMetalHosts; ENROL=0: servers only, for deploy.yaml to enrol
kubectl --kubeconfig metal3.kubeconfig get bmh -w    # registering -> inspecting -> available (~3 minutes)
```

`04-hosts.sh` also writes `hosts-bmc.yaml`: the servers' BMC addresses and boot MACs, as
`deploy.yaml` `hosts:` entries to enrol.

## Deploying clusters

From your machine (with sshuttle), with an image for bare metal on the lab's image server. The
paths assume the repository is cloned to `~/elemental-deploy` and built there (`make build`):

```shell
~/elemental-deploy/build/elemental3-deploy image build --provider metal3 --release file://$HOME/elemental-deploy/examples/manifests/rancher-rke2-1.37.2.yaml -o ~/images
scp ~/images/elemental-generic-rancher-rke2-1.37.2-metal3-x86_64.qcow2 <user>@<kvm-host>:metal3-lab/images/   # served by 05-spike-image.sh's nginx
shasum -a 256 ~/images/elemental-generic-rancher-rke2-1.37.2-metal3-x86_64.qcow2   # its SHA-256, for --image-checksum

~/elemental-deploy/build/elemental3-deploy init --provider metal3 --release file://$HOME/elemental-deploy/examples/manifests/rancher-rke2-1.37.2.yaml --enable cert-manager \
  --metal3-kubeconfig ~/elemental-deploy/examples/metal3-lab/metal3.kubeconfig \
  --control-plane-hosts lab-host-0 --pool worker=lab-host-1,lab-host-2 \
  --api-vip 192.168.125.20 --ingress-vip 192.168.125.21 \
  --image-id http://192.168.125.1:8080/elemental-generic-rancher-rke2-1.37.2-metal3-x86_64.qcow2 \
  --image-checksum <the SHA-256 above> a
cd a && ~/elemental-deploy/build/elemental3-deploy plan && ~/elemental-deploy/build/elemental3-deploy apply --watch
```

Variations tested: hosts picked by label (`kubectl label bmh ... cluster-role=worker`, then
`--control-planes 1 --control-plane-selector cluster-role=control-plane --pool worker=2:cluster-role=worker`),
and servers enrolled from `deploy.yaml` (delete the BareMetalHosts, put the `hosts-bmc.yaml`
entries in `hosts:`, BMC credentials in `~/.config/elemental-deploy/bmc.yaml`; sushy-tools accepts
any). See docs/providers/metal3.md.

## The config drive spike

`05-spike-image.sh` builds an Elemental image with `ignition.platform.id=openstack` and starts the
image server; `06-spike-provision.sh` provisions one host with it and a small Ignition config by
hand. It proved what the provider relies on: Ignition reads Ironic's config drive.

## Reset and teardown

```shell
./07-reset-hosts.sh    # every host back to available (disks cleaned); the rest stays up
./99-teardown.sh       # removes the servers, sushy-tools and the image server
cd mgmt && ~/elemental-deploy/build/elemental3-deploy destroy --yes   # on your machine: the management cluster
```

The scripts write `mgmt/`, `metal3.kubeconfig` (a credential), `hosts*.yaml`, `sushy/` and
`images/` here; `.gitignore` keeps them out of git.
