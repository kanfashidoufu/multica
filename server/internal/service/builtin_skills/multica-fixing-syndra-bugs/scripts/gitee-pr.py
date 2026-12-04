"""Deliver one reviewed commit using the current owner's selected mode."""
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
        if git(directory, "merge-base", tip, sha) != review["base_sha"]:
            raise Refused("The target would include changes outside this review; prepare a target-specific review.")
        before = tip
        if tip == review["base_sha"]:
            integrated = sha
        else:
            # Only a clean two-parent merge can reuse the existing review. Do
            # not check out the target, edit a conflict, or disturb another run.
            try:
                tree = git(directory, "merge-tree", "--write-tree", tip, sha)
            except subprocess.CalledProcessError:
                raise Refused("Cannot merge cleanly; target unchanged. Resolve and review a new candidate.") from None
            if not re.fullmatch("[0-9a-f]{40}", tree):
                raise Refused("Could not verify the clean merge tree")
            integrated = git(directory, "commit-tree", tree, "-p", tip, "-p", sha, "-m", "Merge reviewed "+payload["issue"]+" into "+target)
        git(directory, "merge-base", "--is-ancestor", before, integrated)
        check = broker(dict(payload, operation="check-direct", target_before=before, integrated=integrated))
        if check.get("state")!="check-direct" or check.get("head_sha")!=sha or check.get("merge_sha")!=integrated:
            raise Refused("No direct-merge authorization for the reviewed commit")
        ref = "refs/heads/"+target
        # The ancestor check makes this a fast-forward only; the exact lease
        # additionally refuses a concurrently moved or deleted target.
        git(directory, "push", "--no-follow-tags", "--recurse-submodules=no", "--force-with-lease="+ref+":"+before, "origin", integrated+":"+ref)
    try:
        result = broker(dict(payload,operation="verify-direct",target_before=before,integrated=integrated))
    except (Refused, OSError) as exc:
        raise Refused(f"Do not push again. {target} was updated or already contained {sha}; remote confirmation/recording is pending. Verify the remote tip and receipt: {exc}") from None
    if result.get("state")!="verify-direct" or result.get("merge_sha")!=integrated or result.get("head_sha")!=sha:
        raise Refused("Remote receipt unverified; inspect target before retrying")
    print(target+" "+integrated)


def run(args):
    if len(args) != 8 or args[0] not in ("ensure", "direct"):
        raise Refused("Use ensure|direct ISSUE DIR TARGET TASK_BRANCH SHA TITLE BODY_FILE")
    op, issue, directory, base, head, sha, title, body_file = args
    if not re.fullmatch(r"[A-Z][A-Z0-9]*-[1-9][0-9]*", issue) or not re.fullmatch("[0-9a-f]{40}", sha):
        raise Refused("Expected the issue key and reviewed commit SHA")
    origin = git(directory, "remote", "get-url", "--all", "origin")
    match = re.fullmatch(r"(?:git@gitee\.com:|ssh://git@gitee\.com/)([\w.-]+/[\w.-]+)", origin, re.ASCII)
    if not match or git(directory, "remote", "get-url", "--push", "--all", "origin") != origin:
        raise Refused("Expected one registered Gitee SSH origin for both fetch and push")
    repo = match[1].removesuffix(".git")
    for ref in (head,base):
        git(directory, "check-ref-format", "refs/heads/"+ref)
    if (head == base or not re.search(r"(^|[^A-Za-z0-9])"+re.escape(issue)+r"([^A-Za-z0-9]|$)",head,re.I)
            or git(directory,"symbolic-ref","--short","HEAD") != head
            or git(directory,"rev-parse","HEAD") != sha or git(directory,"status","--porcelain")):
        raise Refused("Use the clean, reviewed task branch")
    result=json.loads(subprocess.check_output(["multica","issue","syndra-branch",issue,"--repo",origin],text=True,timeout=30))
    review=result.get("code_review") or {}
    mode = "direct_merge" if op=="direct" else "request_pr"
    if not (review.get("action")==mode and review.get("target")==base and review.get("head")==head
            and review.get("sha")==sha and result.get("branch")!=head and review.get("branch")==result.get("branch")
            and review.get("branch_decision")==result.get("decision_comment_id")):
        raise Refused("No current owner request for this target and reviewed commit")
    git(directory,"fetch","--no-tags","origin","refs/heads/"+base)
    payload=dict(issue=issue,repo=repo,base=base,head=head,sha=sha,title=title,review_code=review["code"])
    if op=="direct":
        if base not in ("test",result["branch"]):
            raise Refused("Only the confirmed version branch or test may receive a direct merge")
        return direct_merge(directory, base, review, payload)
    ancestor=git(directory,"merge-base",sha,"FETCH_HEAD")
    if ancestor==sha:
        raise Refused("Target already contains this head; do not open an empty PR")
    if ancestor!=review.get("base_sha"):
        raise Refused("Target would include a different diff; prepare and review a target-specific candidate first")
    body=Path(body_file).read_text(encoding="utf8")
    payload["body"]=body
    permission=broker(dict(payload,operation="authorize"))
    if not (permission.get("authorized") is True and all(permission.get(k)==payload[k] for k in ("issue","base","head","sha","review_code"))):
        raise Refused("No live issue authorization; no branch was pushed")
    remote_head = git(directory,"ls-remote","--heads","origin","refs/heads/"+head)
    if remote_head and remote_head != sha+"\trefs/heads/"+head:
        raise Refused("This remote task branch already contains another commit; keep existing PRs intact and review a fresh task branch")
    if not remote_head:
        # Create-only CAS: an existing ref is never updated, including after a race.
        git(directory,"push","--no-follow-tags","--recurse-submodules=no","--force-with-lease=refs/heads/"+head+":","origin",sha+":refs/heads/"+head)
    result=broker(dict(payload,operation=op))
    if result["state"]!="open" or result["head_sha"]!=sha or not re.fullmatch(re.escape(f"https://gitee.com/{repo}/pulls/")+r"[1-9][0-9]*",result["url"]):
        raise Refused("Unexpected Gitee PR receipt")
    print(result["url"])


if __name__ == "__main__":
    try:
        run(sys.argv[1:])
    except Refused as exc:
        sys.exit(str(exc))
    except (OSError, subprocess.SubprocessError, ValueError, KeyError, TypeError, AttributeError):
        sys.exit("Could not verify PR or remote Git evidence. Check the existing PR before retrying; keep the pushed branch.")
