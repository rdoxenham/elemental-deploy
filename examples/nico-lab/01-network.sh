#!/usr/bin/env bash
# On the libvirt host: the lab network. Its dnsmasq plays NICo's DHCP: UEFI firmware gets
# ipxe.efi over TFTP, and iPXE (DHCP option 175) is sent to the fake nico-pxe's boot script.
# Servers get fixed addresses (04-hosts.sh), because nico-pxe tells clients apart by address.
# Leases follow the MAC alone (dhcp-ignore-clid), as NICo's do: otherwise a reinstalled system,
# with a new machine-id and so a new DHCP client identifier, gets another address while the
# previous install's lease lasts, and the fake nico-pxe no longer knows it.
set -euo pipefail
cd "$(dirname "$0")"
. ./lab.env
VIRSH="virsh -c qemu:///system"

if [ -z "$IPXE_EFI" ]; then
  for f in /usr/share/ipxe/ipxe-x86_64.efi /usr/share/ipxe/ipxe.efi /usr/lib/ipxe/ipxe.efi \
    /usr/share/ipxe.efi/ipxe-x86_64.efi; do
    [ -f "$f" ] && IPXE_EFI=$f && break
  done
fi
[ -n "$IPXE_EFI" ] || { echo "No ipxe.efi found: install ipxe-bootimgs (or ipxe), or set IPXE_EFI" >&2; exit 1; }
sudo mkdir -p "$TFTP_ROOT"
sudo cp "$IPXE_EFI" "$TFTP_ROOT/ipxe.efi"
sudo chmod -R a+rX "$TFTP_ROOT"
command -v restorecon >/dev/null && sudo restorecon -R "$TFTP_ROOT" 2>/dev/null || true

if ! $VIRSH net-info "$NET" >/dev/null 2>&1; then
  cat >"/tmp/$NET.xml" <<XML
<network xmlns:dnsmasq='http://libvirt.org/schemas/network/dnsmasq/1.0'>
  <name>$NET</name>
  <forward mode='nat'/>
  <bridge name='$BRIDGE' stp='on' delay='0'/>
  <ip address='$HOST_IP' netmask='255.255.255.0'>
    <tftp root='$TFTP_ROOT'/>
    <dhcp>
      <range start='$NET_PREFIX.200' end='$NET_PREFIX.250'/>
    </dhcp>
  </ip>
  <dnsmasq:options>
    <dnsmasq:option value='dhcp-ignore-clid'/>
    <dnsmasq:option value='dhcp-match=set:ipxe,175'/>
    <dnsmasq:option value='dhcp-boot=tag:!ipxe,ipxe.efi'/>
    <dnsmasq:option value='dhcp-boot=tag:ipxe,$PXE_URL/api/v0/pxe/boot.ipxe'/>
  </dnsmasq:options>
</network>
XML
  $VIRSH net-define "/tmp/$NET.xml" >/dev/null
  rm -f "/tmp/$NET.xml"
  $VIRSH net-autostart "$NET" >/dev/null
fi
$VIRSH net-info "$NET" | grep 'Active: *yes' >/dev/null || $VIRSH net-start "$NET" >/dev/null

# The servers reach the fake nico-pxe on the host.
if command -v firewall-cmd >/dev/null && sudo firewall-cmd --state >/dev/null 2>&1; then
  sudo firewall-cmd --zone=libvirt --add-port="$PXE_PORT/tcp" >/dev/null
  sudo firewall-cmd --permanent --zone=libvirt --add-port="$PXE_PORT/tcp" >/dev/null
fi
echo "Network $NET ($HOST_IP/24) ready; iPXE clients chain to $PXE_URL/api/v0/pxe/boot.ipxe"
