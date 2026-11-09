#!/usr/bin/env python3
"""Print the v* release tag that points at a commit, if any.

A commit pushed to main together with its release tag starts two "Validate and release" runs.
The tag run validates and publishes; the branch run would only repeat the validation. The
branch run's gate job calls this and skips validation when a tag already names the commit.
Tags pushed a little after the branch are caught by a short re-check.
"""

import os
import subprocess
import sys
import time


def tag_for(sha, ls_remote_output):
    """Return the first v* tag (sorted) whose commit is sha, following annotated tags."""
    direct, peeled = {}, {}
    for line in ls_remote_output.splitlines():
        parts = line.split("\t")
        if len(parts) != 2 or not parts[1].startswith("refs/tags/v"):
            continue
        obj, ref = parts
        name = ref[len("refs/tags/"):]
        if name.endswith("^{}"):
            peeled[name[:-3]] = obj
        else:
            direct[name] = obj
    for name in sorted(direct):
        # An annotated tag's own object is not the commit; its peeled line is.
        if peeled.get(name, direct[name]) == sha:
            return name
    return ""


def ls_remote():
    return subprocess.run(["git", "ls-remote", "--tags", "origin", "refs/tags/v*"],
                          check=True, capture_output=True, text=True).stdout


def main():
    sha = os.environ["SHA"]
    attempts = int(os.environ.get("ATTEMPTS", "3"))
    delay = float(os.environ.get("DELAY_SECONDS", "30"))
    tag = ""
    for attempt in range(attempts):
        tag = tag_for(sha, ls_remote())
        if tag or attempt == attempts - 1:
            break
        time.sleep(delay)
    out = os.environ.get("GITHUB_OUTPUT")
    if out:
        with open(out, "a", encoding="utf-8") as f:
            f.write(f"tag={tag}\n")
    print(f"release tag for {sha}: {tag or '(none)'}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
