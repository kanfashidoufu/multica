"""Deliver a local fix commit to Gitee via PR or direct merge."""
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


def direct_merge(directory, target, review, payload):
    sha = payload["sha"]
    tip = git(directory, "rev-parse", "FETCH_HEAD^{commit}")
    if git(directory, "merge-base", tip, sha) == sha:
        # Recover a lost acknowledgement without writing the target a second time.
        before = tip if tip == sha else git(directory, "rev-parse", tip+"^1")
        integrated = tip
    else:
        before = tip
        if git(directory, "merge-base", tip, sha) == tip:
            integrated = sha
        else:
            # Clean two-parent merge preserves concurrent commits on the target branch.
            try:
                tree = git(directory, "merge-tree", "--write-tree", tip, sha)
            except subprocess.CalledProcessError:
                raise Refused("Cannot merge cleanly; target unchanged. Resolve the conflict locally before retrying.") from None
            if not re.fullmatch("[0-9a-f]{40}", tree):
                raise Refused("Could not verify the clean merge tree")
            integrated = git(directory, "commit-tree", tree, "-p", tip, "-p", sha, "-m", "Merge "+payload["issue"]+" into "+target)
        git(directory, "merge-base", "--is-ancestor", before, integrated)
        check = broker(dict(payload, operation="check-direct", target_before=before, integrated=integrated))
        if check.get("state") != "check-direct" or check.get("head_sha") != sha or check.get("merge_sha") != integrated:
            raise Refused("Direct-merge check failed on Gitee")
        ref = "refs/heads/"+target
        # Fast-forward / merge with exact lease so concurrent pushes on target are never overwritten.
        git(directory, "push", "--no-follow-tags", "--recurse-submodules=no", "--force-with-lease="+ref+":"+before, "origin", integrated+":"+ref)
    try:
        result = broker(dict(payload, operation="verify-direct", target_before=before, integrated=integrated))
    except (Refused, OSError) as exc:
        raise Refused(f"Do not push again. {target} was updated or already contained {sha}; remote confirmation/recording is pending. Verify the remote tip and receipt: {exc}") from None
    if result.get("state") != "verify-direct" or result.get("merge_sha") != integrated or result.get("head_sha") != sha:
        raise Refused("Remote receipt unverified; inspect target before retrying")
    print(target+" "+integrated)


def read_review_code(issue, origin):
    try:
        raw = subprocess.check_output(["multica", "issue", "syndra-branch", issue, "--repo", origin], text=True, timeout=30)
        review = json.loads(raw).get("code_review") or {}
        if isinstance(review.get("code"), str) and review["code"]:
            return review, review["code"]
    except (OSError, subprocess.SubprocessError, ValueError, TypeError):
        pass
    return {}, "direct"


def run(args):
    if len(args) != 8 or args[0] not in ("ensure", "direct"):
        raise Refused("Use ensure|direct ISSUE DIR TARGET BRANCH SHA TITLE BODY_FILE")
    op, issue, directory, base, head, sha, title, body_file = args
    if not re.fullmatch(r"[A-Z][A-Z0-9]*-[1-9][0-9]*", issue) or not re.fullmatch("[0-9a-f]{40}", sha):
        raise Refused("Expected the issue key and commit SHA")
    origin = git(directory, "remote", "get-url", "--all", "origin")
    match = re.fullmatch(r"(?:git@gitee\.com:|ssh://git@gitee\.com/)([\w.-]+/[\w.-]+)", origin, re.ASCII)
    if not match or git(directory, "remote", "get-url", "--push", "--all", "origin") != origin:
        raise Refused("Expected one registered Gitee SSH origin for both fetch and push")
    repo = match[1].removesuffix(".git")
    for ref in (head, base):
        git(directory, "check-ref-format", "refs/heads/"+ref)
    if (head == base or git(directory, "symbolic-ref", "--short", "HEAD") != head
            or git(directory, "rev-parse", "HEAD") != sha or git(directory, "status", "--porcelain")):
        raise Refused("Use the clean, committed source branch matching SHA")
    review, review_code = read_review_code(issue, origin)
    git(directory, "fetch", "--no-tags", "origin", "refs/heads/"+base)
    payload = dict(issue=issue, repo=repo, base=base, head=head, sha=sha, title=title, review_code=review_code)
    if op == "direct":
        return direct_merge(directory, base, review, payload)
    ancestor = git(directory, "merge-base", sha, "FETCH_HEAD")
    if ancestor == sha:
        raise Refused("Target already contains this commit; nothing new to open in a PR")
    body = Path(body_file).read_text(encoding="utf8")
    payload["body"] = body
    permission = broker(dict(payload, operation="authorize"))
    if not (permission.get("authorized") is True and all(permission.get(k) == payload[k] for k in ("issue", "base", "head", "sha"))):
        raise Refused("No active issue task authorization; no branch was pushed")
    remote_head = git(directory, "ls-remote", "--heads", "origin", "refs/heads/"+head)
    if not remote_head:
        git(directory, "push", "--no-follow-tags", "--recurse-submodules=no", "--force-with-lease=refs/heads/"+head+":", "origin", sha+":refs/heads/"+head)
    elif remote_head != sha+"\trefs/heads/"+head:
        old_sha = remote_head.split("\t", 1)[0]
        git(directory, "push", "--no-follow-tags", "--recurse-submodules=no", "--force-with-lease=refs/heads/"+head+":"+old_sha, "origin", sha+":refs/heads/"+head)
    result = broker(dict(payload, operation=op))
    if result["state"] != "open" or result["head_sha"] != sha or not re.fullmatch(re.escape(f"https://gitee.com/{repo}/pulls/")+r"[1-9][0-9]*", result["url"]):
        raise Refused("Unexpected Gitee PR receipt")
    print(result["url"])


if __name__ == "__main__":
    try:
        run(sys.argv[1:])
    except Refused as exc:
        sys.exit(str(exc))
    except (OSError, subprocess.SubprocessError, ValueError, KeyError, TypeError, AttributeError):
        sys.exit("Could not verify PR or remote Git evidence. Check the existing PR before retrying; keep the pushed branch.")
