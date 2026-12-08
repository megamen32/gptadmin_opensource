#!/usr/bin/env python3
"""Render the existing exposure ingress rules offline; never reload an edge.

The canonical public Hub path preserves Host. Route exposure names through it
before the broad child wildcard; keep the standalone staging name untouched.
Use the normal hash-checked HAProxy swap and Nginx validation/reload.
"""
from pathlib import Path
import argparse
import re

# Keep the domain literal so the public exporter can rewrite it consistently.
EXPOSURE_DOMAIN = "t.became.bezrabotnyi.com"
EXPOSURE_NAME_PATTERN = r"^[0-9]+-[a-z0-9-]+-[a-z2-7]{12}"
HAOS_ACL = (
    "    acl gptadmin_quorum_public hdr(host),field(1,:),lower -m reg "
    + EXPOSURE_NAME_PATTERN + "[.]" + re.escape(EXPOSURE_DOMAIN).replace(r"\.", "[.]") + "$"
)
HAOS_ANCHOR = re.compile(r"(?m)^    acl gptadmin_quorum_public hdr\(host\),field\(1,:\),lower -i mcp\.bezrabotnyi\.com [^\n]+$")
NGINX_OLD = '  "~' + EXPOSURE_NAME_PATTERN + r"\." + re.escape(EXPOSURE_DOMAIN) + '$" http://127.0.0.1:18950;'
NGINX_NEW = NGINX_OLD.replace("http://127.0.0.1:18950", "http://gptadmin_hub_active")

def render_haos(text: str) -> str:
    matches = list(HAOS_ANCHOR.finditer(text))
    if len(matches) != 1:
        raise ValueError("review the canonical public ACL before installing")
    anchor = matches[0]
    child = "    use_backend be_gptadmin_child if host_gptadmin_child"
    canonical = re.search(r"(?m)^    use_backend gptadmin_quorum_[a-z0-9_]+ if gptadmin_quorum_public(?: .*)?$", text)
    if canonical is None or text.count(child) != 1 or not anchor.end() < canonical.start() < text.index(child):
        raise ValueError("canonical route must precede the child wildcard")
    if text.count(HAOS_ACL) == 1 and text[anchor.end():].startswith("\n" + HAOS_ACL + "\n"):
        return text
    if HAOS_ACL in text:
        raise ValueError("ambiguous exposure ACL")
    return text[:anchor.end()] + "\n" + HAOS_ACL + text[anchor.end():]

def render_nginx(text: str) -> str:
    if text.count(NGINX_NEW) == 1 and NGINX_OLD not in text:
        return text
    if text.count(NGINX_OLD) != 1 or NGINX_NEW in text:
        raise ValueError("review the existing exposure upstream")
    return text.replace(NGINX_OLD, NGINX_NEW)

def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("edge", choices=("haos", "nginx"))
    parser.add_argument("source", type=Path)
    parser.add_argument("candidate", type=Path)
    args = parser.parse_args()
    render = render_haos if args.edge == "haos" else render_nginx
    # Exclusive creation; no accidental overwrite of an installed config.
    result = render(args.source.read_text())
    import os
    fd = os.open(args.candidate, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "w") as file:
        file.write(result)

if __name__ == "__main__":
    main()
