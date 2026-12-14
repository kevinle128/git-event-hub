#!/usr/bin/env python3
"""Give every project of a GitLab group a webhook that points at the hub.

The script is idempotent. It lists the projects of the group (subgroups
included) and, for each one, creates the hook to the hub URL or updates it
when its events differ. A project whose hook already matches is left alone, so
a second run changes nothing, and a new repository gets its hook by a re-run.

It plans first and writes only with --apply. A dry run makes read calls only.

The GitLab token and the hook secret come from environment variables. The
script reads the names from --token-env and --secret-env and never prints a
value. Run it through `omb secrets run` so the values never reach a shell.

GitLab does not return the secret token of a hook, so the script cannot tell
whether it changed. Pass --rotate-secret to write the secret again.

Example:
  omb secrets run -- python3 scripts/gitlab-project-hooks.py \
    --gitlab-url https://gitlab.example.com --group vtc/nt \
    --hook-url https://hub.example.com/git-event-hub/hooks/gitlab [--apply]
"""
import argparse
import json
import os
import sys
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass

# Events the hub understands. A push hook is not wanted: the hub drops it.
EVENTS = {
    "merge_requests_events": True,
    "pipeline_events": True,
    "note_events": True,
    "push_events": False,
    "enable_ssl_verification": True,
}


@dataclass
class Action:
    project_id: int
    path: str
    action: str  # create | update | none
    hook_id: int = 0


def payload(hook_url, secret):
    body = {"url": hook_url, **EVENTS}
    if secret:
        body["token"] = secret
    return body


def _matches(hook):
    return all(bool(hook.get(k)) == v for k, v in EVENTS.items())


def plan(projects, hooks_by_project, hook_url, rotate_secret=False):
    """Decide what each project needs. It does no I/O."""
    actions = []
    for p in projects:
        mine = [h for h in hooks_by_project.get(p["id"], []) if h.get("url") == hook_url]
        path = p["path_with_namespace"]
        if not mine:
            actions.append(Action(p["id"], path, "create"))
        elif rotate_secret or not _matches(mine[0]):
            actions.append(Action(p["id"], path, "update", mine[0]["id"]))
        else:
            actions.append(Action(p["id"], path, "none", mine[0]["id"]))
    return actions


def print_plan(actions, applied):
    for a in actions:
        print(f"{a.action:6} {a.path}")
    changes = sum(1 for a in actions if a.action != "none")
    mode = "applied" if applied else "dry run, nothing written; pass --apply to write"
    print(f"{changes} change(s) of {len(actions)} project(s) ({mode})")


class GitLab:
    def __init__(self, base, token):
        self.base = base.rstrip("/") + "/api/v4"
        self.token = token

    def call(self, method, path, body=None):
        data = json.dumps(body).encode() if body is not None else None
        req = urllib.request.Request(self.base + path, data=data, method=method)
        req.add_header("PRIVATE-TOKEN", self.token)
        if data:
            req.add_header("Content-Type", "application/json")
        try:
            with urllib.request.urlopen(req, timeout=30) as resp:
                raw = resp.read()
                return (json.loads(raw) if raw else None), resp.headers
        except urllib.error.HTTPError as e:
            # Report the status only: the body may echo a request value.
            raise SystemExit(f"GitLab answered {e.code} for {method} {path}") from None

    def pages(self, path):
        sep = "&" if "?" in path else "?"
        page = 1
        while page:
            items, headers = self.call("GET", f"{path}{sep}per_page=100&page={page}")
            yield from items
            nxt = headers.get("X-Next-Page", "")
            page = int(nxt) if nxt else 0


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--gitlab-url", required=True, help="base URL of GitLab")
    ap.add_argument("--group", required=True, help="group path or id, for example vtc/nt")
    ap.add_argument("--hook-url", required=True, help="public URL of the hub hook (.../hooks/gitlab)")
    ap.add_argument("--token-env", default="GITLAB_ADMIN_TOKEN", help="variable that holds the GitLab token")
    ap.add_argument("--secret-env", default="GITLAB_WEBHOOK_TOKEN", help="variable that holds the hook secret")
    ap.add_argument("--rotate-secret", action="store_true", help="write the secret again on existing hooks")
    ap.add_argument("--apply", action="store_true", help="write the changes (default is a dry run)")
    args = ap.parse_args(argv)

    token = os.environ.get(args.token_env, "").strip()
    secret = os.environ.get(args.secret_env, "").strip()
    if not token:
        sys.exit(f"{args.token_env} is empty")
    if not secret:
        sys.exit(f"{args.secret_env} is empty")
    if "," in secret:
        # The hub accepts a comma-separated list during a rotation; a project hook holds one token.
        sys.exit(f"{args.secret_env} holds several comma-separated tokens; pass a single-token variable")

    gl = GitLab(args.gitlab_url, token)
    group = urllib.parse.quote(args.group, safe="")
    projects = list(gl.pages(f"/groups/{group}/projects?include_subgroups=true&with_shared=false&archived=false&simple=true"))
    hooks = {p["id"]: list(gl.pages(f"/projects/{p['id']}/hooks")) for p in projects}
    actions = plan(projects, hooks, args.hook_url, args.rotate_secret)
    if args.apply:
        body = payload(args.hook_url, secret)
        for a in actions:
            if a.action == "create":
                gl.call("POST", f"/projects/{a.project_id}/hooks", body)
            elif a.action == "update":
                gl.call("PUT", f"/projects/{a.project_id}/hooks/{a.hook_id}", body)
    print_plan(actions, args.apply)


if __name__ == "__main__":
    main()
