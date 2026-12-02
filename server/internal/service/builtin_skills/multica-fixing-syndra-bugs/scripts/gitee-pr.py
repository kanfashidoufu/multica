"""Create/check a Gitee PR through the assigned Multica issue run, not a personal token."""
import json
import os
import re
import subprocess
import sys
from pathlib import Path
from urllib import error, request


class Refused(Exception):
    pass


class NoRedirect(request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        raise Refused("Unexpected redirect; refusing to forward task authorization")


def broker(payload):
    port = int(os.environ.get("MULTICA_DAEMON_PORT", 0))
    if not 0 < port < 65536:
        raise Refused("Missing runtime daemon port")
    overlay = os.environ.get("MULTICA_TASK_ENV_FILE")
    if overlay:
        turn = json.loads(Path(overlay).read_text(encoding="utf8"))
        token = turn.get("env", {}).get("MULTICA_TOKEN") if turn.get("active") is True else None
    else:
        token = os.environ.get("MULTICA_TOKEN")
    if not isinstance(token, str) or not re.fullmatch(r"mat_[a-zA-Z0-9_-]+", token):
        raise Refused("Requires the active issue task; do not supply a personal credential")
    req = request.Request(f"http://127.0.0.1:{port}/repo/syndra-gitee-pr", data=json.dumps(payload).encode(),
                          headers={"Authorization": "Bearer "+token, "Content-Type": "application/json"})
    try:
        with request.build_opener(request.ProxyHandler({}), NoRedirect).open(req, timeout=70) as response:
            return json.load(response)
    except error.HTTPError as exc:
        if exc.code == 404:
            raise Refused("This runtime daemon lacks the Gitee PR capability; update the runtime daemon as well as the Multica server.") from None
        detail = exc.read(512).decode("utf8", errors="replace").strip()
        raise Refused(f"PR service HTTP {exc.code}: {detail}. Check before retrying.") from None


def git(directory, *args):
    env = {k: v for k, v in os.environ.items() if k not in ("MULTICA_TOKEN", "MULTICA_TASK_ENV_FILE")}
    env.update(GIT_ALLOW_PROTOCOL="ssh", GIT_TERMINAL_PROMPT="0")
    return subprocess.check_output(["git", "-C", directory, *args], env=env, text=True, timeout=45).strip()


def run(args):
    if len(args) not in (6, 7, 8):
        raise Refused("ensure|ensure-test ISSUE DIR BASE HEAD SHA TITLE BODY_FILE | check-test ISSUE DIR test HEAD SHA PR_URL | proof ISSUE DIR BASE PR_URL SHA")
    op, issue, directory, base, selector, sha, *details = args
    if not re.fullmatch(r"[A-Z][A-Z0-9]*-[1-9][0-9]*", issue) or not re.fullmatch("[0-9a-f]{40}", sha):
        raise Refused("Expected the issue key and full tested commit SHA")
    origin = git(directory, "remote", "get-url", "origin")
    match = re.fullmatch(r"(?:git@gitee\.com:|ssh://git@gitee\.com/)([\w.-]+/[\w.-]+)", origin, re.ASCII)
    if not match:
        raise Refused("Expected a registered gitee.com SSH origin")
    repo = match[1].removesuffix(".git")
    git(directory, "check-ref-format", "refs/heads/" + base)
    payload = dict(issue=issue, operation=op, repo=repo, base=base, sha=sha)
    if op in ("ensure", "ensure-test") and len(details) == 2:
        if op == "ensure-test" and base != "test":
            raise Refused("Expected test as the promotion target")
        git(directory, "check-ref-format", "refs/heads/" + selector)
        if selector == base or git(directory, "rev-parse", "HEAD") != sha:
            raise Refused("Expected a separate validated fix branch at the tested SHA")
        git(directory, "fetch", "--no-tags", "origin", "refs/heads/"+base)
        if git(directory, "merge-base", sha, "FETCH_HEAD") == sha:
            raise Refused("Remote version already contains the tested head; don't open an empty PR. Verify CI independently.")
        result = broker(dict(payload, head=selector, title=details[0], body=Path(details[1]).read_text(encoding="utf8")))
        if result["state"] != "open" or result["head_sha"] != sha or not re.fullmatch(re.escape(f"https://gitee.com/{repo}/pulls/")+r"[1-9][0-9]*", result["url"]):
            raise Refused("Unexpected PR creation receipt")
        print(result["url"])
    elif op == "check-test" and len(details) == 1 and base == "test":
        match = re.fullmatch(re.escape(f"https://gitee.com/{repo}/pulls/")+r"([1-9][0-9]*)", details[0])
        if not match:
            raise Refused("PR URL does not belong to the checkout")
        result = broker(dict(payload, number=int(match[1]), head=selector))
        if result["url"] != details[0] or result["state"] != "open" or result["head_sha"] != sha:
            raise Refused("Open PR or tested head changed")
        print(result["url"])
    elif op == "proof" and not details:
        match = re.fullmatch(re.escape(f"https://gitee.com/{repo}/pulls/")+r"([1-9][0-9]*)", selector)
        if not match:
            raise Refused("PR URL does not belong to the checkout")
        result = broker(dict(payload, number=int(match[1])))
        if result["url"] != selector or result["state"] != "merged" or result["head_sha"] != sha:
            raise Refused("No proof of merge for this head")
        git(directory, "fetch", "--no-tags", "origin", "refs/heads/"+base)
        tip = git(directory, "rev-parse", "FETCH_HEAD^{commit}")
        proof = result.get("merge_sha") or sha
        if not re.fullmatch("[0-9a-f]{40}", proof) or git(directory, "merge-base", proof, tip) != proof:
            raise Refused("Merge commit or tested head not verified on the remote version (including unproven squash)")
        print(f"delivery=merged\nversion_branch={base}\nversion_tip={tip}\nvalidated_head={sha}\ncontained_commit={proof}\npr_url={selector}")
    else:
        raise Refused("Invalid Gitee PR operation")


if __name__ == "__main__":
    try:
        run(sys.argv[1:])
    except Refused as exc:
        sys.exit(str(exc))
    except (OSError, subprocess.SubprocessError, ValueError, KeyError, TypeError, AttributeError):
        sys.exit("Could not verify PR or remote Git evidence. Check the existing PR before retrying; keep the pushed branch.")
