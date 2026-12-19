#!/usr/bin/env python3
"""Normalize one collected PR directory into a compact evidence file.

  normalize.py <sample-dir>      writes <sample-dir>/pr-N/evidence.md for every PR

Read-only apart from evidence.md. Bot text is untrusted data: it is quoted,
truncated and never interpreted.
"""
import glob
import html
import json
import os
import re
import sys

CAP = 700


def load(path):
    with open(path, encoding="utf-8") as fh:
        return json.load(fh)


def load_list(path):
    return load(path) if os.path.exists(path) else []


def strip(text):
    text = re.sub(r"<!--.*?-->", "", text, flags=re.S)
    text = re.sub(r"<(picture|svg).*?</\1>", "", text, flags=re.S)
    text = re.sub(r"<img[^>]*>", "", text)
    text = re.sub(r"</?(?!s>|/s>)[a-zA-Z][^>]*>", " ", text)
    text = html.unescape(text)
    text = re.sub(r"^\s*>+ ?", "", text, flags=re.M)
    text = re.sub(r"[ \t]+", " ", text)
    return re.sub(r"\n\s*\n+", "\n", text).strip()


def cap(text, n=CAP):
    text = " ".join(text.split())
    return text if len(text) <= n else text[:n] + " […]"


def kept(body, boundary, n):
    """Text before a vendor template boundary, with what the boundary removed
    made visible. When it leaves almost nothing of a substantial body, the
    finding sits behind it or the markup changed: say so instead of emitting
    an empty finding."""
    head, *rest = re.split(boundary, body, maxsplit=1)
    text = cap(strip(head), n)
    if len(text) < 40 and len(strip(body)) > 200:
        return "PARSER MISS: the template boundary left almost nothing of a long body; read the raw comment"
    hidden = len(strip(rest[0])) if rest else 0
    return text + (f" [CUT: {hidden} more chars behind a template boundary in the raw body]" if hidden else "")


def checker(d, out):
    for path in sorted(glob.glob(os.path.join(d, "run-*.json"))):
        run = load(path)
        code = run.get("code")
        out.append(f"\n## Checker: run {run['id'][:8]} ({run['kind']}, lead {run['harness']})")
        if not code:
            out.append("no code cross-check summary")
            continue
        cov = code.get("coverage") or {}
        out.append(
            f"outcome={code.get('outcome')} reason={code.get('reason_class')} "
            f"checked={str(code.get('head_commit'))[:9]} base={str(code.get('base_commit'))[:9]} "
            f"checker={code.get('checker_harness')}/{code.get('checker_model')}/{code.get('checker_effort')} "
            f"child={str(code.get('checker_run_id'))[:8]} finalized={code.get('finalized_at')}"
        )
        entries = cov.get("entries") or []
        states = {}
        for e in entries:
            key = e.get("judgment") or e.get("status") or e.get("state") or "?"
            states[key] = states.get(key, 0) + 1
        out.append(f"coverage: paths={len(entries)} {states} activity_complete={cov.get('activity_complete')} "
                   f"omitted={cov.get('omitted_paths')} reasons={cov.get('reasons')}")
        disp = {x["finding_id"]: x for x in code.get("dispositions") or []}
        for f in code.get("findings") or []:
            dd = disp.get(f["id"], {})
            out.append(
                f"- C[{f['id']}] {f.get('severity')} {f.get('path')}:{f.get('line')} — {f['title']}\n"
                f"  detail: {cap(f.get('detail') or '')}\n"
                f"  disposition: {dd.get('disposition', 'not reported')} — {cap(dd.get('reason') or '', 300)}"
            )


def commits(d, out):
    cs = load_list(os.path.join(d, "commits.json"))
    heads = {}
    for path in glob.glob(os.path.join(d, "run-*.json")):
        code = load(path).get("code") or {}
        if code.get("head_commit"):
            heads[code["head_commit"]] = load(path)["id"][:8]
    out.append(f"\n## PR commits ({len(cs)}); checked heads marked")
    found = set()
    for c in cs:
        mark = ""
        if c["sha"] in heads:
            mark = f"  <== CHECKED by {heads[c['sha']]}"
            found.add(c["sha"])
        out.append(f"- {c['sha'][:9]} {c['date']} {cap(c['msg'], 110)}{mark}")
    for sha, run in heads.items():
        if sha not in found:
            out.append(f"- checked head {sha[:9]} (run {run}) is not in the PR commit list: lineage unknown until ancestry is shown")


def qodo(body, out):
    parts = re.split(r"<summary>\s*(\d+)\.\s*", body)
    # The header declares counts per category; a mismatch means the markup
    # changed and findings were dropped. Go to the raw comment.
    counts = re.findall(r"<code>[^<]*?\((\d+)\)</code>", body.split("<details>")[0])
    declared = sum(int(x) for x in counts)
    # The header counts open findings only; resolved ones stay listed below it.
    parsed = sum(1 for i in range(2, len(parts), 2) if "<s>" not in parts[i].partition("</summary>")[0])
    if not counts:
        out.append("  PARSER MISS: no finding counts in the header; the layout changed, read the raw comment")
    elif declared != parsed:
        out.append(f"  PARSER MISS: header declares {declared} open findings, parsed {parsed}; read the raw comment")
    for i in range(1, len(parts) - 1, 2):
        chunk = parts[i + 1]
        title_html, _, rest = chunk.partition("</summary>")
        resolved = "<s>" in title_html
        m = re.search(r"Description</summary>(.*?)</details>", rest, flags=re.S)
        f = re.search(r"<code>\[([^\]]+\[[^\]]*\])", rest)
        out.append(
            f"- Q{parts[i]} {'[resolved]' if resolved else '[open]'} {cap(strip(title_html), 160)}"
            f"{' @ ' + f.group(1) if f else ''}\n  {cap(strip(m.group(1)) if m else strip(rest))}"
        )


