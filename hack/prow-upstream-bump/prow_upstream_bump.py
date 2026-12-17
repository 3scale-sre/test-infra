#!/usr/bin/env python3
"""Follow upstream Prow: one pull request moves the suite, its utility images and label_sync.

1. The nine components pinned in manifests/prow/kustomization.yaml. Upstream (kubernetes-sigs/prow)
   publishes each as us-docker.pkg.dev/k8s-infra-prow/images/<component>:v<YYYYMMDD>-<sha9>, where
   <sha9> is the commit of that build. They run as one suite and are bumped together to the newest
   build that exists for *every* component; a build still being published is skipped, never half
   applied.
2. The decoration utility images (clonerefs, entrypoint, initupload, sidecar) in
   manifests/prow/common/configmaps/config.yaml. Upstream's own starter configmaps lag behind, so they
   follow the suite instead: same registry, same build tag, so decoration always matches the controller.
3. label_sync in manifests/prow/label-sync/task.yaml. Upstream no longer builds it with Prow; the
   newest gcr.io/k8s-staging-test-infra/label_sync build is used. It only runs from a CronJob, so a
   staging registry is accepted; the pin is by digest.

The pull request carries `automated/pipeline-image-bump`, which Tide merges unattended for
robot-authored pull requests in this repository once the required checks pass. Rollback is a revert
pull request (admin merge if Tide itself is down). ProwJobs are not used here, so the vendored
ProwJob CRD is not tracked.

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
CONFIG = "manifests/prow/common/configmaps/config.yaml"
TASK = "manifests/prow/label-sync/task.yaml"
UTILITY_IMAGES = ("clonerefs", "entrypoint", "initupload", "sidecar")
UTILITY = re.compile(r"(?P<head>^ {12}(?P<name>%s): )(?P<ref>\S+)$" % "|".join(UTILITY_IMAGES), re.M)
LABEL_SYNC_REPO = "gcr.io/k8s-staging-test-infra/label_sync"
LABEL_SYNC_TAG = re.compile(r"^v\d{8}-[0-9a-f]{10}$")
LABEL_SYNC = re.compile(r"(?P<head>^ +image: )(?P<ref>gcr\.io/\S+?@sha256:[0-9a-f]{64})$", re.M)
UPSTREAM = "kubernetes-sigs/prow"
LABEL = "automated/pipeline-image-bump"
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


def digest_of(repo, tag):
    """Manifest digest: the exact bytes the registry serves for the tag."""
    raw = skopeo("inspect", "--raw", "--retry-times", "3", f"docker://{repo}:{tag}")
    return "sha256:" + hashlib.sha256(raw).hexdigest()


def exists(repo, tag):
    try:
        digest_of(repo, tag)
    except subprocess.CalledProcessError:
        return False
    return True


def created_of(repo, tag):
    config = json.loads(skopeo("inspect", "--config", "--retry-times", "3", f"docker://{repo}:{tag}"))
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


def newest(repo, pattern, also=()):
    """Newest tag of `repo` matching `pattern` that also exists for every repo in `also`, with its time."""
    tags = [t for t in json.loads(skopeo("list-tags", "--retry-times", "3", f"docker://{repo}"))["Tags"]
            if pattern.match(t)]
    tags.sort(key=lambda t: t.split("-")[0], reverse=True)  # date prefix; same-day builds ordered by creation time
    complete = []
    for tag in tags[:WINDOW]:
        missing = [r for r in also if not exists(r, tag)]
        if missing:
            print(f"skip {tag}: not published for {', '.join(missing)}")
            continue
        complete.append((created_of(repo, tag), tag))
    if not complete:
        raise SystemExit(f"no usable build of {repo}")
    return max(complete)[::-1]


def choose(components, current_tag):
    """Newest build present for every component; the current tag when nothing newer exists."""
    repos = [f"{REGISTRY}/{c}" for c in components]
    tag, created = newest(repos[0], TAG, repos[1:])
    if tag == current_tag or created <= created_of(repos[0], current_tag):
        return current_tag
    return tag


def compare(old_tag, new_tag):
    """Upstream commits and deployment-relevant files between the two builds, for the reviewer."""
    old, new = (TAG.match(t).group(2) for t in (old_tag, new_tag))
    info = {"url": f"https://github.com/{UPSTREAM}/compare/{old}...{new}", "commits": None,
            "deploy_files": []}
    try:
        data = json.loads(sh("gh", "api", f"repos/{UPSTREAM}/compare/{old}...{new}"))
    except subprocess.CalledProcessError as error:
        info["error"] = (error.stderr or "").strip()[:300]
        return info
    info["commits"] = data["total_commits"]
    files = [f["filename"] for f in data.get("files", [])]
    info["deploy_files"] = [f for f in files if f.startswith(DEPLOY_PREFIX)]
    return info


def render(texts, pins, new_tag, digests, label_sync):
    """Desired contents of the three files. Pure: nothing is read or written here."""
    def replace(match):
        return f"{match.group('head')}{new_tag}{match.group('mid')}{digests[match.group('component')]}"
    out = dict(texts)
    out[KUSTOMIZATION] = ENTRY.sub(replace, texts[KUSTOMIZATION])
    assert {m.group("component") for m in ENTRY.finditer(out[KUSTOMIZATION])} == {p["component"] for p in pins}

    def utility(match):
        name = match.group("name")
        return f"{match.group('head')}{REGISTRY}/{name}:{new_tag}@{digests[name]}"
    out[CONFIG] = UTILITY.sub(utility, texts[CONFIG])
    if {m.group("name") for m in UTILITY.finditer(out[CONFIG])} != set(UTILITY_IMAGES):
        raise SystemExit(f"{CONFIG}: expected utility_images entries for {', '.join(UTILITY_IMAGES)}")
    out[TASK], count = LABEL_SYNC.subn(lambda m: f"{m.group('head')}{label_sync}", texts[TASK])
    if count != 1:
        raise SystemExit(f"{TASK}: expected exactly one pinned label_sync image, found {count}")
    return out


def body(pins, new_tag, digests, info, old_tag, old_utility, old_label_sync, label_sync):
    lines = [
        f"Moves the upstream Prow suite from `{old_tag}` to `{new_tag}` (`{UPSTREAM}`).",
        "",
        "| Component | Digest |", "| --- | --- |",
        *(f"| `{p['component']}` | `{p['digest'][:19]}…` → `{digests[p['component']][:19]}…` |" for p in pins),
        "",
        "Decoration utility images (`manifests/prow/common/configmaps/config.yaml`), moved to the same build:",
        *(f"- `{n}`: `{old_utility[n]}` → `{REGISTRY}/{n}:{new_tag}@{digests[n][:19]}…`" for n in UTILITY_IMAGES),
        "",
        "`label_sync` (`manifests/prow/label-sync/task.yaml`, runs only from a CronJob; staging registry accepted): "
        f"`{old_label_sync}` → `{label_sync}`" if old_label_sync != label_sync else
        "`label_sync`: unchanged.",
        "",
        f"Upstream comparison: {info['url']}"
        + (f" ({info['commits']} commits)" if info["commits"] is not None else
           "" if info["url"] == "no suite change" else f" — the compare API call failed: `{info.get('error', '')}`"),
    ]
    if info["deploy_files"]:
        lines += ["", "Upstream reference-deployment files that changed (`config/prow/cluster/`), check them against "
                  "`manifests/prow/`:", *(f"- `{f}`" for f in info["deploy_files"])]
    lines += [
        "", "Acceptance is the stack coming up healthy after Argo CD syncs `prow`, not a unit test:",
        "- `hook`, `tide`, `deck`, `crier`, `sinker`, `horologium`, `prow-controller-manager`, "
        "`status-reconciler`, `ghproxy` Ready, no restart loops;",
        "- a webhook delivered through the relay reaches `hook` (a comment on any 3scale-sre PR is acknowledged);",
        "- `tide` syncs its pools without errors;",
        "- the next `label-sync` CronJob run completes.",
        "", f"Merges unattended (`{LABEL}`) once the checks pass; `/hold` stops it.",
        "Rollback: a revert pull request (it only changes image tags and digests), merged with admin rights if Tide is down.",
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

    files = (KUSTOMIZATION, CONFIG, TASK)
    texts = {f: (args.source / f).read_text() for f in files}
    pins = read_pins(texts[KUSTOMIZATION])
    components = [p["component"] for p in pins]
    wanted = components + list(UTILITY_IMAGES)
    current = sorted({p["tag"] for p in pins})
    if len(current) != 1:
        print(f"note: components are on different builds today: {', '.join(current)}")
    old_tag = max(current, key=lambda t: TAG.match(t).group(1))
    old_utility = {m.group("name"): m.group("ref") for m in UTILITY.finditer(texts[CONFIG])}
    old_label_sync = LABEL_SYNC.search(texts[TASK])
    if not old_label_sync:
        raise SystemExit(f"{TASK}: no pinned label_sync image found")
    old_label_sync = old_label_sync.group("ref")

    if args.build_tag:
        if not TAG.match(args.build_tag):
            raise SystemExit(f"{args.build_tag} is not an upstream build tag")
        missing = [c for c in wanted if not exists(f"{REGISTRY}/{c}", args.build_tag)]
        if missing:
            raise SystemExit(f"{args.build_tag} is not published for {', '.join(missing)}")
        new_tag = args.build_tag
    else:
        new_tag = choose(wanted, old_tag)
    digests = {c: digest_of(f"{REGISTRY}/{c}", new_tag) for c in wanted}
    ls_tag, _ = newest(LABEL_SYNC_REPO, LABEL_SYNC_TAG)
    label_sync = f"{LABEL_SYNC_REPO}:{ls_tag}@{digest_of(LABEL_SYNC_REPO, ls_tag)}"
    out = render(texts, pins, new_tag, digests, label_sync)
    if out == texts and len(current) == 1:
        print(f"up to date: suite and utility images on {old_tag}, label_sync on {ls_tag}")
        return
    suite_moved = new_tag != old_tag or len(current) != 1
    info = compare(old_tag, new_tag) if suite_moved else {"url": "no suite change", "commits": None, "deploy_files": []}
    message = body(pins, new_tag, digests, info, old_tag, old_utility, old_label_sync, label_sync)
    title = (f"chore(prow): bump upstream Prow to {new_tag}" if suite_moved
             else "chore(prow): move Prow utility images and label_sync to upstream builds")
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
    for f in files:
        (args.source / f).write_text(out[f])
    sh(*git, "add", *files)
    sh(*git, "commit", "-m", f"{title}\n\n{message}")
    sh(*git, "push", "--force", "origin", f"{args.branch}:{args.branch}")
    existing = json.loads(sh("gh", "pr", "list", "--head", args.branch, "--base", args.base_branch,
                             "--state", "open", "--json", "number"))
    if existing:
        number = str(existing[0]["number"])
        sh("gh", "pr", "edit", number, "--title", title, "--body", message, "--add-label", LABEL)
        print(f"updated pull request #{number}")
    else:
        url = sh("gh", "pr", "create", "--base", args.base_branch, "--head", args.branch,
                 "--title", title, "--body", message, "--label", LABEL).strip()
        print(f"opened {url}")


if __name__ == "__main__":
    main()
