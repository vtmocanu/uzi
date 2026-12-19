#!/usr/bin/env python3
"""Hint which check attempt a bot inline finding belongs to.

  attribute.py <sample-dir> <git-checkout>

Prints TSV, one row per top-level bot inline comment:

  pr  bot  path:line  comment_commit  attempt  checked_head  lineage  file_drift  coverage  hint

Revision evidence governs. An attempt is a candidate only when its checked head
is the commented commit or an ancestor of it; among candidates the latest one
wins, whatever its outcome, so a newer failed attempt is never skipped for an
older completed one. Timestamps only shortlist: with no ancestry proof the row
says `lineage-unknown` and names the attempts that preceded the comment. A
proven attempt that ended after the comment is still used, and lineage says so.

hint is a starting point for a human read, never a score:
  none              no attempt is ancestry-proven and none preceded the finding
  no-verdict        the governing attempt produced no verdict
  lineage-unknown   ancestry between checked head and commented commit unproven
  edited            the comment was edited after posting; its text has no single revision
  diff-failed       git could not compare the two revisions
  changed-after-check   the file changed between checked head and commented commit
  same-file         file identical at checked head and commented commit; says nothing
                    about whether the change introduced the defect: read base and head
Read-only.
"""
import glob
import json
import os
import subprocess
import sys


def load(path):
    with open(path, encoding="utf-8") as fh:
        return json.load(fh)


def git(repo, *args):
    return subprocess.run(["git", "-C", repo, *args], capture_output=True, text=True, check=False)


def has_commit(repo, sha):
    return bool(sha) and git(repo, "cat-file", "-e", f"{sha}^{{commit}}").returncode == 0


def is_ancestor(repo, older, newer):
    """True/False when git can decide, None when a commit is missing."""
    if not (has_commit(repo, older) and has_commit(repo, newer)):
        return None
    if older == newer:
        return True
    rc = git(repo, "merge-base", "--is-ancestor", older, newer).returncode
    return True if rc == 0 else False if rc == 1 else None


def drift(repo, a, b, path):
    res = git(repo, "diff", "--numstat", a, b, "--", path)
    if res.returncode != 0:
        return "diff-failed"
    out = res.stdout.split()
    return "same" if not out else f"+{out[0]}/-{out[1]}"


def attempts(pr_dir):
    """Every check attempt recorded for the PR's runs, oldest first."""
    rows = []
    for path in glob.glob(os.path.join(pr_dir, "run-*.json")):
        run = load(path)
        code = run.get("code") or {}
        if not code.get("head_commit"):
            continue
        at = code.get("finalized_at") or code.get("interrupted_at") or run.get("finished_at") or run.get("created_at") or ""
        rows.append({"at": at, "run": run["id"][:8], "code": code})
    return sorted(rows, key=lambda r: r["at"])


def attribute_comment(repo, comment, tries):
    """Return (attempt, checked_head, lineage, file_drift, coverage, hint)."""
    sha = comment.get("original_commit") or comment.get("commit")
    proven = [t for t in tries if is_ancestor(repo, t["code"]["head_commit"], sha)]
    if not proven:
        before = [t for t in tries if t["at"] and t["at"] <= comment["created_at"]]
        if not before:
            return "-", "-", "-", "-", "-", "none"
        names = ",".join(f"{t['run']}:{t['code'].get('outcome')}" for t in before)
        return names, "-", "unknown", "-", "-", "lineage-unknown"
    chosen = proven[-1]
    code = chosen["code"]
    head = code["head_commit"]
    # A check that ended after the bot posted still examined that revision.
    lineage = "ancestor" if chosen["at"] <= comment["created_at"] else "ancestor, check ended after the comment"
    if code.get("outcome") != "completed":
        return chosen["run"], head[:9], lineage, "-", "-", f"no-verdict ({code.get('reason_class')})"
    cov = next((e.get("status") for e in (code.get("coverage") or {}).get("entries") or []
                if e.get("path") == comment["path"]), "no changed-path entry")
    if comment.get("updated_at") and comment["updated_at"] != comment["created_at"]:
        return chosen["run"], head[:9], lineage, "-", cov, "edited"
    dr = drift(repo, head, sha, comment["path"])
    if dr == "diff-failed":
        hint = "diff-failed"
    elif dr == "same":
        hint = "same-file"
    else:
        hint = "changed-after-check"
    return chosen["run"], head[:9], lineage, dr, cov, hint


def rows(root, repo):
    for d in sorted(glob.glob(os.path.join(root, "pr-*"))):
        inline = os.path.join(d, "bot-inline.json")
        if not os.path.exists(inline):
            continue
        tries = attempts(d)
        for c in load(inline):
            if c.get("in_reply_to_id"):
                continue
            sha = c.get("original_commit") or c.get("commit")
            yield [os.path.basename(d)[3:], c["user"].split("[")[0],
                   f"{c['path']}:{c.get('original_line') or c.get('line')}", str(sha)[:9],
                   *attribute_comment(repo, c, tries)]


def main():
    for row in rows(sys.argv[1], sys.argv[2]):
        print("\t".join(row))


if __name__ == "__main__":
    main()