def bots(d, out):
    threads = load_list(os.path.join(d, "threads.json"))
    state = {}
    for t in threads:
        for c in t["comments"]["nodes"]:
            state[c["databaseId"]] = ("resolved" if t["isResolved"] else "open") + ("/outdated" if t["isOutdated"] else "")
    replies = {}
    inline = load_list(os.path.join(d, "bot-inline.json"))
    for c in inline:
        if c.get("in_reply_to_id"):
            replies.setdefault(c["in_reply_to_id"], []).append(c)
    out.append("\n## Bot inline comments")
    for c in inline:
        if c.get("in_reply_to_id"):
            continue
        text = kept(c["body"], r"<!-- ai-agent-prompt:start -->|<details>", CAP)
        edited = "" if c.get("updated_at") in (None, c["created_at"]) else f" edited={c['updated_at']}"
        out.append(
            f"- I[{c['user'].split('[')[0]}] id={c['id']} {c['path']} "
            f"orig={c.get('original_line')}@{str(c.get('original_commit'))[:9]} "
            f"now={c.get('line')}@{str(c.get('commit'))[:9]} "
            f"{c['created_at']}{edited} thread={state.get(c['id'], '?')} {c.get('html_url', '')}\n"
            f"  {text}"
        )
        for r in replies.get(c["id"], []):
            out.append(f"  reply[{r['user'].split('[')[0]}]: {cap(strip(r['body']), 250)}")
    out.append("\n## Bot reviews")
    for r in load_list(os.path.join(d, "bot-reviews.json")):
        body = r.get("body") or ""
        text = kept(body, r"Prompt to fix all issues|Prompt for AI Agents|Review details|Walkthrough", 1200) if body.strip() else ""
        cut = " (TRUNCATED: read the raw review)" if "[…]" in text else ""
        out.append(f"- R[{r['user'].split('[')[0]}] id={r['id']} {r['state']} on {str(r['commit'])[:9]} {r['submitted_at']}{cut}"
                   f"{chr(10) + '  ' + text if body.strip() else ''}")
    cut_threads = [t for t in threads if (t["comments"].get("totalCount") or 0) > 20]
    if cut_threads:
        out.append(f"\nINCOMPLETE: {len(cut_threads)} review threads have more than 20 comments; thread state is partial")
    out.append("\n## Bot PR comments")
    for c in load_list(os.path.join(d, "bot-issue-comments.json")):
        who = c["user"].split("[")[0]
        body = c["body"]
        if "Code Review by Qodo" in body:
            out.append(f"- Qodo code review (last edited state) {c['created_at']}")
            qodo(body, out)
        elif who.startswith("qodo") and "PR Summary by Qodo" in body:
            out.append(f"- Qodo summary {c['created_at']} (skipped: description, not findings)")
        elif who.startswith("qodo"):
            out.append(f"- Qodo comment {c['created_at']} PARSER MISS: unrecognized layout; read the raw comment")
        elif re.search(r"<!-- This is an auto-generated comment: [^>]{0,80} by coderabbit\.ai -->", body):
            # Only the vendor's own template marker identifies a summary; words
            # such as "rate limit" also occur inside findings.
            m = re.search(r"(rate limit|review skipped|reviews? paused)[^\n]{0,200}", strip(body), flags=re.I)
            out.append(f"- {who} summary comment {c['created_at']} (walkthrough skipped){' — ' + cap(m.group(0), 200) if m else ''}")
        else:
            out.append(f"- {who} comment {c['created_at']} UNRECOGNIZED layout, excerpt only; read the raw comment\n  {cap(strip(body), 600)}")


def render(d):
    """Evidence lines for one PR directory. A PR whose metadata could not be
    fetched is reported as unavailable; its checker evidence still renders."""
    pr = load(os.path.join(d, "pr.json"))
    if pr.get("unavailable"):
        out = [f"# PR #{pr['number']}: UNAVAILABLE (metadata fetch failed; bot evidence may be missing)"]
    else:
        out = [f"# PR #{pr['number']}: {pr['title']}",
               f"state={pr.get('state')} author={pr['user']} merged={pr['merged_at']} base={str(pr.get('base'))[:9]} "
               f"head={pr['head'][:9]} +{pr['additions']}/-{pr['deletions']} files={pr['changed_files']}"]
    checker(d, out)
    commits(d, out)
    bots(d, out)
    return out


def main():
    root = sys.argv[1]
    for d in sorted(glob.glob(os.path.join(root, "pr-*"))):
        path = os.path.join(d, "evidence.md")
        with open(path, "w", encoding="utf-8") as fh:
            fh.write("\n".join(render(d)) + "\n")
        print(d, os.path.getsize(path))
    nopr = os.path.join(root, "no-pr")
    if glob.glob(os.path.join(nopr, "run-*.json")):
        out = ["# Cohort runs with no PR (checker evidence only)"]
        checker(nopr, out)
        with open(os.path.join(nopr, "evidence.md"), "w", encoding="utf-8") as fh:
            fh.write("\n".join(out) + "\n")
        print(nopr, len(out))


if __name__ == "__main__":
    main()
