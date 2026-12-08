#!/usr/bin/env python3
"""A DHCPv4 relay agent for the lab network, as a switch would be one (RFC 1542): NICo's Kea
answers relayed requests only, and picks the network by the relay address (giaddr).

    dhcp-relay.py --interface virbr-nico --local 192.168.126.1 --server 192.168.126.10

Requests from clients on the interface go to the server with giaddr set to --local; the
server's replies go back to the client: by broadcast on the interface, or to the client's
address when it has one (renewals). Needs root (port 67, SO_BINDTODEVICE).
"""
import argparse
import ipaddress
import logging
import socket
import struct

BOOTREQUEST, BOOTREPLY = 1, 2
SO_BINDTODEVICE = getattr(socket, "SO_BINDTODEVICE", 25)


def mac(pkt):
    return ":".join(f"{b:02x}" for b in pkt[28:28 + min(pkt[2], 16)])


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--interface", required=True)
    p.add_argument("--local", required=True, help="this host's address on the interface (giaddr)")
    p.add_argument("--server", required=True, help="the DHCP server")
    p.add_argument("--port", type=int, default=67, help="the relay's port")
    p.add_argument("--server-port", type=int, default=67)
    p.add_argument("--client-port", type=int, default=68)
    p.add_argument("--verbose", action="store_true")
    a = p.parse_args()
    logging.basicConfig(level=logging.DEBUG if a.verbose else logging.INFO, format="%(message)s")
    local = ipaddress.IPv4Address(a.local).packed
    server = (a.server, a.server_port)

    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_BROADCAST, 1)
    if a.interface != "none":
        s.setsockopt(socket.SOL_SOCKET, SO_BINDTODEVICE, a.interface.encode())
    s.bind(("0.0.0.0", a.port))
    logging.info("relaying DHCP on %s to %s:%d as %s", a.interface, a.server, a.server_port, a.local)

    while True:
        pkt, src = s.recvfrom(4096)
        if len(pkt) < 240 or pkt[236:240] != b"\x63\x82\x53\x63":
            continue
        pkt = bytearray(pkt)
        op, hops = pkt[0], pkt[3]
        giaddr = bytes(pkt[24:28])
        if op == BOOTREQUEST:
            if hops >= 4:
                continue
            pkt[3] = hops + 1
            if giaddr == b"\0\0\0\0":
                pkt[24:28] = local
            s.sendto(pkt, server)
            logging.debug("request from %s -> %s", mac(pkt), a.server)
        elif op == BOOTREPLY and giaddr == local:
            ciaddr = bytes(pkt[12:16])
            broadcast = struct.unpack("!H", pkt[10:12])[0] & 0x8000
            if ciaddr != b"\0\0\0\0" and not broadcast:
                dest = str(ipaddress.IPv4Address(ciaddr))
            else:
                dest = "255.255.255.255"
            s.sendto(pkt, (dest, a.client_port))
            logging.debug("reply for %s (%s) -> %s", mac(pkt),
                          ipaddress.IPv4Address(bytes(pkt[16:20])), dest)


if __name__ == "__main__":
    main()
