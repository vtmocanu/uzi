#!/usr/bin/env python3
"""Fixture tests for the retrospective scripts. All fixtures are synthetic.

  python3 -I scripts/test_retro.py

The normalized output drives the comparison denominator, so each test pins
that a finding survives extraction or that its loss is flagged.
"""
import json
import os
import subprocess
import sys
import tempfile
import unittest

# Every git call here and in attribute.py ignores host and system git config.
os.environ.update(GIT_CONFIG_GLOBAL="/dev/null", GIT_CONFIG_SYSTEM="/dev/null")
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import attribute  # noqa: E402
import normalize  # noqa: E402

QODO_HEADER = "<h3>Code Review by Qodo</h3>\n<code>🐞 Bugs ({bugs})</code> <code>📘 Rule violations ({rules})</code>\n"


def qodo_item(n, title, resolved=False):
    shown = f"<s>{title}</s> <code>✓ Resolved</code>" if resolved else title
    return (f"<details>\n<summary>  {n}.  {shown} <code>Bug</code></summary>\n"
            f"> <details open>\n><summary>Description</summary>\n><pre>\n>Detail of {title} long enough to read.\n></pre>\n></details>\n</details>\n")


def write(d, name, value):
    with open(os.path.join(d, name), "w", encoding="utf-8") as fh:
        json.dump(value, fh)


def pr_dir(root, number=7, **files):
    d = os.path.join(root, f"pr-{number}")
    os.makedirs(d)
    write(d, "pr.json", files.pop("pr", {"number": number, "title": "t", "state": "closed", "user": "u", "merged_at": None,
                                         "base": "b" * 40, "head": "h" * 40, "additions": 1, "deletions": 0, "changed_files": 1}))
    for name, value in files.items():
        write(d, name.replace("_", "-") + ".json", value)
    return d


