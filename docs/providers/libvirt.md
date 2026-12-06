# libvirt provider

Deploys a cluster as virtual machines on a libvirt host, reached over SSH: a lab server, a
workstation, a remote KVM host. No cloud account needed.

```shell
elemental3-deploy init --provider libvirt --libvirt-uri qemu+ssh://root@kvm.example.com/system \
  --release registry.suse.com/elemental/rke2/rke2-manifest \
  --control-planes 1 mycluster
cd mycluster
elemental3-deploy plan
elemental3-deploy apply
```

## The libvirt host

An x86_64 Linux machine with:

- libvirt reachable for remote clients: `libvirtd`, or with the split daemons (openSUSE
  Tumbleweed, Fedora) `sudo systemctl enable --now virtproxyd.socket`, which provides the
  `/run/libvirt/libvirt-sock` remote connections use. Without it, connecting fails with
  `ssh: rejected: connect failed (open failed)`;
- `sshd` allowing the SSH user to forward to libvirt's socket. The provider connects through
  Unix-socket forwarding, which OpenSSH only permits when local forwarding is allowed: with
  `AllowTcpForwarding no`, add for that user (e.g. `/etc/ssh/sshd_config.d/50-libvirt.conf`)

  ```
  Match User <user>
      AllowTcpForwarding local
  ```

  and check with `sudo sshd -T -C user=<user>,host=x,addr=127.0.0.1 | grep allowtcpforwarding`.
  Otherwise connecting fails with `connect failed (open failed)`, and the host's journal shows
  `Received request to connect to path /var/run/libvirt/libvirt-sock, but the request was denied`;
- a **directory** storage pool (the `default` pool usually is one,
  `/var/lib/libvirt/images`);
- UEFI firmware (OVMF). The defaults are the openSUSE/SLES paths; set `cloud.libvirt.firmware`
  and `cloud.libvirt.nvramTemplate` elsewhere:

  | Distribution | `firmware` | `nvramTemplate` |
  |---|---|---|
  | openSUSE Tumbleweed, Leap 16, SLES 16 (default) | `/usr/share/qemu/ovmf-x86_64-4m-code.bin` | `/usr/share/qemu/ovmf-x86_64-4m-vars.bin` |
  | Fedora, RHEL | `/usr/share/edk2/ovmf/OVMF_CODE.fd` | `/usr/share/edk2/ovmf/OVMF_VARS.fd` |
  | Debian, Ubuntu | `/usr/share/OVMF/OVMF_CODE_4M.fd` | `/usr/share/OVMF/OVMF_VARS_4M.fd` |

- an SSH user with access to the system libvirt daemon (e.g. in the `libvirt` group); root
  login is not needed. Use it in the URI: `qemu+ssh://<user>@<host>/system`. SSH access from the
  machine running `elemental3-deploy`: the key in your SSH agent, and the host in
  `~/.ssh/known_hosts` (connect once with `ssh` first);
- for `image.mode: build`: `podman` and `qemu-img`, and enough space in `/var/tmp` for a build
  (about 20 GiB). `elemental3 customize` runs in a container as root inside it: with podman as
  root if the user has passwordless `sudo`, else rootless podman (needs `/etc/subuid` and
  `/etc/subgid` entries for the user; verified on openSUSE Tumbleweed: the image is built
  correctly, as customize is root inside the container's user namespace). The built image is uploaded to the pool through libvirt,
  so the user needs no write access to the pool directory.

## Images

- `image.mode: build` (the default of `init --provider libvirt`): every `apply` whose configuration
  changed builds a qcow2 for the cluster on the libvirt host, with the configuration embedded, as
  `<cluster>-<build>.qcow2` in the pool. Nodes boot copies of it and get only their hostname and
  role at boot. A configuration change builds a new image and replaces the nodes.
- `image.mode: prebuilt`: `image.id` is a qcow2 built once with `elemental3 customize` and
  `ignition.platform.id=qemu` in its kernel command line, the same release and systemd extensions
  as `release.yaml`. `volume:<name>` uses a volume already in the pool as is (never uploaded or
  deleted: one generic image for many clusters, like a marketplace image); a path (relative to
  the configuration directory) or URL is uploaded to the pool through the machine running
  `elemental3-deploy`. The whole configuration is delivered at boot through QEMU's
  `fw_cfg`, as a marketplace image would get it as user data.

Node disks are copy-on-write copies of the image and have its size: in build mode, the largest
`diskSizeGB` of the pools.

## Network and addresses

Each cluster gets a NAT network (`network.vpcCIDR`, default `192.168.150.0/24` from `init`) on the
libvirt host:

| Address | Use |
|---|---|
| `.10` | Kubernetes API, held by Elemental's MetalLB (`apiVIPMode: managed`); `https://<.10>.sslip.io:6443` |
| `.11` | Ingress, held by MetalLB for Traefik's Service; `<.11>.sslip.io` is `${ELEMENTAL_DEPLOY_INGRESS_HOST}` (e.g. Rancher) |
| `.100`… | Nodes (DHCP) |

The network is reachable from the libvirt host only. From your machine, route it through SSH with
[sshuttle](https://github.com/sshuttle/sshuttle) (only SSH and Python needed on the host):

```shell
sshuttle -r <user>@<host> 192.168.150.0/24
```

While it runs, the kubeconfig from `elemental3-deploy kubeconfig`, `elemental3-deploy watch` (and
`apply --watch`), and ingress names such as `https://rancher-192.168.150.11.sslip.io` work
directly. `network.apiCIDRs` and `ingressCIDRs`
are not enforced.

## SELinux

QEMU reads each node's Ignition file through `fw_cfg`, and libvirt does not relabel it as it does
disks. On openSUSE Tumbleweed with SELinux enforcing, the default pool works (verified). If
another host's policy denies it (`ausearch -m avc -ts recent` shows `qemu` denied on a `.ign`
file, and nodes boot without their configuration), give the Ignition files their own pool, in a
directory labelled `virt_content_t` (read-only VM content, like installation ISOs); new files
inherit the label. Once, on the libvirt host:

```shell
sudo mkdir -p /var/lib/libvirt/elemental-ignition
sudo semanage fcontext -a -t virt_content_t '/var/lib/libvirt/elemental-ignition(/.*)?'
sudo restorecon -Rv /var/lib/libvirt/elemental-ignition
virsh -c qemu:///system pool-define-as elemental-ignition dir --target /var/lib/libvirt/elemental-ignition
virsh -c qemu:///system pool-start elemental-ignition
virsh -c qemu:///system pool-autostart elemental-ignition
```

and in `deploy.yaml`:

```yaml
cloud:
  libvirt:
    ignitionPool: elemental-ignition
```


## Troubleshooting

- `ssh: unable to authenticate`: the Terraform provider uses your SSH agent (and
  `~/.ssh/id_rsa`), not `~/.ssh/config` or other key files. Load the key: `ssh-add <key>`. It
  does not apply `~/.ssh/config` host aliases either: put the real host name and port in the URI.

- Serial console of a node, on the libvirt host: `virsh console <cluster>-cp-01`. Logging in
  needs a user with a password from `butane.yaml`.
- Ignition fails to read its configuration: on hosts with AppArmor (Ubuntu), QEMU may be denied
  the Ignition file in the pool; allow it, or set `security_driver = "none"` in
  `/etc/libvirt/qemu.conf` on a lab host.
- A build log is printed by `apply`; a failed build leaves nothing behind on the host, and the next
  `apply` builds again.

The Terraform provider is `dmacvicar/libvirt` 0.8.x (0.9 changed its schema).
