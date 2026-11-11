# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0

import argparse
import json
import re
from html import unescape
from pathlib import Path
from urllib.parse import urlsplit

TEXT_SUFFIXES = {".json", ".md", ".mdx", ".yaml", ".yml"}


def reserved_example_host(host):
    # example.com and example.org are reserved for documentation (RFC 2606).
    return any(host == domain or (host or "").endswith("." + domain) for domain in ("example.com", "example.org"))


def audit_scope(sites, reference, scope):
    """Check the documentation sources against the reviewed scope.

    Every Remediation Orchestrator module the Starlark reference documents must
    be in the scope, and every URL in a page, navigation file or API
    specification must use a reviewed host.
    """
    errors = []
    if not reference.is_file():
        return [["reference", "missing generated reference data"]]
    modules = json.loads(reference.read_text(encoding="utf-8"))["maestroModules"]
    for module in modules:
        if module["name"] not in scope["modules"]:
            errors.append(["reference", "unreviewed module", module["name"]])
    allowed_hosts = set(scope["external_hosts"]) | {"localhost", "127.0.0.1"}
    files = sorted(
        file for site in sites for file in site.rglob("*") if file.is_file() and file.suffix in TEXT_SUFFIXES
    )
    for file in files:
        content = unescape(file.read_text(encoding="utf-8"))
        for url in set(re.findall(r"https?://[^\s\"'<>`\\)\]]+", content, re.IGNORECASE)):
            host = urlsplit(url).hostname
            if re.fullmatch(r"\$[a-z_][a-z0-9_]*", host or ""):
                continue  # Shell-variable placeholders are not service addresses.
            if host not in allowed_hosts and not reserved_example_host(host):
                # Do not echo a possibly credential-bearing URL in CI logs.
                errors.append([file.as_posix(), "unreviewed URL host", host])
    return errors, len(files)


def main():
    parser = argparse.ArgumentParser(
        description="Check the Fern documentation sources against the reviewed documentation scope."
    )
    parser.add_argument("sites", type=Path, nargs="+", help="Directories to scan, such as docs/docs and fern")
    parser.add_argument("--reference", type=Path, required=True, help="Generated Starlark reference data")
    parser.add_argument(
        "--scope", type=Path, required=True, help="Reviewed documentation scope generated with the projection"
    )
    args = parser.parse_args()
    result = audit_scope(args.sites, args.reference, json.loads(args.scope.read_text(encoding="utf-8")))
    if isinstance(result, list):
        errors, files = result, 0
    else:
        errors, files = result
    print(json.dumps({"files": files, "error_count": len(errors), "errors": errors[:30]}, indent=2))
    return int(not files or bool(errors))


if __name__ == "__main__":
    raise SystemExit(main())