class NormalizeTest(unittest.TestCase):
    def render(self, **files):
        with tempfile.TemporaryDirectory() as root:
            return "\n".join(normalize.render(pr_dir(root, **files)))

    def qodo(self, body):
        return self.render(bot_issue_comments=[{"id": 1, "user": "qodo-x[bot]", "created_at": "2026-01-01T00:00:00Z", "body": body}])

    def test_qodo_open_and_resolved_counts(self):
        body = QODO_HEADER.format(bugs=1, rules=0) + qodo_item(1, "Open defect") + qodo_item(2, "Fixed defect", resolved=True)
        text = self.qodo(body)
        self.assertIn("Q1 [open] Open defect", text)
        self.assertIn("Q2 [resolved]", text)
        self.assertIn("Detail of Open defect", text)
        self.assertNotIn("PARSER MISS", text)

    def test_qodo_changed_item_layout_is_flagged(self):
        body = QODO_HEADER.format(bugs=2, rules=0) + "<details><summary><b>Open defect</b></summary>text</details>" * 2
        self.assertIn("PARSER MISS: header declares 2 open findings, parsed 0", self.qodo(body))

    def test_qodo_unrecognized_comment_is_flagged(self):
        self.assertIn("PARSER MISS: unrecognized layout", self.qodo("<h3>Findings by Qodo</h3> something new"))

    def test_coderabbit_finding_behind_template_boundary_is_flagged(self):
        body = "<details><summary>Finding</summary>" + "A real defect described at length. " * 12 + "</details>"
        text = self.render(bot_inline=[{"id": 5, "user": "coderabbitai[bot]", "path": "a.go", "line": 3, "original_line": 3,
                                        "commit": "c" * 40, "original_commit": "c" * 40, "created_at": "2026-01-01T00:00:00Z",
                                        "updated_at": "2026-01-01T00:00:00Z", "in_reply_to_id": None, "body": body}])
        self.assertIn("PARSER MISS: the template boundary left almost nothing", text)

    def test_content_behind_a_boundary_is_marked_cut(self):
        body = "A long enough introduction that reads like a complete finding on its own.\n<details>\nThe actual defect is described only in here.\n</details>"
        text = self.render(bot_inline=[{"id": 5, "user": "b[bot]", "path": "f", "line": 1, "original_line": 1, "commit": "a" * 40,
                                        "original_commit": "a" * 40, "created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-01T00:00:00Z",
                                        "in_reply_to_id": None, "body": body}])
        self.assertIn("A long enough introduction", text)
        self.assertRegex(text, r"\[CUT: \d+ more chars")

    def test_qodo_count_and_item_layout_both_changed_is_flagged(self):
        self.assertIn("PARSER MISS", self.qodo("<h3>Code Review by Qodo</h3>\n<b>Bugs: 2</b>\n<h4>First defect</h4>text\n<h4>Second defect</h4>text"))

    def test_qodo_zero_findings_is_not_a_parser_miss(self):
        self.assertNotIn("PARSER MISS", self.qodo(QODO_HEADER.format(bugs=0, rules=0)))

    def test_other_bot_pr_comment_with_a_finding_is_shown(self):
        text = self.render(bot_issue_comments=[{"id": 2, "user": "other[bot]", "created_at": "2026-01-01T00:00:00Z",
                                                "body": "The retry loop never resets its counter, so the second failure aborts."}])
        self.assertIn("UNRECOGNIZED", text)
        self.assertIn("never resets its counter", text)

    def test_finding_that_mentions_a_rate_limit_is_shown(self):
        text = self.render(bot_issue_comments=[{"id": 4, "user": "other[bot]", "created_at": "2026-01-01T00:00:00Z",
                                                "body": "## Walkthrough\nThe retry loop ignores the rate limit after reconnecting."}])
        self.assertIn("UNRECOGNIZED", text)
        self.assertIn("ignores the rate limit after reconnecting", text)

    def test_recognized_walkthrough_comment_is_skipped(self):
        text = self.render(bot_issue_comments=[{"id": 3, "user": "coderabbitai[bot]", "created_at": "2026-01-01T00:00:00Z",
                                                "body": "<!-- This is an auto-generated comment: summarize by coderabbit.ai -->\n## Walkthrough\nThis PR changes things at length."}])
        self.assertIn("walkthrough skipped", text)
        self.assertNotIn("changes things", text)

    def test_coderabbit_finding_before_boundary_survives(self):
        body = "**Major** **Guard the sibling path too.** The second route skips the check.\n<!-- ai-agent-prompt:start -->\nprompt"
        text = self.render(bot_inline=[{"id": 5, "user": "coderabbitai[bot]", "path": "a.go", "line": 3, "original_line": 3,
                                        "commit": "c" * 40, "original_commit": "c" * 40, "created_at": "2026-01-01T00:00:00Z",
                                        "updated_at": "2026-01-01T00:00:00Z", "in_reply_to_id": None, "body": body}])
        self.assertIn("Guard the sibling path too.", text)
        self.assertNotIn("prompt", text.split("Guard the sibling")[1].split("\n")[0])

    def test_greptile_edited_comment_keeps_both_locations(self):
        text = self.render(bot_inline=[{"id": 9, "user": "greptile-apps[bot]", "path": "w.tsx", "line": 88, "original_line": 71,
                                        "commit": "d" * 40, "original_commit": "e" * 40, "created_at": "2026-01-01T00:00:00Z",
                                        "updated_at": "2026-01-02T00:00:00Z", "in_reply_to_id": None,
                                        "body": "**Late responses erase retry keys** The old request clears the newer key."}])
        self.assertIn("orig=71@eeeeeeeee", text)
        self.assertIn("now=88@ddddddddd", text)
        self.assertIn("edited=2026-01-02T00:00:00Z", text)
        self.assertIn("Late responses erase retry keys", text)

    def test_long_review_is_marked_truncated(self):
        text = self.render(bot_reviews=[{"id": 2, "user": "coderabbitai[bot]", "state": "COMMENTED", "commit": "c" * 40,
                                         "submitted_at": "2026-01-01T00:00:00Z", "body": "finding text " * 400}])
        self.assertIn("TRUNCATED: read the raw review", text)

    def test_thread_over_twenty_comments_is_incomplete(self):
        text = self.render(threads=[{"isResolved": False, "isOutdated": False, "path": "a", "line": 1,
                                     "comments": {"totalCount": 21, "nodes": []}}])
        self.assertIn("INCOMPLETE: 1 review threads", text)

    def test_unavailable_pr_still_renders_checker_evidence(self):
        with tempfile.TemporaryDirectory() as root:
            d = pr_dir(root, pr={"number": 7, "unavailable": True})
            write(d, "run-r1.json", {"id": "r1aaaaaaaa", "kind": "issue", "harness": "claude",
                                     "code": {"outcome": "failed", "reason_class": "model_error", "head_commit": "f" * 40}})
            text = "\n".join(normalize.render(d))
        self.assertIn("PR #7: UNAVAILABLE", text)
        self.assertIn("outcome=failed reason=model_error", text)

    def test_checked_head_outside_pr_commits_claims_no_cause(self):
        with tempfile.TemporaryDirectory() as root:
            d = pr_dir(root, commits=[{"sha": "a" * 40, "date": "2026-01-01T00:00:00Z", "msg": "m"}])
            write(d, "run-r1.json", {"id": "r1aaaaaaaa", "kind": "issue", "harness": "claude",
                                     "code": {"outcome": "completed", "head_commit": "f" * 40}})
            text = "\n".join(normalize.render(d))
        self.assertIn("lineage unknown", text)
        self.assertNotIn("rebased", text)


class AttributeTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.repo = os.path.join(self.tmp.name, "repo")
        os.makedirs(self.repo)
        env = {"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_SYSTEM": "/dev/null", "PATH": os.environ["PATH"],
               "GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.com", "GIT_COMMITTER_NAME": "t",
               "GIT_COMMITTER_EMAIL": "t@example.com"}

        def git(*args):
            return subprocess.run(["git", "-C", self.repo, *args], capture_output=True, text=True, check=True, env=env).stdout.strip()

        def commit(text, name="f.txt"):
            with open(os.path.join(self.repo, name), "w", encoding="utf-8") as fh:
                fh.write(text)
            git("add", name)
            git("commit", "-q", "-m", text)
            return git("rev-parse", "HEAD")

        git("init", "-q", "-b", "main")
        self.base = commit("base")
        self.checked = commit("checked")
        self.same = commit("other", "g.txt")      # f.txt untouched after the check
        self.later = commit("later")              # f.txt changed after the check
        git("checkout", "-q", "-b", "side", self.base)
        self.side = commit("side")                # not a descendant of the checked head

    def tearDown(self):
        self.tmp.cleanup()

    def attempt(self, head, outcome="completed", at="2026-01-01T00:00:00Z", run="run1", status="examined"):
        return {"at": at, "run": run, "code": {"head_commit": head, "outcome": outcome, "reason_class": "model_error" if outcome != "completed" else None,
                                              "coverage": {"entries": [{"path": "f.txt", "status": status}]}}}

    def comment(self, sha, created="2026-01-02T00:00:00Z", updated=None, path="f.txt"):
        return {"path": path, "original_commit": sha, "commit": sha, "created_at": created, "updated_at": updated or created}

    def hint(self, comment, tries):
        return attribute.attribute_comment(self.repo, comment, tries)

    def test_identical_file_at_both_revisions(self):
        run, head, lineage, dr, cov, hint = self.hint(self.comment(self.same), [self.attempt(self.checked)])
        self.assertEqual((run, lineage, dr, cov, hint), ("run1", "ancestor", "same", "examined", "same-file"))
        self.assertEqual(head, self.checked[:9])

    def test_file_changed_after_the_check(self):
        self.assertEqual(self.hint(self.comment(self.later), [self.attempt(self.checked)])[5], "changed-after-check")

    def test_no_ancestry_is_lineage_unknown_not_post_check(self):
        row = self.hint(self.comment(self.side), [self.attempt(self.checked)])
        self.assertEqual((row[2], row[5]), ("unknown", "lineage-unknown"))

    def test_missing_commit_is_lineage_unknown_never_same(self):
        row = self.hint(self.comment("0" * 40), [self.attempt(self.checked)])
        self.assertEqual(row[5], "lineage-unknown")
        self.assertNotEqual(row[3], "same")

    def test_failed_git_diff_is_not_same(self):
        self.assertEqual(attribute.drift(self.repo, self.checked, "0" * 40, "f.txt"), "diff-failed")

    def test_newer_failed_attempt_is_not_skipped(self):
        tries = [self.attempt(self.checked, run="old", at="2026-01-01T00:00:00Z"),
                 self.attempt(self.same, outcome="failed", run="new", at="2026-01-01T12:00:00Z")]
        row = self.hint(self.comment(self.same), tries)
        self.assertEqual((row[0], row[5]), ("new", "no-verdict (model_error)"))

    def test_finding_on_older_revision_is_not_given_to_newer_rework(self):
        tries = [self.attempt(self.checked, run="first", at="2026-01-01T00:00:00Z"),
                 self.attempt(self.later, run="rework", at="2026-01-01T12:00:00Z")]
        self.assertEqual(self.hint(self.comment(self.same), tries)[0], "first")

    def test_no_attempt_at_all_is_none(self):
        self.assertEqual(self.hint(self.comment(self.same), [])[5], "none")

    def test_unproven_attempt_after_the_finding_is_none(self):
        row = self.hint(self.comment(self.side, created="2025-12-01T00:00:00Z"), [self.attempt(self.checked)])
        self.assertEqual(row[5], "none")

    def test_check_that_ended_after_the_comment_is_still_attributed(self):
        row = self.hint(self.comment(self.same, created="2025-12-01T00:00:00Z"), [self.attempt(self.checked)])
        self.assertEqual((row[0], row[2], row[5]), ("run1", "ancestor, check ended after the comment", "same-file"))

    def test_edited_comment_gets_no_drift_hint(self):
        row = self.hint(self.comment(self.same, updated="2026-01-03T00:00:00Z"), [self.attempt(self.checked)])
        self.assertEqual((row[3], row[5]), ("-", "edited"))

    def test_path_without_changed_path_entry(self):
        row = self.hint(self.comment(self.same, path="g.txt"), [self.attempt(self.checked)])
        self.assertEqual(row[4], "no changed-path entry")


if __name__ == "__main__":
    unittest.main()
