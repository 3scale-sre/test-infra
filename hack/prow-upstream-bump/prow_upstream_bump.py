#!/usr/bin/env python3
"""Move every upstream Prow component pinned in manifests/prow/kustomization.yaml to one build.

Upstream (kubernetes-sigs/prow) publishes each component as
us-docker.pkg.dev/k8s-infra-prow/images/<component>:v<YYYYMMDD>-<sha9>, where <sha9> is the commit
of that build. The nine components run as one suite and are bumped together, so the newest
build that exists for *every* pinned component wins; a build still being published is skipped,
never half applied. The result is a single pull request on a rolling branch.

Not covered, on purpose: label_sync (upstream stopped publishing it with Prow builds), the
decoration utility images in config.yaml, and the vendored ProwJob CRD. The CRD is only checked:
a build that changes it opens a draft pull request that says so.

Needs skopeo and, outside --dry-run, git plus a gh credential that may push and open pull requests.
"""

import argparse
import datetime
import hashlib
import json
import os
import re
import subprocess
import sys
from pathlib import Path

REGISTRY = "us-docker.pkg.dev/k8s-infra-prow/images"
KUSTOMIZATION = "manifests/prow/kustomization.yaml"
UPSTREAM = "kubernetes-sigs/prow"
CRD_PATH = "config/prow/cluster/prowjob-crd/prowjob_customresourcedefinition.yaml"
DEPLOY_PREFIX = "config/prow/cluster/"
TAG = re.compile(r"^v(\d{8})-([0-9a-f]{7,12})$")
ENTRY = re.compile(
    r"(?P<head>  - name: quay\.io/prow/(?P<component>[a-z0-9-]+)\n"
    r"    newName: (?P<new_name>\S+)\n"
    r"    newTag: )(?P<tag>\S+)(?P<mid>\n    digest: )(?P<digest>sha256:[0-9a-f]{64})"
)
WINDOW = 12  # newest tags (by date prefix) considered; same-day builds are ordered by creation time


def sh(*args, check=True):
    return subprocess.run(args, check=check, capture_output=True, text=True).stdout


def skopeo(*args):
    return subprocess.run(("skopeo", "--override-os", "linux", "--override-arch", "amd64", *args),
                          check=True, capture_output=True).stdout


def digest_of(component, tag):
    """Manifest (index) digest: the exact bytes the registry serves for the tag."""
    raw = skopeo("inspect", "--raw", "--retry-times", "3", f"docker://{REGISTRY}/{component}:{tag}")
    return "sha256:" + hashlib.sha256(raw).hexdigest()


def exists(component, tag):
    try:
        digest_of(component, tag)
    except subprocess.CalledProcessError:
        return False
    return True


def created_of(component, tag):
    config = json.loads(skopeo("inspect", "--config", "--retry-times", "3", f"docker://{REGISTRY}/{component}:{tag}"))
    return datetime.datetime.fromisoformat(config["created"].replace("Z", "+00:00"))


def read_pins(text):
    pins = [m.groupdict() for m in ENTRY.finditer(text)]
    if not pins:
        raise SystemExit(f"{KUSTOMIZATION}: no quay.io/prow/* images entries found")
    for pin in pins:
        if pin["new_name"] != f"{REGISTRY}/{pin['component']}":
            raise SystemExit(f"{pin['component']}: newName {pin['new_name']} is not {REGISTRY}/{pin['component']}")
        if not TAG.match(pin["tag"]):
            raise SystemExit(f"{pin['component']}: newTag {pin['tag']} is not an upstream build tag")
    if len(pins) != len(re.findall(r"^  - name: quay\.io/prow/", text, re.M)):
        raise SystemExit(f"{KUSTOMIZATION}: a quay.io/prow/* images entry does not match the expected layout")
    return pins


def choose(components, current_tag):
    """Newest build present for every component, or None when nothing newer than current exists."""
    tags = [t for t in json.loads(skopeo("list-tags", "--retry-times", "3",
                                         f"docker://{REGISTRY}/{components[0]}"))["Tags"] if TAG.match(t)]
    tags.sort(key=lambda t: TAG.match(t).group(1), reverse=True)
    complete = []
    for tag in tags[:WINDOW]:
        missing = [c for c in components if not exists(c, tag)]
        if missing:
            print(f"skip {tag}: not published for {', '.join(missing)}")
            continue
        complete.append((created_of(components[0], tag), tag))
    if not complete:
        raise SystemExit("no upstream build is published for every pinned component")
    created, tag = max(complete)
    current_created = created_of(components[0], current_tag)
    if tag == current_tag or created <= current_created:
        return None
    return tag


def compare(old_tag, new_tag):
    """Upstream commits and deployment-relevant files between the two builds, for the reviewer."""
    old, new = (TAG.match(t).group(2) for t in (old_tag, new_tag))
    info = {"url": f"https://github.com/{UPSTREAM}/compare/{old}...{new}", "commits": None,
            "deploy_files": [], "crd_changed": None}
    try:
        data = json.loads(sh("gh", "api", f"repos/{UPSTREAM}/compare/{old}...{new}"))
    except subprocess.CalledProcessError as error:
        info["error"] = (error.stderr or "").strip()[:300]
        return info
    info["commits"] = data["total_commits"]
    files = [f["filename"] for f in data.get("files", [])]
    info["deploy_files"] = [f for f in files if f.startswith(DEPLOY_PREFIX)]
    # The compare API lists at most 300 files: a full list cannot prove the CRD is unchanged.
    info["crd_changed"] = True if CRD_PATH in files else (None if len(files) >= 300 else False)
    return info


