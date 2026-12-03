"""Submit the team's validated report for this clean, committed repair snapshot."""
import json
import hashlib
import os
import re
import subprocess
import sys
import tempfile
from pathlib import Path


def checkpoint(repo, issue, origin, head, sha, base, restore=False):
    if not re.fullmatch("[0-9a-f]{40}", sha) or not re.fullmatch("[0-9a-f]{40}", base):
        raise ValueError("Invalid checkpoint commits")
    def git(*args):
        return subprocess.check_output(["git","-C",str(repo),*args],text=True).strip()
    ident = hashlib.sha256(json.dumps([os.environ.get("MULTICA_SERVER_URL",""),issue,origin,head,base,sha]).encode()).hexdigest()
    state = Path(os.environ.get("XDG_STATE_HOME") or Path.home()/".local"/"state").resolve()/"multica"/"syndra-review"
    if repo == state or repo in state.parents:
        raise ValueError("Private repair storage must be outside the checkout")
    state.mkdir(mode=0o700, parents=True, exist_ok=True)
    if state.stat().st_mode & 0o077:
        raise ValueError("Repair checkpoint directory must be private to the runtime service user")
    bundle = state/(ident+".bundle")
    ref = "refs/heads/"+head
    git("check-ref-format",ref)
    def verify(path):
        git("bundle","verify",str(path))
        if git("bundle","list-heads",str(path)) != sha+" "+ref:
            raise ValueError("Checkpoint does not match the reviewed branch and commit")
    if not bundle.exists() and not restore:
        with tempfile.TemporaryDirectory(dir=state) as staging:
            pending=Path(staging)/"patch.bundle"
            git("bundle","create",str(pending),ref,"^"+base)
            pending.chmod(0o600)
            verify(pending)
            os.replace(pending,bundle)
    else:
        verify(bundle)
    if restore:
        if git("status","--porcelain"):
            raise ValueError("Restore only into a clean isolated SSH worktree")
        subprocess.run(["git","-C",str(repo),"fetch","--no-tags",str(bundle),ref],
                       env=dict(os.environ,GIT_ALLOW_PROTOCOL="file"),check=True)
        if git("rev-parse","FETCH_HEAD^{commit}") != sha:
            raise ValueError("Unexpected restored head")
        git("switch","--create",head,sha)


def run(args):
    if args and args[0]=="restore":
        _,issue,directory,head,sha,base=args
        repo=Path(directory).resolve()
        origin=subprocess.check_output(["git","-C",str(repo),"remote","get-url","origin"],text=True).strip()
        checkpoint(repo,issue,origin,head,sha,base,restore=True)
        return
    issue, checkout, base, skill, artifacts, summary, *previous = args
    if len(previous)>1 or (previous and not re.fullmatch("[0-9a-f]{12}",previous[0])):
        raise ValueError("Invalid superseded review code")
    repo = Path(checkout).resolve()
    skill = Path(skill).resolve()
    artifacts = Path(artifacts).resolve()
    tmp = Path(tempfile.gettempdir()).resolve()
    if repo == skill or repo in skill.parents or repo in artifacts.parents or tmp not in artifacts.parents:
        raise ValueError("Use an installed review skill and its external temporary artifacts")
    def git(*args):
        return subprocess.check_output(["git", "-C", str(repo), *args], text=True).strip()
    meta = json.loads((artifacts / "manifest.json").read_text())
    sha = git("rev-parse", "HEAD")
    head = git("symbolic-ref", "--short", "HEAD")
    origin = git("remote", "get-url", "origin")
    if (not re.fullmatch("[0-9a-f]{40}", base) or base == sha or git("status", "--porcelain") or
            Path(meta["repo"]).resolve() != repo or meta["scope"] != "range" or
            meta["base_commit"] != base or meta["head"] != sha or meta["target"] != {"kind":"commit","ref":sha} or
            meta["skill"]["name"] != "qtb-local-code-review" or not meta["reviewable_files"] or
            meta["skill"]["version"] != (skill / "VERSION").read_text().strip()):
        raise ValueError("Review evidence is incomplete or belongs to a different candidate")
    report = artifacts / "report.md"
    subprocess.run([sys.executable, str(skill/"scripts"/"validate_report.py"), "--report", str(report),
                    "--manifest", str(artifacts/"manifest.json")], check=True)
    checkpoint(repo,issue,origin,head,sha,base)
    payload = dict(head=head,sha=sha,base_sha=base,report=report.read_text(),summary=Path(summary).read_text().strip(),
                   skill_version=meta["skill"]["version"],reviewable_files=len(meta["reviewable_files"]),
                   supersedes=previous[0] if previous else "")
    with tempfile.NamedTemporaryFile("w", encoding="utf-8", suffix=".json") as receipt:
        json.dump(payload,receipt,ensure_ascii=False)
        receipt.flush()
        subprocess.run(["multica","issue","syndra-branch",issue,"--repo",origin,"--code-review",receipt.name],check=True)


if __name__ == "__main__":
    try:
        run(sys.argv[1:])
    except (ValueError,KeyError,OSError,subprocess.SubprocessError) as e:
        sys.exit(f"Could not register code review: {e}")
