# Cleanup scripts

For test accounts: they list what is left (and delete it with `--delete`, after a confirmation),
so that nothing keeps costing money after `elemental3-deploy destroy`. Run `destroy` first: it
removes everything a cluster created; these catch leftovers and uploaded images (which belong to no
cluster).

- `gcp-cleanup.sh <project> [--delete]`: **everything billable** in a Google Cloud project
  (instances, disks, snapshots, custom images, load balancers, addresses, Cloud NAT, firewall
  rules, networks, buckets), not only what elemental3-deploy made: for a dedicated test project.
  It keeps the free `default` network. Uses gcloud's configuration, or `CLOUDSDK_CONFIG` (e.g.
  `~/.config/gcloud-<profile>` for a `cloud.profile`). Deleting the project
  (`gcloud projects delete <project>`) is the surest way.
- `oci-cleanup.sh <compartment OCID> [region] [--delete]`: only what elemental3-deploy created in
  an OCI compartment and region (resources tagged `elemental-managed-by: elemental-deploy`, images
  tagged by `image upload`, `elemental-upload-*` buckets): safe in a shared compartment. Uses
  `$OCI_CLI_PROFILE` (default `DEFAULT`); session token profiles are detected. Needs the OCI CLI.