def render(text, pins, new_tag, digests):
    by_component = {p["component"]: p for p in pins}

    def replace(match):
        component = match.group("component")
        return f"{match.group('head')}{new_tag}{match.group('mid')}{digests[component]}"
    out = ENTRY.sub(replace, text)
    assert {m.group("component") for m in ENTRY.finditer(out)} == set(by_component)
    return out


def body(pins, new_tag, digests, info, old_tag):
    lines = [
        f"Moves the upstream Prow suite from `{old_tag}` to `{new_tag}` (`{UPSTREAM}`).",
        "",
        "| Component | Digest |", "| --- | --- |",
        *(f"| `{p['component']}` | `{p['digest'][:19]}…` → `{digests[p['component']][:19]}…` |" for p in pins),
        "",
        "Not moved: `label_sync` (no longer published with Prow builds), the decoration utility images in "
        "`manifests/prow/common/configmaps/config.yaml`, and the vendored ProwJob CRD.",
        "",
        f"Upstream comparison: {info['url']}"
        + (f" ({info['commits']} commits)" if info["commits"] is not None else
           f" — the compare API call failed: `{info.get('error', '')}`"),
    ]
    if info["deploy_files"]:
        lines += ["", "Upstream reference-deployment files that changed (`config/prow/cluster/`), check them against "
                  "`manifests/prow/`:", *(f"- `{f}`" for f in info["deploy_files"])]
    if info["crd_changed"] is True:
        lines += ["", "**The upstream ProwJob CRD changed in this range.** `manifests/prow/common/crds/prowjobs.yaml` "
                  "is a vendored copy and is not touched by this pull request: refresh it before merging."]
    elif info["crd_changed"] is None:
        lines += ["", "**Could not establish whether the upstream ProwJob CRD changed** (comparison unavailable or "
                  "truncated). Check it before merging."]
    lines += [
        "", "Acceptance is the stack coming up healthy after Argo CD syncs `prow`, not a unit test:",
        "- `hook`, `tide`, `deck`, `crier`, `sinker`, `horologium`, `prow-controller-manager`, "
        "`status-reconciler`, `ghproxy` Ready, no restart loops;",
        "- a webhook delivered through the relay reaches `hook` (a comment on any 3scale-sre PR is acknowledged);",
        "- `tide` syncs its pools without errors, and the next `echo-test` periodic ProwJob succeeds.",
        "", "Rollback: revert this commit (it only changes image tags and digests).",
        "", "Opened by `.github/workflows/prow-upstream-bump.yaml`; superseded in place when a newer build appears.",
        "", "/kind cleanup",
    ]
    return "\n".join(lines) + "\n"


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--source", type=Path, default=Path("."), help="repository checkout (default: .)")
    parser.add_argument("--base-branch", default="main")
    parser.add_argument("--branch", default="automated/prow-upstream-bump")
    parser.add_argument("--build-tag", help="use this upstream build instead of the newest complete one")
    parser.add_argument("--dry-run", action="store_true", help="resolve and report; write nothing")
    args = parser.parse_args()

    path = args.source / KUSTOMIZATION
    text = path.read_text()
    pins = read_pins(text)
    components = [p["component"] for p in pins]
    current = sorted({p["tag"] for p in pins})
    if len(current) != 1:
        print(f"note: components are on different builds today: {', '.join(current)}")
    old_tag = max(current, key=lambda t: TAG.match(t).group(1))

    if args.build_tag:
        if not TAG.match(args.build_tag):
            raise SystemExit(f"{args.build_tag} is not an upstream build tag")
        missing = [c for c in components if not exists(c, args.build_tag)]
        if missing:
            raise SystemExit(f"{args.build_tag} is not published for {', '.join(missing)}")
        new_tag = args.build_tag
    else:
        new_tag = choose(components, old_tag)
    if new_tag is None or (len(current) == 1 and new_tag == old_tag):
        print(f"up to date: every component is on {old_tag}, the newest complete upstream build")
        return
    digests = {c: digest_of(c, new_tag) for c in components}
    out = render(text, pins, new_tag, digests)
    info = compare(old_tag, new_tag)
    message = body(pins, new_tag, digests, info, old_tag)
    title = f"chore(prow): bump upstream Prow to {new_tag}"
    print(f"{title}\n\n{message}")
    summary = os.environ.get("GITHUB_STEP_SUMMARY")
    if summary:
        Path(summary).write_text(f"### {title}\n\n{message}\n")
    if args.dry_run:
        print("dry run: nothing written")
        return

    git = ["git", "-C", str(args.source)]
    sh(*git, "fetch", "origin", args.base_branch)
    sh(*git, "switch", "-C", args.branch, f"origin/{args.base_branch}")
    path.write_text(out)
    sh(*git, "add", KUSTOMIZATION)
    sh(*git, "commit", "-m", f"{title}\n\n{message}")
    sh(*git, "push", "--force", "origin", f"{args.branch}:{args.branch}")
    existing = json.loads(sh("gh", "pr", "list", "--head", args.branch, "--base", args.base_branch,
                             "--state", "open", "--json", "number,isDraft"))
    if existing:
        number = str(existing[0]["number"])
        sh("gh", "pr", "edit", number, "--title", title, "--body", message)
        print(f"updated pull request #{number}")
    else:
        flags = ["--draft"] if info["crd_changed"] is not False else []
        url = sh("gh", "pr", "create", "--base", args.base_branch, "--head", args.branch,
                 "--title", title, "--body", message, *flags).strip()
        print(f"opened {url}")


if __name__ == "__main__":
    main()
