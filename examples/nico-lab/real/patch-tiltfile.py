#!/usr/bin/env python3
"""Make NICo's Tiltfile turn DPF off explicitly when the dpf profile is off.

nico-api now defaults [dpf] enabled = true, but the Tiltfile only writes the
section when the profile is on. Without it, nico-api starts the DPF SDK with no
ServiceAccount token and exits. Zero-DPU sites (ours) want DPF off anyway.
Safe to run more than once.
"""
import sys

path = sys.argv[1]
src = open(path).read()
anchor = "    nico_api_dependencies.extend(['nico-dpf-namespace', 'dpf-crds-ready'])\n"
added = "else:\n    nico_api_values['siteConfig']['nicoApiSiteConfig'] += '\\n[dpf]\\nenabled = false\\n'\n"
if added in src:
    sys.exit(0)
if src.count(anchor) != 1:
    sys.exit("patch-tiltfile: the nico-api dpf block has changed upstream; set [dpf] enabled = false by hand")
open(path, "w").write(src.replace(anchor, anchor + added))
print("patch-tiltfile: DPF disabled when the dpf profile is off")
