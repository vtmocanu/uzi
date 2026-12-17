#!/usr/bin/env bash
# Qodo OSS posts the review as an issue comment (#5165). On #5169 it stripped
# the reviewed SHA after a push and restored it for the new head in the same
# comment after the manual rerun. Use the edit time of the completed artifact.
# The qodo-self-review-slot marker is optional: auto-reviews on #5174 and #5177
# omitted it, so the title line plus the commit marker identify the review.
# Earlier verdicts folded into an edited review are ignored (#5164).
# Read an array of issue comments from stdin. Output the matching review comment
# ID or an empty string. API/parse failures are handled by the caller.
qodo_head_review_id() { # OWNER/REPO HEAD
  local candidate node_id node
  # shellcheck disable=SC2016  # jq variables
  candidate=$(jq -c --arg prefix "<!-- https://github.com/$1/commit/" --arg head "$2" '
    def github_time:
      if type == "string" and test("^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$")
      then . else error("invalid comment timestamp") end;

    . as $comments
    | [$comments[] | select(.user.type != "Bot" and ((.user.login // "") | endswith("[bot]") | not))
      | select((.body // "" | gsub("^\\s+|\\s+$"; "")) == "/agentic_review")
      | .created_at | github_time] | max as $trigger
    | [$comments[]
      | select(.user.login == "qodo-free-for-open-source-projects[bot]")
      | (.body | split("\n")) as $lines
      | select(first($lines[] | select(length > 0)) == "<h3>Code Review by Qodo</h3>")
      # An edited review folds earlier verdicts, with their own commit markers,
      # between these lines (#5164). Only the text outside the fold is current;
      # an unbalanced fold fails closed.
      | ($lines | indices("<!-- qodo-previous-reviews:start -->")) as $fs
      | ($lines | indices("<!-- qodo-previous-reviews:end -->")) as $fe
      | (if ($fs | length) == 0 and ($fe | length) == 0 then $lines
         elif ($fs | length) == 1 and ($fe | length) == 1 and $fs[0] < $fe[0]
         then $lines[:$fs[0]] + $lines[$fe[0] + 1:]
         else empty end) as $current
      | [$current[] | select(startswith($prefix) and endswith(" -->"))
           | ltrimstr($prefix) | rtrimstr(" -->")
           | select(test("^[0-9a-f]{40}$"))] as $commits
      | select(($commits | unique) == [$head])
      | (.updated_at | github_time) as $reviewed
      | select($trigger == null or $reviewed > $trigger)
      | {reviewed: $reviewed, id, node_id, body}
    ] | max_by([.reviewed, .id]) // empty
  ' 2>/dev/null) || return 1
  [ -n "$candidate" ] || return 0
  node_id=$(jq -er '.node_id | select(type == "string" and length > 0)' <<<"$candidate") || return 1

  # REST retains the author when a moderator edits a comment. Use the current
  # GraphQL editor and body from the same node so a moderator edit cannot supply
  # the reviewed SHA or refresh an older verdict.
  # shellcheck disable=SC2016  # GraphQL variable
  node=$(gh api graphql -f 'query=query($id:ID!){node(id:$id){... on IssueComment{author{login} editor{login} body createdAt lastEditedAt}}}' \
    -f "id=$node_id" 2>/dev/null) || return 1
  # shellcheck disable=SC2016  # jq variables
  jq -r --slurpfile candidate <(printf '%s' "$candidate") '
    $candidate[0] as $rest
    | if (.errors // [] | length) != 0 or (.data.node.body | type) != "string"
      then error("unreadable Qodo comment") else .data.node end
    | select(.author.login == "qodo-free-for-open-source-projects" and .body == $rest.body)
    | select(if .lastEditedAt == null
        then .editor == null and .createdAt == $rest.reviewed
        else .editor.login == .author.login and .lastEditedAt == $rest.reviewed end)
    | $rest.id | select(type == "number" and . > 0 and . == floor)
  ' <<<"$node" 2>/dev/null
}
