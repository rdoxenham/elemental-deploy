# Building generic images

`elemental3-deploy image build` builds the **generic image** of a release for a provider: what
`image.mode: prebuilt` deployments boot, and what a marketplace listing holds. It contains the
release's software only (the OS, Kubernetes, the systemd extensions you enable) and the provider's
Ignition platform in the kernel command line. No cluster configuration, token or credentials: every
cluster gets its configuration at boot.

Official images come from the release build system. This command is for development, for testing
the prebuilt path before official images exist, and for private images in your own account.

```shell
elemental3-deploy image build --provider aws \
  --release registry.suse.com/elemental/rke2/rke2-manifest:1.37.2 --arch amd64 -o ~/images
```

It runs the standard `elemental3 customize` from the Elemental container image (the version
`elemental3-deploy` renders with; `--elemental-image` to change it) with podman, writes the image
in the provider's upload format, writes `<name>.json` next to it (release, architecture, Ignition
platform, SHA-256, ...).

| `--provider` | File | Ignition platform | Default size | Imported as |
|---|---|---|---|---|
| `aws` | VMDK, streamOptimized (built raw, converted with `qemu-img` from the Elemental image: only the used blocks, compressed, a fraction of the raw size to upload) | `aws` | 8 GiB (the root filesystem grows to the node's volume) | an AMI, through S3 and VM Import |
| `gcp` | `disk.raw` in a gzipped GNU tar | `gcp` | 10 GiB (grown to the node's disk) | a Compute Engine image, through Cloud Storage |
| `oci` | qcow2 | `oraclecloud` | 10 GiB (grown to the boot volume) | a custom image, through Object Storage, set to UEFI |
| `metal3` | qcow2 | `openstack` | 10 GiB (grown to the disk) | an HTTP server Ironic reaches (no upload command) |
| `libvirt` | qcow2 | `qemu` | 40 GiB (node disks keep the image's size) | a volume in the libvirt storage pool |
| `nico` | installer ISO, and `<name>-netboot/` (kernel, initrd) with `--netboot-url` | `metal` | the target disk | served over HTTP; a NICo templated iPXE operating system (`kernel-initrd` template) boots the netboot kernel and initrd (no upload command) |

Options:

- `--enable <extension>`: systemd extensions of the release to build in (repeatable). They must
  match what the clusters enable in `release.yaml`. Helm charts are not image content: they are
  installed from the cluster configuration at boot.
- `--arch amd64|arm64`: one image per architecture (e.g. Graviton instances need arm64).
- `--install <file>`: an `install.yaml` to start from (kernel arguments, `cryptoPolicy: fips`,
  `raw.diskSize`); the provider's Ignition platform is added to its kernel command line.
- `--name`: default `elemental-generic-<release>-<provider>-<arch>`.
- `--kernel-arg <arg>`: added to the installed system's kernel command line (repeatable).

For `nico` (NVIDIA Infra Controller bare metal, see [providers/nico.md](providers/nico.md)):

- `--install-device <disk>` (required): where the installer writes the system (`iso.device`),
  preferably a `/dev/disk/by-id/` path that exists on every target.
- `--netboot-url <url>`: where the ISO will be served; the build then also writes
  `<name>-netboot/`, and `<name>.json` records its kernel, initrd and kernel command line
  (`netboot`): what the NICo operating system definition boots.
- `--config-url <url>`: added as `ignition.config.url`, where Ignition fetches the node
  configuration on first boot: the instance's user data from nico-pxe
  (`http://<nico-pxe>:8080/api/v0/cloud-init/tenant/user-data`, which answers by source address
  and needs no DPU), or the DPU's metadata service (`http://169.254.169.254:7777/latest/user-data`).
  Add `--kernel-arg rd.neednet=1 --kernel-arg ip=dhcp` so that the initrd brings the network up.

NICo's own image-based operating systems are not used: its imager expects Ubuntu-style cloud
images (it runs `update-grub`, grows an ext4 root and writes a cloud-init seed). See
[examples/nico-lab](../examples/nico-lab) for a lab that boots this the way NICo does.

## Where to run it

`customize` runs in a Linux container. On Linux, install podman; rootless podman works. On macOS,
podman runs containers in `podman machine`, which only shares your home directory: write the
output under it (`-o ~/images`). Building an x86_64 image on Apple silicon emulates the
architecture and is slow; build on a Linux host of the image's architecture instead, e.g. with
`make build-linux` and copying `build/elemental3-deploy-linux-amd64` there.

Reading the release manifest needs SUSE/elemental#684 in the build of `elemental3-deploy` (rootless
unpack), as for `init` and `plan`.

## Uploading

`elemental3-deploy image upload` uploads an image for the provider it was built for. It reads
`<name>.json`, checks the file against its SHA-256, uploads it, and records where in the metadata.

```shell
elemental3-deploy image upload ~/images/elemental-generic-rke2-manifest-1.37.2-aws-x86_64.vmdk --region eu-west-2
elemental3-deploy image upload ~/images/elemental-generic-rke2-manifest-1.37.2-libvirt-x86_64.qcow2 \
  --libvirt-uri qemu+ssh://<user>@<host>/system
```

It ends with the image's ID, for `image.id` in `deploy.yaml` (with `image.mode: prebuilt`). Uploaded images
belong to no cluster: `destroy` never touches them. Remove one with
`elemental3-deploy image delete <image> --region <region>` (or `--libvirt-uri`), which also removes
its record.

### AWS

With AWS credentials (`AWS_PROFILE`, `--profile`, ...) where the image file is (no AWS CLI needed):

1. checks no AMI of that name exists in the region;
2. stages the file in S3: a temporary private bucket (`elemental-upload-<account>-<region>-<random>`,
   deleted afterwards), or `--bucket`;
3. imports it as an EBS snapshot with VM Import (as VMDK, or raw for images built before the
   conversion), and waits (usually 5-20 minutes). If the import fails, the staged image is kept:
   the error names the bucket, and retrying with `--bucket <it>` reuses the upload;
4. registers a UEFI AMI (ENA, IMDSv2) from it, tagged with the image name, release and SHA-256.

VM Import needs a **service role** in the account. `image upload` uses its own,
`elemental-vmimport`, so that a `vmimport` role made for other imports is never relied on or
changed: `--create-role` creates it the first time; afterwards each upload refreshes its policy
(read `elemental-upload-*` buckets and the `--bucket`) before uploading anything. With
`--role-name <role>`, an existing role is used as it is: it must allow `s3:GetObject` on the upload
bucket. To create the default role yourself (as `elemental-vmimport`):

```shell
cat > trust.json <<'JSON'
{"Version": "2012-10-17", "Statement": [{"Effect": "Allow",
  "Principal": {"Service": "vmie.amazonaws.com"}, "Action": "sts:AssumeRole",
  "Condition": {"StringEquals": {"sts:Externalid": "vmimport"}}}]}
JSON
cat > policy.json <<'JSON'
{"Version": "2012-10-17", "Statement": [
  {"Effect": "Allow", "Action": ["s3:GetBucketLocation", "s3:GetObject", "s3:ListBucket"],
   "Resource": ["arn:aws:s3:::elemental-upload-*", "arn:aws:s3:::elemental-upload-*/*"]},
  {"Effect": "Allow", "Action": ["ec2:ModifySnapshotAttribute", "ec2:CopySnapshot",
   "ec2:RegisterImage", "ec2:Describe*"], "Resource": "*"}]}
JSON
aws iam create-role --role-name elemental-vmimport --assume-role-policy-document file://trust.json
aws iam put-role-policy --role-name elemental-vmimport --policy-name elemental-image-upload --policy-document file://policy.json
```

AMIs are regional: upload once per region (each is recorded). With `image.owner` and `image.name`
in `deploy.yaml`, clusters find the newest matching image per node architecture.

### GCP

`image build --provider gcp` packs the raw image as `disk.raw` in a gzipped tar (GNU format), what
Compute Engine imports. With Application Default Credentials (or `--profile`) where the image file is:

```shell
elemental3-deploy image upload ~/images/elemental-generic-rke2-manifest-1.37.2-gcp-x86_64.tar.gz \
  --project <project> --region <region>
```

1. checks no image of that name exists in the project (the name is made a valid image name:
   lowercase, `-` for `.` and `_`);
2. stages the file in a temporary private bucket in `--region` (deleted afterwards), or `--bucket`;
3. creates the image from it with the guest OS features `UEFI_COMPATIBLE`, `GVNIC` and
   `VIRTIO_SCSI_MULTIQUEUE`, and the architecture.

The same by hand, with gcloud:

```shell
gcloud storage buckets create gs://<bucket> --project <project> --location <region>
gcloud storage cp <image>.tar.gz gs://<bucket>/
gcloud compute images create <name> --project <project> --source-uri gs://<bucket>/<image>.tar.gz \
  --architecture X86_64 --guest-os-features UEFI_COMPATIBLE,GVNIC,VIRTIO_SCSI_MULTIQUEUE
```

Images are global: the upload is recorded per project. Clusters use
`image.id: projects/<project>/global/images/<name>`.

### OCI

`image build --provider oci` builds a qcow2. With credentials in `~/.oci/config` (or `--profile`) where the image file is:

```shell
elemental3-deploy image upload ~/images/elemental-generic-rke2-manifest-1.37.2-oci-x86_64.qcow2 \
  --region <region> --compartment <compartment OCID> [--profile <profile>]
```

1. checks no image of that name exists in the compartment;
2. stages the file in a temporary private bucket (deleted afterwards), or `--bucket`;
3. imports it as a custom image (QCOW2, paravirtualized) and waits;
4. sets its firmware to UEFI with an image capability schema (imported images default to BIOS);
   arm64 images are also made compatible with the Ampere flex shapes.

The same by hand, with the OCI CLI:

```shell
oci os object put --bucket-name <bucket> --file <image>.qcow2
oci compute image import from-object --compartment-id <compartment> --namespace <namespace> \
  --bucket-name <bucket> --name <image>.qcow2 --display-name <name> \
  --source-image-type QCOW2 --launch-mode PARAVIRTUALIZED
oci compute image-capability-schema create --compartment-id <compartment> --image-id <image OCID> \
  --global-image-capability-schema-version-name <version> \
  --schema-data '{"Compute.Firmware":{"descriptorType":"enumstring","source":"IMAGE","defaultValue":"UEFI_64","values":["UEFI_64"]}}'
```

(`<version>`: `oci compute global-image-capability-schema list --all`.) Custom images are
regional: upload once per region. Clusters use `image.id: <image OCID>`.

### libvirt

Uploads the qcow2 into the storage pool through libvirt, from the machine running
`elemental3-deploy` (no tools needed on the host), as `<name>.qcow2`. Clusters then use
`image.id: volume:<name>.qcow2`. The upload has its own small state in
`$XDG_STATE_HOME/elemental-deploy/images/`.

## Adding a provider

A provider describes its image in `GenericImage()` (customize format, a `qemu-img` conversion, an
archive, file extension, default size) and implements
`ImageUploader` to upload and delete images. Azure would need a fixed-size VHD (a `qemu-img`
conversion with `subformat=fixed`).
