"""Exercise the delivery helper against a local bare remote; no provider credentials."""
import os
import runpy
import subprocess
import sys
import tempfile
from pathlib import Path

helper = runpy.run_path(sys.argv[1])
deliver = helper["direct_merge"]
ref = "refs/heads/test"


def git(repo, *args):
    return subprocess.check_output(["git", "-C", repo, *args], text=True,
                                   stderr=subprocess.PIPE).strip()


def scenario(mode):
    with tempfile.TemporaryDirectory() as tmp:
        path = Path(tmp)
        for repo, args in [("origin", ["--bare"]), ("work", ["-b", "fix"])]:
            git(path, "init", *args, repo)
        remote, checkout = path / "origin", path / "work"
        git(checkout, "config", "user.name", "fixture")
        git(checkout, "config", "user.email", "test@example.invalid")
        git(checkout, "remote", "add", "origin", str(remote))
        def commit(file, value):
            (checkout / file).write_text(value)
            git(checkout, "add", file)
            git(checkout, "commit", "-m", value)
            return git(checkout, "rev-parse", "HEAD")
        base = commit("base", "start")
        sha = commit("fix", "reviewed")
        git(checkout, "checkout", "-b", "target", base)
        tip = base if mode in ("ff", "lost-receipt") else commit("fix" if mode=="conflict" else "other", "other bug")
        git(checkout, "push", "origin", tip+":"+ref)
        newer = commit("late", "concurrent push")
        git(checkout, "checkout", "fix")
        calls = []
        def broker(req):
            calls.append(req["operation"])
            assert req["target_before"] == tip or mode == "lost-receipt"
            if mode=="protected" or (mode=="lost-receipt" and len(calls)==2):
                raise helper["Refused"]("fixture refusal")
            if mode=="race" and req["operation"]=="check-direct":
                git(checkout, "push", "origin", newer+":"+ref)
            return dict(state=req["operation"],head_sha=sha,merge_sha=req["integrated"])
        deliver.__globals__.update(git=git,broker=broker)
        def attempt():
            git(checkout, "fetch", "origin", ref)
            deliver(checkout, "test", {"base_sha":base}, {"sha":sha,"issue":"QTB-2230"})
        try:
            attempt()
        except (helper["Refused"],subprocess.CalledProcessError):
            assert mode in ("protected","conflict","race","lost-receipt"), mode
        else:
            assert mode in ("ff","clean"), mode
        actual = git(remote, "rev-parse", ref)
        if mode=="clean":
            assert git(remote,"show","-s","--format=%P",actual)==tip+" "+sha
            assert git(remote,"show",actual+":other")=="other bug"
            assert git(remote,"show",actual+":fix")=="reviewed"
        if mode=="lost-receipt":
            attempt()
            assert calls==["check-direct","verify-direct","verify-direct"]
        if mode!="clean":
            assert actual==({"race":newer,"ff":sha,"lost-receipt":sha}.get(mode,tip)),mode
        assert git(checkout,"rev-parse","HEAD")==sha and not git(checkout,"status","--porcelain")


if __name__ == "__main__":
    os.environ.update(GIT_CONFIG_NOSYSTEM="1",GIT_CONFIG_GLOBAL=os.devnull,GIT_ALLOW_PROTOCOL="file")
    for name in ("ff","clean","race","conflict","protected","lost-receipt"):
        scenario(name)
