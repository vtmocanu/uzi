package store_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------------------
// THE QUERY INVENTORY (PRD #98). Started on the judge family; widened one file at a time.
//
// WHAT THIS TEST CANNOT DO, stated here because a passing test is the most credible
// artifact there is and this one is easy to over-read. It cannot prove a query is WELL
// pinned. It proves only that someone has DECLARED where a query is pinned. What it
// catches is "nobody has thought about this query at all" — an absence, which is the
// thing attention is worst at — and nothing more.
//
// The evidence that a declaration can be green while the pin is worthless is this PRD's
// own history, and both instances were caught by FOLDING, never by a declaration:
// ListJudgeTriageRowsForRuns would have declared PINNED while no fold had ever been run
// against its test, and ListJudgeTriageRowsForUser would have declared PINNED while all
// four of its coordinate halves were individually inert — dropping any one of them left
// the entire live-DB suite green, measured four times. Both are now genuinely pinned.
// Neither was fixed by this mechanism, and neither would have been.
//
// (The suite tally from that measurement — 126 pass / 0 fail — is bound to `8c6be2b8`,
// where it ran, and is not repeated as a live figure: 128 by `c1fcdfce`, 129 by
// `31080a40`. Corroborated independently rather than taken on trust: the count of top-level
// Test*LiveDB functions across internal/store + internal/handler is 108 / 110 / 111 at
// those three SHAs, and the +2 / +1 deltas match. (…the two counts measure different
// things — `RUN` counts `=== RUN` lines, which include subtests, while this counts
// top-level functions — so only the DELTAS are comparable. Said explicitly because the
// point of recording the arithmetic was that the next reader can re-check the binding
// without a database, and 108 against a tally of 126 is an unexplained gap of 18 on a
// branch where a number that looked wrong has repeatedly been wrong.) A tally drifts
// exactly like a line number, so the mechanism is the claim and the number is only its
// receipt.)
//
// Everything above is past tense on purpose. The auditor's original wording made those two
// claims in the PRESENT — and both stopped being true within the day, inside the very
// sentence warning against claims outrunning what was executed. Do not reintroduce a
// present-tense claim about any query's pin quality here; it will be stale by the review
// wave. The durable half is "declared, not good" and "an absence, and nothing more".
//
// Concretely, in this file's own terms: nothing below executes a query, folds a predicate,
// or measures isolation, so a row naming a test that merely *touches* the query is as green
// as a row naming a test that reddens when the query is mutated. The mutation folds recorded
// in prds/done/98-judge-menu.md are what tell those apart; this is the index of where to look,
// not the evidence.
//
// WHAT IT DOES CATCH — the one thing an index can catch, and the reason it is worth having:
// a query that ARRIVES (or is renamed) with nobody having thought about coverage. That case
// currently produces silence, and silence is indistinguishable from "covered". Here it fails
// the build until a human writes a row, which forces the question at the moment it is
// cheapest to answer.
//
// UNPINNED IS A LEGAL, GREEN, PERMANENT STATE — that is a design constraint, not a
// concession. A mechanism that fails the build for an honestly-declared gap is a mechanism
// that gets deleted the first time someone is in a hurry, taking the arriving-query check
// with it. So an UNPINNED row costs only a written reason, and the value of this file is the
// list of them being visible in one place rather than being nowhere.
//
// THE THIRD STATE, EXERCISED-UNASSERTED, AND WHY IT IS NOT A SOFTER UNPINNED. The judge
// family happened to hold only two kinds of query: ones a live test drives and asserts on,
// and ones no live test reaches at all. The first file outside it produced a third, and
// forcing that one into either existing bucket would have been a false statement in the
// file whose entire value is that its rows are true. TouchCLIToken EXECUTES on every accepted
// bearer request in the CLI live-DB suite, so UNPINNED — defined right below as "no test
// executes this query" — is factually wrong; and nothing anywhere asserts last_used_at,
// last_used_ip or the ≤1/min skip, so PINNED over-credits. Worse, the caller swallows its
// error (middleware/cli_auth.go:92 logs and continues, because a forensic stamp must not
// fail an auth decision), so even "it ran without erroring" is not observable from a test.
// EXERCISED-UNASSERTED says exactly that, and like UNPINNED it is legal, green, permanent
// and requires a written reason.
//
// It is the more DANGEROUS of the two states, which is the reason it needed a name rather
// than a footnote: an UNPINNED query is visibly uncovered, while this one shows up in a
// coverage report, runs on every request, and has nobody watching what it wrote.
//
// SCOPE, stated so a reader does not over-read it: the .sql files listed in
// inventoryQueryFiles and nothing else. Re-derive the coverage arithmetic rather than
// trusting a sentence — `grep -c '^-- name: ' queries/*.sql` gives the per-file counts and
// `ls queries/*.sql | wc -l` the denominator. Measured at `ad6c63d9`: 290 queries across 28
// files repo-wide; this file declared 52 of them across twelve files. (The number that paragraph
// carried before was 276, written weeks of merges earlier and never re-derived; it is quoted
// here only to make the point that the figure drifts and the command does not.)
// **It drifted again, exactly as predicted: the table holds FIFTY-THREE rows today** — the
// wave-3 integration merge added ListAllCLITokensForAdmin. The `ad6c63d9` figures are left as
// the receipt of that sweep rather than overwritten, because rewriting them would erase a
// measurement someone took; the live count is stated beside them so a reader who counts the
// rows does not conclude the record is wrong. Same treatment as control 8's "SIX truthful
// pins" below. If you are reading this and the count is again not 53, that is the point of
// the command in the sentence above, not an error in it.
//
// 🔴 HOW TO ESTABLISH THAT A QUERY RUNS: OBSERVE IT, DO NOT REASON ABOUT IT. Every row here
// was first written by reading call sites, and that method PUT A FALSEHOOD IN THIS FILE —
// CountActiveSelfImproveRuns was declared "No live test executes it" when a live test executes
// it. The reasoning was not sloppy; it was answering the wrong question. That query sits behind
// GET /api/admin/selfimprove, whose PUT sibling IS cookie-only and 401s at middleware, and the
// auth posture of the route got substituted for the execution of the query.
//
// The method that settles it, and the one to use before adding or changing any row:
//
//	docker run -d --rm --name cdr-<yours>-pg -e POSTGRES_USER=uzi -e POSTGRES_DB=uzi \
//	  -e POSTGRES_PASSWORD=... -p 127.0.0.1:<port>:5432 postgres:18.7 -c log_statement=all
//	UZI_TEST_DATABASE_URL=... go test -count=1 -p 1 -run 'LiveDB$' ./internal/store/... ./internal/handler/...
//	docker logs cdr-<yours>-pg > pg.log 2>&1        # ORDER MATTERS, see below
//	grep -- '-- name: <QueryName> :' pg.log | grep -vc 'STATEMENT:'
//
// Anchor on the `-- name:` header, never on the query's body text: sqlc emits each query's
// `-- name: X :kind` header as the FIRST LINE of the SQL it sends, so it belongs to exactly one
// query. Body text does not — a partial index whose predicate is textually identical to the
// query it serves gets emitted as DDL by store.Migrate on every fresh database, and a grep on
// that WHERE clause counts the DDL as an execution. Keep the trailing ` :` too: without it,
// `ListAppSettings` also matches `ListAppSettingsForUpdate`.
//
// 🔴 AND EXCLUDE `STATEMENT:` LINES, which is the correction this note needed after it was
// first written. Postgres echoes the offending statement on a `STATEMENT:` line beside every
// ERROR, so any query a test makes fail — an expected unique violation, a deliberate conflict —
// is logged TWICE and counted twice. Measured here: 17 such lines across one sweep, inflating 10
// queries (CreateUserOIDC 32->27, InsertUserSecret 129->126, UpsertRecommendationDisposition
// 7->5). None of the figures already published in this file moved, because the affected queries
// were inside a stated range rather than quoted individually — luck, not method.
//
// THE THREE WAYS THIS MEASUREMENT LIES, ALL FOUND BY USING IT, and they do not point the same
// way — which is why each needs its own guard rather than general care:
//   - a broken capture UNDER-counts to zero (see the stderr note below);
//   - a body-text anchor OVER-counts by catching DDL;
//   - a `STATEMENT:` echo OVER-counts by double-counting errors.
// A zero is the only reading that no over-count can fake, and it is also the reading this file
// leans on hardest — so verify the capture before trusting one.
//
// 🔴 `docker logs X > f 2>&1` AND `docker logs X 2>&1 > f` ARE NOT THE SAME COMMAND, and
// Postgres logs to STDERR. The second sends stderr to the terminal and only stdout to the file,
// producing a log file that is well-formed, non-empty, and missing every statement. It cost a
// measurement here: an isolated run reported 0 executions of a query that runs once, which
// briefly looked like evidence AGAINST the finding being fixed. Always redirect stdout first,
// and sanity-check the capture with `grep -c -- '-- name:'` before trusting a zero — a zero from
// a broken capture is indistinguishable from a zero from a query nobody calls.
//
// EXECUTION COUNTS FOR THE 52 ROWS THE RUN=141 SWEEPS MEASURED (RUN=141 PASS=141 FAIL=0 SKIP=0).
// Two different things live in the list and they have different shelf lives: the LIST ITSELF IS A
// MAINTAINED CENSUS and must track the table, while the FIGURES are receipts of those sweeps and
// move with the fixtures. The ZEROES are the load-bearing part.
//
// 🔴 ROW 53 IS UNMEASURED BY THIS METHOD, and saying otherwise was a third pass at the same
// defect. A previous version of this line read "ALL 53 ROWS … measured on whole-sweep runs
// (RUN=141 …)". No RUN=141 sweep ever saw row 53: re-derived here, `git show
// 536f9730:…/queries/cli_tokens.sql | grep -c ListAllCLITokensForAdmin` is 0, and so is the same
// at `321a25b2` — the query arrived via `c309e8a0` on the lim branch and reached this tree only
// in the wave-3 integration merge. It is not named in the list either, so it fell into
// "1..39 everything else", which asserts a measured execution count for a query that did not
// exist when the measurement ran. And no RUN=141 sweep can ever describe this tree: the live
// sweep at the integrated tip counts RUN=162.
//
// So the honest statement is the one above: 52 measured, row 53 unmeasured by the statement-log
// method. Establishing it properly needs a fresh `log_statement=all` sweep at this tip — real
// work, not worth it for one row, but then this header must not claim it. That the row is
// nonetheless PINNED is a separate claim, made by its own `why` and by a fold receipt; the two
// are different questions and this file exists partly to keep them apart.
// It is worth naming what went wrong three times in one paragraph: the defect is a figure that is
// REASONED rather than OBSERVED, in the file whose founding instruction is "OBSERVE IT, DO NOT
// REASON ABOUT IT".
//
// 🔴 CORRECTED TWICE, and the second correction is an instance of the defect it sits beside.
// This header said "ALL 46 ROWS"; the first repair made it "all 46 the table held AT THAT SWEEP …
// the seven added since are NOT in the list below". That is FALSE — `321a25b2` added four of them
// to the zero list four lines down (the three `user_vaults.sql` rows and
// `ListAppSettingsForUpdate`), and the correspondence assertion twenty lines below depends on the
// list having been maintained. A paragraph cannot declare itself a frozen receipt while a census
// claim downstream requires it to be live.
//
// THE DISCRIMINATOR, because "is this a receipt or a census" is the question that keeps arising
// here: HAS THIS TEXT BEEN EDITED SINCE THE RUN IT CLAIMS TO RECORD? Edited ⇒ census, and the
// numerals must track the tree (this list, and `:90`'s self-description). Not edited ⇒ receipt:
// bind it, never overwrite it (control 8's "SIX truthful pins" and the `ad6c63d9` 290-across-28
// figures, both left exactly as measured).
//
// AND HERE IS HOW TO ANSWER IT, because a rule with no command is a rule people cite rather than
// follow — everywhere else this file hands one over (`grep -c '^-- name: '`, the `docker logs`
// redirect order, the `-- name:` anchor):
//
//	git log -L <first-line>,<last-line>:api/internal/store/query_inventory_test.go <run-sha>..HEAD
//
// Non-empty output means the block has been edited since that sweep, i.e. it is a maintained
// CENSUS and its numerals must track the tree. Empty means it is a RECEIPT: bind it and leave it.
// `-L` follows the range through the intervening commits, which is what makes the answer survive
// the line drift that a plain `git blame` on today's numbers would hide.
//
// One thing `RUN=141` cannot do is date the sweep it is the receipt of: `536f9730` (46 rows) and
// `321a25b2` (52 rows) BOTH report RUN=141 — necessarily, since adding inventory rows adds no
// tests. Cite the SHA when the tree matters; the tally cannot stand in for it.
//
//	0  CreateSelfImproveRun, MarkImproveUziRecommendationsAddressed  (selfimprove.sql)
//	0  ListCLITokens                                                 (cli_tokens.sql)
//	0  GetUserVault, CreateUserVaultIfAbsent, DeleteUserVault      (user_vaults.sql — ALL of it)
//	0  ListAppSettingsForUpdate                                    (settings.sql)
//	1  CountActiveSelfImproveRuns  — the row that was wrong
//	35 TouchCLIToken               — runs constantly, asserted nowhere
//	1..39 everything else
//
// Those zeroes were exactly that sweep's twelve UNPINNED rows (seven remain listed: PRD #1650 M2
// deleted the five notifications.sql read-path queries, ListNotificationsForUser,
// CountUnreadNotificationsForUser, MarkNotificationRead, ListAllNotifications and
// CountAllNotifications, and their rows with them), and the two non-zero sentinels
// are exactly the two EXERCISED-UNASSERTED rows. That correspondence is the check: if a row's
// state and its execution count ever disagree, the ROW is wrong.
//
// WIDENING IS DELIBERATELY ONE FILE AT A TIME, AND THE REASON IS NOT CAUTION. A repo-wide
// table written in one sitting would be mostly UNPINNED rows authored by someone who had
// investigated none of them — a WORSE artifact than no table, because it reads as an audit.
// Every row below was written with the call sites open. A smaller true table beats a larger
// performative one, so if you widen further and find yourself guessing, stop at the file you
// finished honestly.
//
// FILES ARE PICKED BY RISK — a query whose drift is SILENT AND USER-VISIBLE beats one whose
// drift reddens instantly. The files added after the judge family, with the reason each was
// picked ahead of larger files:
//
//   review_issues.sql (5)  — the WRITE half of the coordinate the judge family reads. It is
//     claim-first (claim → forge write → settle/revert), so a drifted predicate does not
//     error: it files a SECOND forge issue, or destroys a settled link, or strands a claim.
//     Irreversible and outside our database.
//   selfimprove.sql (4)    — the engine that opens runs against uzi's own repo without a
//     human plan gate. Its backlog query is the one table-wide scan in the recommendation
//     family (no user scope, no review scope), and two of its four queries are WRITES that
//     have never executed against a database.
//   cli_tokens.sql (7)     — the bearer-credential path. Owner scoping here is the whole
//     authorization boundary for the CLI, and a lost predicate is a cross-user token read or
//     revoke that returns 200. The seventh, ListAllCLITokensForAdmin, is the deliberate
//     exception that proves the rule: it is factory-wide BY DESIGN, so its pin asserts the
//     absence of the predicate every other row here asserts the presence of.
//   notifications.sql (8)  — every row a user's inbox rendered, all owner-scoped. Drift here was
//     silent and permanently visible: a wrong unread badge is the bug a user reports and nobody
//     can reproduce. (PRD #1650 M2 retired the inbox read path and deleted six of those queries;
//     Issue #2271 M1 retired the finding-coalescing pair; the file now holds the write seam,
//     prune and durable Slack delivery queries.)
//   agent_memory.sql (6)   — user+repo scoped reads plus an eviction that DELETES, so a lost
//     predicate either leaks another tenant's notes into a prompt or destroys the wrong rows.
//
// Left for later, with the reason, so the next person does not re-derive the triage:
// runtime.sql (65), users.sql (21), user_secrets.sql (18) and slack.sql (18) are all higher
// risk than some of the above and too large to investigate honestly in one sitting; forge.sql
// (31) likewise. Best next candidates on size-versus-risk: user_vaults.sql (3) and
// settings.sql (3) are small enough to finish properly; skills.sql (14) and chat.sql (16) are
// the largest that still look tractable.
//
// WHAT THE LAST TWO FILES CHANGED ABOUT HOW TO READ THIS TABLE. agent_memory.sql came out with
// six pins and NO declared gaps, and that is worth as much as a file full of gaps: it makes the
// table a distribution rather than a list of complaints, and it is the control on the process —
// a widening exercise that only ever finds holes is one nobody should trust. notifications.sql
// came out the other way, and the split inside it is the finding: the WRITE path (insert,
// count, prune) was live-pinned and the entire READ path was not, which no per-file summary would
// have surfaced. (PRD #1650 M2 then deleted that unpinned read path outright.)
//
// WHY DECLARED AND NOT INFERRED. A prototype that infers pinning by scanning Test*LiveDB
// function bodies for the query name was measured against this same tree, and it is wrong in
// BOTH directions on the 17 queries here — three distinct mechanisms, which is why the table
// below is hand-written:
//
//  1. FALSE NEGATIVE, cross-package indirection. ListOwnedRecommendationsForCoords and
//     UpsertDispositionsForResolvedCoords appear in NO test source at all. The handler's
//     LiveDB tests drive them through workersvc, so the query name never occurs in this
//     package's test source, and an inferring rule reports them as uncovered when they are
//     among the most heavily exercised queries in the family. That is the mechanism behind
//     the 48 repo-wide queries the prototype classified as "named in tests but no LiveDB
//     caller".
//  2. FALSE NEGATIVE, helper hiding — same package, same file, and a distinct mechanism.
//     ListDispositionsForReview is called at recommendation_dispositions_integration_test.go
//     :262, inside the package-level helper listDispositions (declared :260), which
//     TestRecommendationDispositionsLiveDB calls at :225. The prototype slices source between
//     each test function's start and end offsets, so a call in a package-level helper is
//     outside every slice it looks at. A whole-file scan would instead credit every test in
//     the file. (Found while writing this table; verified at HEAD by the auditor, who had not
//     seen it — it is the cheapest of the three to check, because it lives in one file.)
//  3. FALSE POSITIVE — the opposite direction. CreateJudgeRun's first inferred pinner is
//     TestClaimRunDockerRepoAllowlistLiveDB, which uses it as fixture setup for an unrelated
//     property. A real call and a useless pin: the name appearing in a body says nothing
//     about what is asserted.
//
// An inferring rule therefore gets argued down on the day it lands, and its verdicts have to
// be overridden by hand anyway — at which point the hand-written table is the mechanism and
// the inference is decoration.
//
// WIDENING RE-CONFIRMED ALL THREE AND ADDED A FOURTH — recorded because the strongest reason
// to keep hand-writing this table is that every new file has produced another way to be
// wrong about it:
//
//  2'. Helper hiding is NOT a judge-family quirk. review_issues.sql has two more instances in
//      one file: ListOpenImproveUziRecommendations is called only inside openImproveUziTargets
//      (recommendation_filed_issues_integration_test.go:299) and ListFiledIssuesForReview only
//      inside listFiled (:312). Both helpers are then called from the bodies of TWO different
//      live tests in TWO different files, so a body scan misses them and a whole-file scan
//      credits the wrong test.
//  4.  NEW, and it is a false POSITIVE that no amount of call-graph cleverness reaches,
//      because the call never happens: a live test drives the route the query sits behind and
//      asserts the 401 that MIDDLEWARE returns before the handler runs. ListCLITokens is the
//      case — `GET /api/me/cli-tokens` appears in the CLI live-DB suite exactly once
//      (cli_auth_livedb_test.go:593), inside the table asserting that CRUD verbs are
//      cookie-only, so the SQL never executes. Any "is this endpoint covered by a live test"
//      heuristic says yes. The query has never run against a database.
//
// DO NOT "FIX" THE INFERENCE BY RESOLVING HELPERS TRANSITIVELY. It is the obvious response to
// (2) and it is a trap: every increment of cleverness buys a new class of false positive, and
// none of it touches (3) at all, which is a judgement about whether a pin is MEANINGFUL and
// is not recoverable from the call graph. The declaration table works precisely because it
// stops trying to infer.
//
// This test needs no database and must NOT be named *LiveDB: it is static analysis, so it
// runs in the ordinary `go test ./...` gate where an arriving query is actually noticed.
//
// SEVEN NEGATIVE CONTROLS, all re-run at `ad6c63d9` after the widening rather than inherited,
// each RED with the specific message named and each restored to a byte-identical tree. The
// first four are the originals; the last three exist because the widening added machinery:
//
//	1. an undeclared new query arrives in a covered file  -> "have no row in queryInventory"
//	2. a pin renamed to a test that does not exist        -> "is not a test function"
//	3. a row renamed so it names no query                 -> BOTH missing AND stale
//	4. an UNPINNED row with a blank reason                -> "with no reason"
//	5. an EXERCISED-UNASSERTED row with a blank reason    -> "with no reason"
//	6. declaredGap narrowed back to unpinnedPin only      -> "is not a test function"
//	7. a covered file's whole `-- name:` spelling breaks  -> "yielded 0 query names"
//	8. `../handler` dropped from inventoryPackages        -> "is not a test function" on the
//	   SIX truthful pins whose tests live there (4 in cli_tokens.sql, 2 in
//	   judge_bulk_disposition.sql), each carrying the extend-the-package remedy
//
// Control 8 is the one that proves the package scan spans BOTH entries, and it needs its two
// halves stated together or it proves less than it looks: the GREEN half is the ordinary
// baseline (those six rows pass with `../handler` present), the RED half is dropping the entry
// and watching the SAME six rows fail. Both on one tree. Note what would NOT have worked — a
// bogus pin naming a nonexistent test in `../handler`, which is control 2: that goes red with
// or without the second entry, because a name absent from a scanned package and a name in an
// unscanned one are indistinguishable to this check. A control has to fire against the body
// you are asking about; the same trap the M4 fold table records for byte-identical query
// bodies, in a different costume.
//
// Control 8's "SIX" is left exactly as it was measured at `ad6c63d9` and is NOT updated here,
// because it is a receipt for a run that happened, not a live count — rewriting it would erase
// the evidence rather than refresh it. Re-running it today yields SEVEN, not six:
// ListAllCLITokensForAdmin joined the `../handler`-pinned set in the wave-3 integration merge.
// Recorded as an addition so a re-runner reconciles the difference instead of concluding the
// record was wrong; the CONTROL is the durable claim and the numeral is only its receipt.
//
// Control 6 is the one worth understanding rather than counting: it proves the third sentinel
// is WIRED, not merely declared. Without it, a declaredGap that had silently dropped
// unassertedPin would demand a test function literally named "EXERCISED-UNASSERTED" — and the
// row would go red for a reason no reader would connect to the cause.
//
// 🔴 AND A RED IS NOT AUTOMATICALLY THE RED YOU WANTED. Controls 4 and 5 first "passed" on a
// COMPILE error the mutation had introduced, which is a red that proves nothing about the
// check under test — the same shape as a live-DB fold that stops the package building. Each
// control now asserts its own message and treats a build failure as an invalid run. The first
// attempt also diffed "did the mutation apply" against HEAD, which already differed by every
// uncommitted line, so that check could not have reported a failure: it is diffed against a
// copy-aside now. Both are the standing rule that a VERIFICATION step needs its own positive
// control, failing inside the controls written to enforce it.
//
// If you change the matching below, re-run them — and when you do, A CONTROL RUN MUST ASSERT
// `build-failed=no` AND THE PRESENCE OF `--- FAIL`, not merely a non-zero exit. This is the
// requirement, stated in the tree, because the fix that produced it lived only in a scratch
// script and in prose: nothing here forces the next person to check, and a mutation that
// breaks the build exits non-zero and reads exactly like a control that fired. Two of the
// controls above "passed" that way before anyone looked. A run that cannot distinguish
// "the check caught it" from "the package did not compile" has not run a control.
// ---------------------------------------------------------------------------------------

// unpinnedPin is the sentinel for "no test executes this query, and here is why".
const unpinnedPin = "UNPINNED"

// unassertedPin is the sentinel for "a live test EXECUTES this query, and nothing asserts
// what it did". See the header for why this is a third state rather than a shade of either
// other one, and why it is the more dangerous of the two gaps.
const unassertedPin = "EXERCISED-UNASSERTED"

// declaredGap reports whether a pin is one of the two sentinels — both legal, both green,
// both requiring a written reason. Kept as one predicate so a future third sentinel cannot be
// added to the reason check and forgotten in the test-function-exists check, which would
// silently start demanding a test function named "EXERCISED-UNASSERTED".
func declaredGap(pin string) bool { return pin == unpinnedPin || pin == unassertedPin }

// queryPin is one declared row. `pin` is the Go test function that exercises the query, or
// one of the sentinels; `why` explains a sentinel row (required) and records HOW a pinned row
// is reached when that is not obvious from the test's name (optional).
type queryPin struct {
	query string
	file  string
	pin   string
	why   string
}

// inventoryQueryFiles are the .sql files this inventory covers. Adding a file here is what
// widens the scope; the test below fails if one of them is missing or yields no queries.
// Widen ONE FILE AT A TIME, with the call sites open — see the header.
var inventoryQueryFiles = []string{
	// the judge family, where this started
	"dispositions.sql",
	"judge.sql",
	"judge_bulk_disposition.sql",
	"judge_issue_close.sql",
	"judge_recommendations.sql",
	// widened by risk, one file at a time
	"review_issues.sql",
	"selfimprove.sql",
	"cli_tokens.sql",
	"notifications.sql",
	"agent_memory.sql",
	"user_vaults.sql",
	"vault_material.sql",
	"settings.sql",
	// PRD #71 M4 — the ci-autofix loop guard
	"ci_autofix.sql",
	// PRD #333 M1 — the incidental-findings store (full query set)
	"findings.sql",
	// PRD #3454 instance maintenance mode
	"intake_pause.sql",
	// PRD #3250: widened for the run_override_unavailable park and its message
	"credential_disabled.sql",
	// Issue #4007 slice A — the terminal preservation store
	"terminal_preservation.sql",
	// Issue #4257 — the checkpoint-publication-withheld fact
	"checkpoint_publication.sql",
	// Issue #4207 — automatic hibernation of idle workers (its own file: the rest of
	// hibernation.sql is not inventoried)
	"hibernation_auto.sql",
}

// inventoryPackages are the directories, relative to this one, whose *_test.go files are
// parsed for the declared test function names. A pin living outside these fails with a
// message saying so rather than silently passing.
//
// A package belongs in this list exactly when some pin's `test` names a test DECLARED in that
// package — NOT when the package merely happens to have live-DB tests. internal/workersvc, for
// one, has had many `func Test*LiveDB(` functions all along, but no pin ever needed to name one:
// every query was pinned to a test in internal/store or internal/handler. PRD #1184 M1 (admin
// "All users" judge aggregate) is the first time a pin must name a workersvc test —
// ListJudgeRecommendationRowsAll and ListJudgeTriageRowsAll are reached only through
// svc.AdminJudge*, and the truthful pin for them names TestAdminJudgeAggregateLiveDB, which is
// declared in ../workersvc. So ../workersvc is added here so those two pins can name a REAL test
// rather than a sentinel/declared-gap row. Re-run
// `rg -l 'func Test.*LiveDB\(' internal/ cmd/ | xargs -n1 dirname | sort -u` to see which dirs
// HAVE live-DB tests, but remember the trigger is a pin, not that list.
//
// 🔴 WHEN A PIN MUST NAME A TEST IN A NOT-YET-LISTED PACKAGE, EXTEND THIS LIST — DO NOT WRITE A
// SENTINEL ROW. A truthful pin naming a test in internal/poller, internal/forgesvc,
// internal/schedsvc or cmd/uzi fails the existence check below, and the cheapest way out is to
// record the query as a declared gap, which is a lie that reads as an audit — the exact failure
// this file exists to prevent. The failure message names this remedy FIRST for that reason.
// (../workersvc was added exactly this way in PRD #1184 M1; do the same for the next package.)
// A package having live-DB tests is NOT itself the trigger: internal/forgesvc and internal/schedsvc
// both have live-DB tests today and are correctly ABSENT here, because no pin names a test in them.
//
// A package is added when the row that needs it exists, in that commit — never pre-extended,
// because the check that proves an extension works is "a truthful pin naming a real test in the
// newly-covered package goes green", and with no such test there is no truthful pin to write.
//
// The store-layer queries reached only through middleware (cli_tokens.sql) are pinned by
// handler tests, because those drive the REAL router — middleware included — rather than
// calling handlers directly. That is why widening to cli_tokens.sql needed no new package.
var inventoryPackages = []string{".", "../handler", "../workersvc"}

// queryInventory is the declaration. Every row was verified by opening the call site named in
// `why`; none was inferred.
var queryInventory = []queryPin{
	{"RecordRunCheckpointWithheld", "checkpoint_publication.sql", "TestCheckpointWithheldOrderRuleLiveDB",
		"issue #4257; the fence refusals are TestCheckpointWithheldFenceRefusalsLiveDB and the delayed-older-report " +
			"race is TestCheckpointPublicationServerOrderingLiveDB (../handler). Direct call through the f.set helper " +
			"(../workersvc checkpoint_publication_livedb_test.go)"},
	{"ClearRunCheckpointWithheld", "checkpoint_publication.sql", "TestCheckpointWithheldOrderRuleLiveDB",
		"issue #4257; direct call through the f.clear helper (../workersvc checkpoint_publication_livedb_test.go), " +
			"fence refusals in TestCheckpointWithheldFenceRefusalsLiveDB, delayed old clear in " +
			"TestCheckpointPublicationServerOrderingLiveDB (../handler)"},
	{"UpsertRecommendationDisposition", "dispositions.sql", "TestRecommendationDispositionsLiveDB",
		"direct call, recommendation_dispositions_integration_test.go:108"},
	{"SystemDismissDeniedCLIRecommendation", "dispositions.sql", "TestPostReviewAutoDismissesDeniedCLILiveDB",
		"issue #167 net; reached through svc.PostReview → autoDismissDeniedCLIRecommendations " +
			"(../handler denied_cli_dismiss_livedb_test.go), which asserts the denied_cli row it writes"},
	{"DeleteRecommendationDisposition", "dispositions.sql", "TestRecommendationDispositionsLiveDB",
		"direct call, recommendation_dispositions_integration_test.go:243"},
	{"ListDispositionsForReview", "dispositions.sql", "TestRecommendationDispositionsLiveDB",
		"reached through the listDispositions helper (:260), called at :225 — NOT visible to a body scan"},
	{"ListJudgeTriageRowsForUser", "dispositions.sql", "TestJudgeTriageRowsForUserAreCoordinateScopedLiveDB",
		"the coordinate-scoping pin; also called directly by TestRecommendationDispositionsLiveDB:183"},
	{"ListJudgeTriageRowsAll", "dispositions.sql", "TestAdminJudgeAggregateLiveDB",
		"PRD #1184 M1 admin \"All users\" triage aggregate — no user predicate. Reached through " +
			"svc.AdminJudgeTriageStats in ../workersvc (added to inventoryPackages for this); the test " +
			"asserts the cross-user tally is reachable and non-empty over the shared DB"},
	{"CreateJudgeRun", "judge.sql", "TestJudgeQueriesLiveDB",
		"direct call, judge_integration_test.go:65 (TestClaimRunDockerRepoAllowlistLiveDB also calls it, but only as fixture setup)"},
	{"GetActiveJudgeRunForWorkerTarget", "judge.sql", "TestJudgeQueriesLiveDB",
		"direct call, judge_integration_test.go:91"},
	{"LastJudgeEnqueuedAt", "judge.sql", unpinnedPin,
		"PRD #69 M5 Gate 5 cooldown lookup (read-only MAX(created_at) over kind='judge'). No " +
			"store-package live-DB test executes it: its logic is exercised through the workersvc " +
			"Store fake in judge_m5_test.go (TestJudgeCooldownGuard / TestJudgeSpendGuardsFailOpen), " +
			"which pins the enqueue-gate behaviour — within/outside window, NULL last, fail-open — " +
			"but not the SQL against a real row. A simple aggregate with no partial index or " +
			"ordering to regress, so a live-DB pin would add little; UNPINNED with this reason."},
	{"CountJudgesSince", "judge.sql", unpinnedPin,
		"PRD #69 M5 Gate 5 daily-budget count (read-only COUNT(*) over kind='judge' AND " +
			"created_at > @since). Same as LastJudgeEnqueuedAt: exercised via the workersvc Store " +
			"fake in judge_m5_test.go (TestJudgeDailyBudgetGuard, which also asserts the rolling-24h " +
			"@since the caller passes), not by a store-package live-DB test. UNPINNED with this reason."},
	{"GetActiveJudgeRunForTarget", "judge.sql", "TestJudgeQueriesLiveDB",
		"direct call, judge_integration_test.go — the \"pending judge\" subtest (PRD #119 M1). " +
			"The pin is the predicate↔index equivalence, not mere reachability: the subtest " +
			"asserts an active judge IS found (queued AND a non-queued active status, so a " +
			"queued-only narrowing reddens) and that each of completed/failed/cancelled is NOT " +
			"(ErrNoRows), which is the uq_runs_one_active_judge_per_target active set spelled " +
			"out one status at a time. It also pins the target scoping (a judge pointed at " +
			"ANOTHER run is not returned), the kind term (an ACTIVE NON-judge run carrying this " +
			"target_run_id is not returned — legal to insert, since runs_kind_shape requires " +
			"target_run_id on a judge row but forbids it on no other kind, and the partial index " +
			"does not cover it) and the projection (status + created_at read back). Every term " +
			"of the WHERE — each of the three terminal statuses, the target equality and " +
			"kind = 'judge' — lands on a distinct assertion when folded"},
	{"ListToolTraceForRun", "judge.sql", "TestJudgeQueriesLiveDB",
		"direct call, judge_integration_test.go — a RENAME of ListToolResultPayloadsForRun, " +
			"not an arrival (PRD #121 M3 widened it to kind IN (tool_use, tool_result) and " +
			"projected seq). The pin got stronger with the rename: it was a bare row-count, " +
			"and now asserts the kind filter, the projection and the ASC ordering, so a " +
			"fold of ORDER BY seq ASC → DESC reddens it. It did not before — the old query " +
			"returned [][]byte and threw the ordering guarantee away at the type boundary"},
	{"ListRunInputsForRun", "judge.sql", "TestListRunInputsForRunLiveDB",
		"WAS the one UNPINNED row, and this mechanism is how it was found — it named a query " +
			"nobody was looking at, outside the work that motivated the inventory. Now pinned by " +
			"judge_trace_inputs_integration_test.go: run scoping, every kind (not just follow_up), " +
			"oldest-first, and the cap taking the OLDEST n. FOUR folds, each RED, hitting THREE " +
			"distinct assertions: ORDER BY id DESC and a cap-from-the-wrong-end subquery isolate " +
			"the order and the cap; a neutered run predicate and a follow_up-only filter both land " +
			"on the same row-count check. NOT covered, and the fixture cannot cover it: " +
			"consumed_at and created_at (see the note at the fixture)."},
	{"UpsertRunReviewWithRecommendations", "judge.sql", "TestJudgeQueriesLiveDB",
		"direct call, judge_integration_test.go:103"},
	{"GetRunReviewForTarget", "judge.sql", "TestJudgeQueriesLiveDB",
		"direct call, judge_integration_test.go:140"},
	{"GetJudgeRunUsageForTarget", "judge.sql", "TestJudgeQueriesLiveDB",
		"direct call, judge_integration_test.go: asserts judge_run_id resolves and the " +
			"run_usage_totals LEFT JOIN yields NULL usage for a judge with no run_usage row"},
	{"ListRecommendationsForReview", "judge.sql", "TestJudgeQueriesLiveDB",
		"direct call, judge_integration_test.go:147"},
	{"RecordJudgeSkip", "judge.sql", "TestJudgeSkipRecordedOnCredentialRefusalLiveDB",
		"issue #3257: reached through svc.maybeEnqueueJudge -> recordJudgeSkipMode in ../workersvc; the " +
			"test asserts the harness/reason row per refusal. Its NOT EXISTS (no row once any judge " +
			"exists) is pinned by TestJudgeSkipLateWriterLiveDB in the same file"},
	{"RecordJudgeSkipOnce", "judge.sql", "TestRejectFanOutCommitBoundariesLiveDB",
		"issue #4868: written by recordJudgeSkipMode(once) in ../workersvc; the pinned subtest " +
			"calls recordJudgeSkipMode(once) directly (concurrent first-time refusals keep one row " +
			"with the first committer's reason); the replay path to it is covered by " +
			"TestRejectFanOutDefinitiveOutcomesLiveDB"},
	{"TargetHasJudgeRunOrSkip", "judge.sql", "TestRejectFanOutCommitBoundariesLiveDB",
		"issue #4868: the outer pre-check and the in-lock check of judgeEnqueueOutcome(firstJudgeOnly) " +
			"in ../workersvc; subtests pin that an existing judge stops the attempt before the create " +
			"and that a judge completed after the pre-check still blocks a second judge"},
	{"DeleteJudgeSkipForTarget", "judge.sql", "TestJudgeRerunClearsSkipInSameCommitLiveDB",
		"issue #3257: reached through svc.RerunJudge -> lockJudgeTargetForCreate in ../workersvc; " +
			"the test asserts zero judge_skips rows once the rerun's judge exists"},
	{"GetJudgeSkipForTarget", "judge.sql", "TestJudgeSkipRecordedOnCredentialRefusalLiveDB",
		"issue #3257: direct call in the wantSkip helper of ../workersvc/judge_skip_livedb_test.go, " +
			"which asserts the harness and reason read back"},
	{"LockRunForJudge", "judge.sql", "TestJudgeTargetLockIsAdvisoryLiveDB",
		"issue #3257: reached through lockJudgeTargetForCreate in ../workersvc; the test asserts the " +
			"granted advisory lock on the target key in pg_locks while the judge insert is open. " +
			"TestJudgeSkipLateWriterLiveDB pins that the skip writer blocks on it"},
	{"CurrentTransactionIsolation", "judge.sql", "TestJudgeCreateIsolationGuardFailsClosedLiveDB",
		"issue #3257: reached through lockJudgeTargetForCreate in ../workersvc; the test runs both " +
			"creation paths at REPEATABLE READ and asserts no judge (the rerun now fails closed when " +
			"createRunAtomic forces READ COMMITTED, its 25001 mapped to store.ErrTerminalConsumerGateIsolation, " +
			"issues #4488 and #4540)"},
	{"ListOwnedRecommendationsForCoords", "judge_bulk_disposition.sql", "TestBulkDispositionFiledMemberIsNotOpenLiveDB",
		"named in NO test source: reached via handler.BulkSetDispositions -> workersvc. This pin is " +
			"the one whose folds are recorded — dropping the filed-issues join's coordinate half " +
			"reddens it (updated=0), as does neutering filed_settled (updated=2)"},
	{"UpsertDispositionsForResolvedCoords", "judge_bulk_disposition.sql", "TestBulkDispositionFansOutAcrossRunsLiveDB",
		"named in NO test source: the write half of the same handler path; the test asserts the " +
			"fan-out landed by reading recommendation_dispositions back from the table"},
	{"ListRecommendationsForCoordsAll", "judge_bulk_disposition.sql", "TestAdminMarkDoneFansOutOpenMembersLiveDB",
		"PRD #1184 M2 admin cross-user resolve — NO user predicate. Reached through " +
			"svc.AdminMarkDone in ../workersvc; the test seeds the SAME coordinate under two owners plus " +
			"a filed and an already-disposed member, and asserts updated=3 (only the three OPEN members " +
			"across both owners, proving the missing user predicate AND the todo filter)"},
	{"UpsertAdminDispositionsForResolvedCoords", "judge_bulk_disposition.sql", "TestAdminMarkDoneDoNothingProtectsHumanVerdictLiveDB",
		"PRD #1184 M2 admin done write — status='done'/set_via='admin', ON CONFLICT DO NOTHING. " +
			"Called DIRECTLY (bypassing the Go todo filter to model the race) against a coordinate that " +
			"already carries a human 'dismissed': asserts execrows=0 and the human verdict unchanged, so " +
			"relaxing DO NOTHING to DO UPDATE reddens it. TestAdminMarkDoneFansOutOpenMembersLiveDB also " +
			"pins the set_via='admin'/set_by_user_id=<admin> stamp through svc.AdminMarkDone"},
	{"DeleteAdminDispositionsForCoords", "judge_bulk_disposition.sql", "TestAdminUndoRemovesOnlyAdminRowsLiveDB",
		"PRD #1184 M2 admin undo — deletes only set_via='admin' rows on a coordinate across users. " +
			"Reached through svc.AdminUndoDone in ../workersvc; the test marks two owners done via admin " +
			"and leaves a THIRD owner's human 'done' on the same coordinate, then asserts the undo removes " +
			"exactly the two admin rows (updated=2) and the human 'done' survives — so dropping the " +
			"set_via='admin' predicate would over-delete and redden it"},
	{"ListFiledIssueCloseEdges", "judge_issue_close.sql", "TestJudgeBacklogProjectsEveryColumnLiveDB",
		"direct call, judge_recommendations_integration_test.go:492"},
	{"ApplyFiledIssueCloseEdge", "judge_issue_close.sql", "TestJudgeBacklogProjectsEveryColumnLiveDB",
		"direct call, judge_recommendations_integration_test.go:507"},
	{"ListJudgeRecommendationRowsForUser", "judge_recommendations.sql", "TestJudgeBacklogProjectsEveryColumnLiveDB",
		"direct call, judge_recommendations_integration_test.go:521 — the M1 read model, also " +
			"exercised by the anchor/recency/tenant tests in the same file"},
	{"ListJudgeRecommendationRowsAll", "judge_recommendations.sql", "TestAdminJudgeAggregateLiveDB",
		"PRD #1184 M1 admin \"All users\" aggregate read — NO user predicate. Reached through " +
			"svc.AdminJudgeRecommendationBacklog in ../workersvc (added to inventoryPackages for this). " +
			"The test seeds two owners on ONE coordinate and asserts user_count 2 (proving the missing " +
			"user predicate), the run-count/rollup, the SQL LIMIT cap binding (Truncated over a >cap " +
			"seed), and that no owner/run/review id or run title reaches the serialized response"},
	{"NewestOpenOccurrenceForCoord", "judge_recommendations.sql", "TestAdminFileJudgeIssueResolvesAtFileTimeLiveDB",
		"PRD #1184 M3 admin filing resolve — the SINGLE newest OPEN occurrence of a (category, target) " +
			"coordinate across ALL users, NO user predicate. Reached through svc.AdminNewestOpenOccurrence " +
			"from the admin draft/file handlers (../handler). The pin folds the newest-resolution: the test " +
			"seeds occurrence A, drafts it, then seeds a NEWER review B on the SAME coordinate and files — " +
			"asserting the filed link lands on B (so ORDER BY updated_at DESC → the newest reddens if flipped) " +
			"and A stays open. The open predicate's two halves are folded SEPARATELY, one test each: the " +
			"f.filed_at IS NULL half by TestAdminFileJudgeIssueNewestOccurrenceLiveDB (files the newest, then " +
			"asserts the next resolve returns the older STILL-OPEN occurrence, not the just-filed one), and the " +
			"d.status IS NULL half by TestAdminJudgeIssueDraftExcludesDisposedLiveDB (disposes the only " +
			"occurrence, then asserts the draft 404s — filing never writes a disposition, so only that test " +
			"reddens if AND d.status IS NULL is dropped)"},
	{"ListJudgeTriageRowsForRuns", "judge_recommendations.sql", "TestJudgeRunTodoTriageRowsAreCoordinateScopedLiveDB",
		"direct call, judge_recommendations_integration_test.go:1106"},

	// ── review_issues.sql — the claim-first filing path (PRD #68) ──────────────────────
	// All five are pinned by one live test that walks the whole claim → settle → re-judge →
	// revert → sweep sequence. That is not five separate pins of equal strength: they share a
	// fixture, and a single early Fatalf takes the rest of the sequence with it.
	{"ClaimRecommendationFiledIssue", "review_issues.sql", "TestRecommendationFiledIssuesLiveDB",
		"direct call, recommendation_filed_issues_integration_test.go:88. Discriminating in both " +
			"directions: the first claim must win, a SECOND claim on the same coordinate must " +
			"return pgx.ErrNoRows (:95, the ON CONFLICT DO NOTHING), and two duplicate improve_uzi " +
			"target='' recommendations must collapse to ONE row (:105) rather than fan out"},
	{"SettleRecommendationFiledIssue", "review_issues.sql", "TestRecommendationFiledIssuesLiveDB",
		"direct call, :115 asserts n=1, and :124 asserts a RE-settle affects 0 rows — the " +
			"filed_at IS NULL guard, which is what makes the handler's created-with-warning path " +
			"reachable rather than a forge retry"},
	{"RevertRecommendationFiledIssue", "review_issues.sql", "TestRecommendationFiledIssuesLiveDB",
		"direct call, :173, then :176 asserts the row is GONE and :179 that the coordinate is " +
			"claimable again. NOT covered: the `AND filed_at IS NULL` guard, which is what stops a " +
			"late revert destroying a SETTLED link — no test reverts a settled row"},
	{"ListFiledIssuesForReview", "review_issues.sql", "TestRecommendationFiledIssuesLiveDB",
		"reached through the listFiled helper (:312), called at :131 and :155 — NOT visible to a " +
			"body scan. The :155 call is the load-bearing one: it asserts the filed link SURVIVES a " +
			"re-judge with the same id, which is the whole reason the link lives in its own table. " +
			"NOT covered: the ORDER BY (settled first, NULLS LAST) — every fixture has one row"},
	{"SweepStrandedRecommendationClaims", "review_issues.sql", "TestRecommendationFiledIssuesLiveDB",
		"direct call. The table-wide `swept != 1` this row used to flag is FIXED: it now asserts " +
			"three fixture-scoped facts (stranded row reaped, FRESH claim survives, settled row " +
			"untouched) with `swept >= 1` kept only as a floor. Folded both directions — `<`->`>` " +
			"reddens the reap check, an always-true cutoff reddens the survives check, each alone. " +
			"NOT covered: `filed_at IS NULL` in isolation, which the settled-row check reaches only " +
			"because that row is also filing_since NULL"},

	// ── selfimprove.sql — the self_improve run producer (PRD #590 M2 deleted the engine;
	//    the relocated schedsvc.fireSelfImprove and the run kind stay) ──────────────────
	{"CountActiveSelfImproveRunsForRepo", "selfimprove.sql", unpinnedPin,
		"PRD #590 M1 — the per-repo active-run pre-check the relocated schedsvc.fireSelfImprove " +
			"path uses. No live-DB test in internal/store or internal/handler executes it: its only " +
			"caller is schedsvc.fireSelfImprove, exercised by the schedsvc unit tests against a fake " +
			"Store (schedsvc is not in inventoryPackages and has no live-DB test). Its `repo_id = @repo_id " +
			"AND status NOT IN (completed,failed,cancelled)` predicate is the per-repo scoping that the " +
			"00158 partial index also enforces at insert; a live pin belongs with a future integration " +
			"test, recorded here rather than left silent"},
	{"ListOpenImproveUziRecommendationsForUser", "selfimprove.sql", "TestRecommendationFiledIssuesLiveDB",
		"PRD #590 M2 made this the sole improve_uzi backlog query (the instance-wide " +
			"ListOpenImproveUziRecommendations was deleted with the engine). Reached through the " +
			"openImproveUziTargets(userID) helper — NOT visible to a body scan. That helper's calls in " +
			"TestRecommendationFiledIssuesLiveDB pin the PRD #68 Decision 12 exclusion in both " +
			"directions (present before any claim, absent while CLAIMED, absent after a re-judge); " +
			"TestRecommendationDispositionsLiveDB pins the PRD #94 Decision 9 exclusion through the same " +
			"helper; and TestFiledIssueCloseAutoDonesOnceLiveDB calls it directly at " +
			"judge_issue_close_livedb_test.go. NOT pinned by any of these: the `rv.user_id = @user_id` " +
			"owner scope itself — every fixture uses one user, so a fold that dropped the JOIN would " +
			"still pass"},
	{"RecentSelfImproveMRRunsForRepo", "selfimprove.sql", "TestRecentSelfImproveMRRunsForRepoLiveDB",
		"PRD #686 D12/M9 — the bounded candidate query feeding the forge-sourced open-MR cap " +
			"(D10) and the picker's open-MR context (D11/M10). " +
			"TestRecentSelfImproveMRRunsForRepoLiveDB (recent_self_improve_mr_runs_livedb_test.go) " +
			"seeds discriminating rows — a NULL-mr_iid self_improve run, an issue-kind run carrying " +
			"an MR, and a self_improve+MR run on a DIFFERENT repo — and asserts the result is EXACTLY " +
			"the target repo's self_improve runs with mr_iid IS NOT NULL, ordered created_at DESC and " +
			"bounded by the LIMIT. A fold that dropped the kind, repo_id, mr_iid-not-null, ordering, " +
			"or LIMIT clause reddens it"},
	{"CreateSelfImproveRun", "selfimprove.sql", unpinnedPin,
		"No live test executes it. Every caller path is faked: schedsvc/scheduler_test.go drives " +
			"fireSelfImprove against a fakeRuns, and workersvc.Service.CreateSelfImproveRun " +
			"(self_improve.go) is reached from no live-DB test. So the INSERT has never run against " +
			"the real schema — including the self_improve kind-shape CHECK and the per-repo " +
			"uq_runs_one_active_self_improve partial index (00158), which is the guard that stops a " +
			"double-create onto the fixed branch. The 23505 handling is asserted against a fake that " +
			"RETURNS 23505; nothing has made Postgres produce one"},
	{"MarkImproveUziRecommendationsAddressed", "selfimprove.sql", unpinnedPin,
		"No live test executes it — only the fake Store in schedsvc/scheduler_test.go. It is a WRITE " +
			"with two guards nothing has exercised against a database: `category = 'improve_uzi'` " +
			"and `addressed_by_run_id IS NULL`. Losing the second makes a concurrent stamp " +
			"non-idempotent; losing the first stamps addressed_by_run_id onto rows of other " +
			"categories, which silently removes them from every backlog that filters on it"},

	// ── cli_tokens.sql — the bearer-credential path ────────────────────────────────────
	// These live in internal/store but are reached ONLY through internal/middleware and
	// internal/handler. The pins are handler live-DB tests that drive h.Routes(), so the
	// middleware runs for real — mechanism 1 (cross-package indirection) at its strongest:
	// not one of these seven names appears in any test source.
	{"GetCLITokenByHash", "cli_tokens.sql", "TestCLIExpiredRevokedReject401LiveDB",
		"named in NO test source: reached via middleware/cli_auth.go:53 on every Bearer request. " +
			"This pin is the FAIL-CLOSED half — a past-expiry token and a revoked token are both " +
			"401, with a valid token of the same user asserted 200 first so the 401 is the predicate " +
			"and not a broken fixture. Every other bearer test in the CLI suite exercises the " +
			"accepting half"},
	{"CreateCLIToken", "cli_tokens.sql", "TestCLIAuthFlowMintOnceLiveDB",
		"named in NO test source: reached via handler/cli_auth_flow.go:293 (device-auth claim). A " +
			"producer -> consumer pin rather than a status-code one — cli_auth_flow_livedb_test.go" +
			":133 uses the minted token as a real Bearer credential and asserts 200, so the row this " +
			"INSERT wrote must satisfy GetCLITokenByHash. TestCLIAdminROMintGateLiveDB also reaches " +
			"it through the other caller (cli_tokens.go:147) but asserts only the 201"},
	{"RevokeCLIToken", "cli_tokens.sql", "TestCLICRUDBearerRejectAndOwnerScopeLiveDB",
		"named in NO test source: reached via handler/cli_tokens.go:186. Pins the OWNER half of " +
			"`WHERE id = @id AND user_id = @user_id` in both directions — an attacker deleting the " +
			"victim's token id gets 404 (zero rows), and the owner's own delete of that SAME id then " +
			"gets 204, which is what proves the 404 was the scoping and not a missing row"},
	{"RevokeAllCLITokens", "cli_tokens.sql", "TestCLIRevokeAllLiveDB",
		"named in NO test source: reached via handler/cli_tokens.go:208. Caller-scoped in both " +
			"directions: the caller's two tokens end 2/2 revoked while a second user's stays 0, and " +
			"a repeated call is asserted idempotent"},
	{"ListCLITokens", "cli_tokens.sql", unpinnedPin,
		"No live test executes it, and this is the case that looks covered. `GET /api/me/cli-tokens` " +
			"appears in the CLI live-DB suite exactly once — cli_auth_livedb_test.go:593, inside the " +
			"table asserting CRUD verbs are cookie-only — where RequireAuth returns 401 BEFORE the " +
			"handler runs. So the route has a live test and the query has never executed. Its " +
			"`WHERE user_id = @user_id` is the only thing keeping one user's token list " +
			"(token_prefix, last_used_at, last_used_ip — the whole forensic surface) out of " +
			"another's, and losing it returns 200"},
	// Arrived in the wave-3 integration merge, not on either branch alone: `feature/prd-98-t2-lim`
	// added the query and `feature/prd-98-tier2` widened the inventory to this file, and neither
	// was red by itself. This row is the mechanism working exactly as its header describes — a
	// query that ARRIVED with nobody having decided its coverage — with the twist that the arrival
	// was a MERGE rather than a commit, which no single branch's gate could have caught.
	{"ListAllCLITokensForAdmin", "cli_tokens.sql", "TestAdminCLITokenInventoryIsFactoryWideAndLeaksNoCredentialLiveDB",
		"named in NO test source: reached via handler/cli_tokens.go:226. THE ONLY ROW IN THIS FILE " +
			"WHOSE PIN IS THE ABSENCE OF AN OWNER PREDICATE — every neighbour above pins a `WHERE " +
			"user_id = @user_id` that must hold, and this one pins that there is none. The test seeds " +
			"two owners and Fatalfs on `len(got) != len(fixtures)` with 'a per-user-scoped query would " +
			"look exactly like this', which is what makes a re-scoped query red rather than merely " +
			"shorter. Also pins the explicit projection as a SECURITY boundary and does it on the RAW " +
			"RESPONSE BYTES, not the DTO's shape: plaintext token, the base64 of its sha256 (what a " +
			"[]byte token_hash marshals to if the projection regains the column), and the literal " +
			"`token_hash` / `\"token\"` keys are each asserted absent — a struct-field check would pass " +
			"against a handler that re-marshalled the store row. owner_email pins the users JOIN to the " +
			"OWNER, not merely to the presence of an address: the assertion is an EQUALITY against the " +
			"deterministic `cli-<user-uuid>@e2e` cliSeedUser writes, so a wrongly-attributed row reddens. " +
			"That clause first landed on the strength of a shape check (`!= \"\" && contains \"@\"`) and " +
			"WAS FALSE — folding this query's JOIN to `ON true` vetted clean, turned 10 rows into 40 and " +
			"still passed, because every seeded address has the same shape. Re-folded after the equality " +
			"landed (5d5d0be4 + the fix): RED at that assertion, reporting a token under a different " +
			"human's address. Note what still does NOT fire under that fold — `len(got) != len(fixtures)` " +
			"stays green, because the duplicated rows collapse in the id-keyed map. HOW MANY rows redden " +
			"is NOT a property of the fix and must not be quoted as one: two independent runs got one of " +
			"four and three of four, both honest, because `ORDER BY u.email ASC` over freshly-generated " +
			"uuids decides which row wins each id's map slot, and only ids whose winner is the wrong user " +
			"redden. The MECHANISM is the durable half. Also: " +
			"revoked-sorts-last is asserted PAIRWISE WITHIN THE FIXTURE rather than table-wide, so the " +
			"shared live database's other rows may interleave without touching it"},
	// ── notifications.sql — the pruned event log (PRD #1650 D4); durable halt rows are ──
	// read back by the Slack redelivery sweep (issue #1675) ──
	// The inbox read path (list, counts, admin all-view, mark-read) was deleted by PRD #1650
	// M2 along with its six queries. The write seam and per-user prune remain pinned here;
	// issue #2271 also retired the incidental-finding coalescing queries.
	{"PruneNotificationsForUser", "notifications.sql", "TestNotificationsPruneLiveDB",
		"direct call through the prune helper in notifications_integration_test.go, driven by " +
			"several subtests. Discriminating: under-cap keeps everything, over-cap deletes exactly " +
			"the excess, and one user's prune leaves another user's rows untouched"},
	{"InsertNotification", "notifications.sql", "TestNotificationsPruneLiveDB",
		"direct call in the 'write-seam round-trip' subtest, NOT mere fixture setup: it " +
			"inserts four, asserts a raw count(*) reads four, prunes to two, and asserts the rows " +
			"were genuinely removed. Issue #1675: TestNotificationSlackDeliveryLiveDB also drives it " +
			"with and without a slack_render"},
	{"ClaimPendingSlackNotifications", "notifications.sql", "TestNotificationSlackDeliveryLiveDB",
		"direct call across the 'claim' subtests: a row attempted just now is NOT claimed with a " +
			"long retry_after_secs and IS claimed (attempts 1 -> 2) with retry_after_secs 0; delivered, " +
			"at-max-attempts and non-durable rows are never claimed; lim=1 returns exactly one row. " +
			"PRD #4849: the claimed row's Kind is the row's own kind (the owner's Slack preference " +
			"classifies by it at redelivery)"},
	{"MarkNotificationSlackDelivered", "notifications.sql", "TestNotificationSlackDeliveryLiveDB",
		"direct call in the 'delivered row' subtest: a second call does not move slack_delivered_at, " +
			"and the delivered row is no longer claimable"},
	{"MarkNotificationSlackSuppressed", "notifications.sql", "TestNotificationSlackDeliveryLiveDB",
		"direct call in the 'suppressed row' subtest: stores reason 'preference' and sets " +
			"slack_delivered_at, a second suppress and a later MarkNotificationSlackDelivered move " +
			"neither the timestamp nor the reason, a delivered row is never relabelled suppressed, " +
			"and the suppressed row is no longer claimable"},

	// ── agent_memory.sql — pinned end to end, recorded because a table of gaps is not the ──
	// point. One live test covers all six with discriminating assertions in both directions;
	// nothing here is a declared gap, and that is a result worth having in the same list.
	{"InsertAgentMemory", "agent_memory.sql", "TestAgentMemoryLiveDB",
		"direct call, agent_memory_integration_test.go:71/:86/:92 — three entries across two users " +
			"and two repos, which is what makes the scoping assertions below able to fail"},
	{"ListAgentMemoryForUserRepo", "agent_memory.sql", "TestAgentMemoryLiveDB",
		"direct call, :98. Asserts EXACTLY the (u1,r1) entry comes back — so a lost user half or " +
			"repo half admits a neighbouring row and the length check fires. Also the read-back for " +
			"the eviction window at :134"},
	{"ListAgentMemoryForUser", "agent_memory.sql", "TestAgentMemoryLiveDB",
		"direct call, :106: exactly 2 entries (both of u1's repos, none of u2's), plus a per-row " +
			"assertion that repo_name is non-empty, which is the only thing pinning the repos JOIN"},
	{"CountAgentMemoryForRun", "agent_memory.sql", "TestAgentMemoryLiveDB",
		"direct call, :81"},
	{"EvictAgentMemoryOverCap", "agent_memory.sql", "TestAgentMemoryLiveDB",
		"direct call, :131. The strongest pin in this file: 25 rows with hand-stamped created_at, " +
			"keep 20, and the assertion names the WINDOW (newest m24, oldest survivor m05) rather " +
			"than the count — so evicting the wrong end, or the right count from the wrong order, " +
			"both fail"},
	{"DeleteAgentMemory", "agent_memory.sql", "TestAgentMemoryLiveDB",
		"direct call, :147 and :154 — owner scoping in BOTH directions: a foreign user's delete " +
			"affects 0 rows, then the owner's delete of that SAME id affects 1, which proves the 0 " +
			"was the predicate and not a missing row"},

	// ── user_vaults.sql — wrapper lifecycle, mode/epoch and lock notices ──
	// PRD #890 introduced real-database pins for the notice queries. Issue #3507
	// exercises wrapper creation, existing-wrapper reads and atomic deletion through
	// the lifecycle, alongside direct mode/epoch and migration tests. These pins
	// name executed paths, not a claim that a nearby vault-named test proves SQL.
	{"GetUserVaultState", "user_vaults.sql", "TestVaultModeMigrationBackfillLiveDB",
		"direct calls in vault_mode_livedb_test.go — existing vaultless, OIDC and inactive users " +
			"must all reload as protected with epoch zero after migration"},
	{"LockUserVaultState", "user_vaults.sql", "TestVaultModeQueriesLiveDB",
		"direct transaction-bound calls in vault_mode_livedb_test.go — one transaction holds " +
			"the user row and a competing lock attempt reaches its deadline before rollback"},
	{"LockVaultAuthState", "user_vaults.sql", "TestVaultLifecycleRoundTripLiveDB",
		"transaction-bound lifecycle calls lock current mode, epoch and password hash; wrong-password enable preserves the complete durable snapshot"},
	{"LockUserVault", "user_vaults.sql", "TestVaultLifecycleRoundTripLiveDB",
		"lifecycle transactions lock existing wrappers and observe missing wrappers before create-only enable"},
	{"AdvanceUserVaultMode", "user_vaults.sql", "TestVaultModeQueriesLiveDB",
		"direct calls in vault_mode_livedb_test.go — returned state and the subsequent locked reload " +
			"must both report the requested mode and an epoch increment of one"},
	{"CountUnprotectedUsers", "user_vaults.sql", "TestVaultModeQueriesLiveDB",
		"direct call in vault_mode_livedb_test.go — the off-user count is one beside a protected " +
			"user, independently of the protected-only legacy-secret count"},
	{"ListUsersNeedingVaultLockNotice", "user_vaults.sql", "TestVaultLockNoticeQueriesLiveDB",
		"direct call in vault_lock_notice_livedb_test.go — the PRD #890 M1 reconciler-eligibility " +
			"query, executed against real Postgres with a seeded eligible user (vault row + confirmed " +
			"Slack + a queued run) so the JOIN, the slack-deliverable gate, the pending-work EXISTS " +
			"pair, and the two closed-int COUNT subqueries all run. sqlc's type inference is not " +
			"Postgres's, so a green generate does not prove this multi-subquery SELECT executes"},
	{"ClaimVaultLockNotice", "user_vaults.sql", "TestVaultLockNoticeQueriesLiveDB",
		"direct call in vault_lock_notice_livedb_test.go — the atomic claim, executed against real " +
			"Postgres: the first claim returns the user_id row, an immediate second claim returns " +
			"pgx.ErrNoRows (the marked row no longer matches lock_notified_at IS NULL). That RETURNING-" +
			"only-when-claimed behavior is the multi-replica dedup and a fake cannot stand in for it"},
	{"ClearVaultLockNotice", "user_vaults.sql", "TestVaultLockNoticeQueriesLiveDB",
		"direct call in vault_lock_notice_livedb_test.go — the unlock re-arm, executed against real " +
			"Postgres: after a claim, ClearVaultLockNotice nulls lock_notified_at back so a re-claim " +
			"once again returns the row (proves the IS NOT NULL guard and the episode cycle)"},
	{"GetUserVault", "user_vaults.sql", "TestVaultLifecycleRoundTripLiveDB",
		"status checks reload actual wrapper presence after create, disable and re-enable on a real database"},
	{"CreateUserVaultIfAbsent", "user_vaults.sql", "TestVaultLifecycleRoundTripLiveDB",
		"create-only lifecycle transactions persist wrapped keys used by later existing-wrapper unlock; concurrent lifecycle coverage is separate"},
	{"DeleteUserVault", "user_vaults.sql", "TestVaultLifecycleRollbackLiveDB",
		"disable removes the wrapper only after conversion; an injected error after DELETE rolls back mode, ciphertext and wrapper together"},

	// ── vault_material.sql — bounded, owner-scoped crypto conversion primitives ──
	{"HasMasterVaultMaterial", "vault_material.sql", "TestVaultLifecycleRoundTripLiveDB",
		"existing-wrapper unlock executes the all-DEK fast path and then rewraps a legacy personal row plus both canonical account slots"},
	{"GetVaultMaterialTotals", "vault_material.sql", "TestVaultMaterialQueriesLiveDB",
		"direct call in vault_material_livedb_test.go — exact owned row/slot and ciphertext-byte " +
			"totals include disabled secrets and orphan canonical accounts, excluding foreign material"},
	{"LockVaultSecretMaterialBatch", "vault_material.sql", "TestVaultMaterialBatchBytesLiveDB",
		"direct call proves an exact 1 MiB prefix; the Queries test independently asserts the " +
			"64-row cap, NULL initial cursor including zero UUID, keyset tail, owner scope and row locks"},
	{"LockVaultAccountMaterialBatch", "vault_material.sql", "TestVaultMaterialBatchBytesLiveDB",
		"direct call proves the combined live/recovery 1 MiB bound and exclusion of oversized " +
			"pairs; the Queries test covers 64 slots, owner scope, keyset tail, locking and empty recovery"},
	{"ResealVaultSecretMaterial", "vault_material.sql", "TestVaultMaterialQueriesLiveDB",
		"direct calls reject foreign ownership, then change ciphertext/discriminator while a " +
			"JSON snapshot asserts every non-crypto column is preserved"},
	{"LockVaultEnvConnectionsKeyShare", "vault_material.sql", "TestVaultEnvFenceBlocksRepoAndConnectionDeleteLiveDB",
		"direct call inside a transaction, then a second transaction's NOWAIT connection lock and a " +
			"DeleteForgeConnectionForUser under lock_timeout fail 55P03; TestRunEnvVarQueriesLiveDB asserts " +
			"the owner's env-bearing connection is the only id returned"},
	{"LockVaultEnvReposKeyShare", "vault_material.sql", "TestVaultEnvFenceBlocksRepoAndConnectionDeleteLiveDB",
		"direct call inside a transaction, then DeleteRepoForUser under lock_timeout fails 55P03 and " +
			"succeeds once the transaction commits; TestRunEnvVarQueriesLiveDB asserts the returned ids"},
	{"ListVaultEnvMaterialCandidates", "vault_material.sql", "TestRunEnvVarQueriesLiveDB",
		"direct call — owner scope, ascending id order, the keyset tail, and that listing takes no row " +
			"lock; the 64-row and 1 MiB window bounds mirror the secret batch and are not separately asserted"},
	{"LockVaultEnvMaterialBatch", "vault_material.sql", "TestRunEnvVarQueriesLiveDB",
		"direct call — locks exactly the given ids for the owner in ascending order (a foreign owner's " +
			"ids and an unknown id yield no row) and a second connection's FOR UPDATE NOWAIT on a locked " +
			"row fails 55P03, over live, retired and pending-deletion run_env_vars rows"},
	{"ResealVaultEnvMaterial", "vault_material.sql", "TestRunEnvVarQueriesLiveDB",
		"direct calls reject a foreign owner, then change ciphertext/discriminator while a JSON " +
			"snapshot asserts every non-crypto column is preserved"},
	{"ResealVaultAccountMaterial", "vault_material.sql", "TestVaultMaterialQueriesLiveDB",
		"direct calls reject foreign ownership, update both slot discriminators together, retain " +
			"empty recovery pairing and preserve every non-crypto column including revisions/generation"},

	// ── settings.sql — the write path and the plain read are pinned; the LOCK is not ──
	{"GetVaultPolicy", "settings.sql", "TestVaultModeQueriesLiveDB",
		"direct calls in vault_mode_livedb_test.go — only exact optional permits optional mode; " +
			"missing and invalid policy rows fail closed to required. The admission-lock test also " +
			"reads the policy in a separate statement after the settings writer commits"},
	{"DeleteAppSettings", "settings.sql", unpinnedPin,
		"PRD #590 M2 — retires the legacy selfimprove_* keys after the boot-migration materializes " +
			"the self_improve schedule row. Its only caller is schedsvc.MigrateLegacySelfImprove, which " +
			"no live-DB test in inventoryPackages drives (schedsvc is not an inventory package and the " +
			"migration is exercised only by future LiveDB tests). Its `key = ANY(@keys)` delete has " +
			"never run against the real schema; a live pin belongs with a boot-migration integration test"},
	{"UpsertAppSetting", "settings.sql", "TestSlackBotTokenSealedAtRestLiveDB",
		"direct call, slack_integration_test.go:191 (1 execution). Discriminating rather than " +
			"incidental: the test writes a sealed Slack bot token through it, then reads the row " +
			"back with raw SQL and asserts the stored value neither equals nor contains the token, " +
			"decodes as base64, and has no plaintext in the ciphertext"},
	{"ListAppSettings", "settings.sql", "TestSlackBotTokenSealedAtRestLiveDB",
		"2 executions in that test, reached through settings.New(q,0).AdminView() at :215 — NOT a " +
			"direct call, so a body scan sees the constructor and not the query. The AdminView it " +
			"builds is then asserted three ways (secret reported configured, the secret key absent " +
			"from Values, and no token or ciphertext bytes anywhere in the rendered struct), so the " +
			"rows this query returns are what those assertions are about"},
	{"ListAppSettingsForUpdate", "settings.sql", unpinnedPin,
		"0 executions. Its only caller is handler/settings.go:203, inside the settings PUT " +
			"transaction, and no live test drives that route. The `FOR UPDATE` is the entire " +
			"difference from ListAppSettings above: it row-locks so a concurrent PUT blocks and " +
			"reads this writer's committed values, which is what closes PRD #19 M2's cross-key " +
			"uzi_label != autopilot_label TOCTOU. A lock that is never taken under contention is a " +
			"lock nothing has tested — and like the vault's ON CONFLICT, it is a property no fake " +
			"can exhibit, because a fake has no transactions"},

	// ── ci_autofix.sql — the ci-autofix loop guard (PRD #71 M4) ────────────────────────
	// All seven are pinned by one live test, TestCIAutofixLiveDB, verified green against
	// a throwaway Postgres 17 on 2026-08-10 (the whole internal/store LiveDB suite ran
	// clean at that tip). M4 builds these primitives; the M6 poller detector is their
	// production caller and does not exist yet, so the live test IS the only executor
	// today — that is deliberate, not a gap.
	{"ListCIAutofixCandidateRefs", "ci_autofix.sql", "TestCIAutofixLiveDB",
		"direct call. Discriminating in BOTH directions on every gate: one eligible ref (u1's " +
			"agent/issue-1) survives while each of the default-branch guard, the mr_iid guard, a " +
			"green (non-failed) pipeline, kind-awareness (a self_improve run on an agent branch), the " +
			"owner opt-out and the missing-token case is separately excluded — so dropping any one " +
			"predicate admits a neighbour and the len==1 check fires. Also pins the DISTINCT-ON " +
			"newest-run pick (an older no-mr_iid run on the same branch loses to the newer one, " +
			"asserted via mr_iid==101)"},
	{"GetCIAutofixAttempt", "ci_autofix.sql", "TestCIAutofixLiveDB",
		"direct call: asserts ErrNoRows on a never-attempted ref and reads back count/signature/" +
			"pipeline/halt after each ledger transition below"},
	{"UpsertCIAutofixAttempt", "ci_autofix.sql", "TestCIAutofixLiveDB",
		"direct call: first proceed INSERTs count=1, a second proceed increments to 2 and overwrites " +
			"last_signature/last_pipeline_id (sig-A/9001 → sig-B/9010) — the insert-then-increment " +
			"and the EXCLUDED overwrite both asserted"},
	{"RecordCIAutofixPipeline", "ci_autofix.sql", "TestCIAutofixLiveDB",
		"direct call: the silent path moves last_pipeline_id to 9020 while attempt_count STAYS at 2 " +
			"(never advances), and on a never-attempted ref inserts a row at the default count=0"},
	{"SetCIAutofixHaltNotified", "ci_autofix.sql", "TestCIAutofixLiveDB",
		"direct call: sets halt_notified true and stamps last_pipeline_id=9030, read back"},
	{"DeleteCIAutofixAttempt", "ci_autofix.sql", "TestCIAutofixLiveDB",
		"direct call: reset-on-green returns 1 for a present row and 0 for an absent one (the no-op case)"},
	{"DeleteCIAutofixAttemptsNotIn", "ci_autofix.sql", "TestCIAutofixLiveDB",
		"direct call: seeds three refs, keeps one, asserts exactly 2 evicted and the kept ref survives"},
	{"ListCIAutofixHaltsForRepo", "ci_autofix.sql", "TestListCIAutofixHaltsForRepoLiveDB",
		"direct call (PRD #1650 D3a board marker), asserted as an exact issue->attempts map: a " +
			"halted newest-run branch with NO pipeline row is present, a halt_notified=false row is " +
			"absent, an older run's halted branch (newest run elsewhere, or branch NULL) is absent, and " +
			"a second repo's halt on the same ref does not leak (the ledger join's repo_id scope). " +
			"Also driven end to end by the handler's TestBoardCardAutofixHaltLiveDB"},
	{"GetCIAutofixSelectedRun", "ci_autofix.sql", "TestCIAutofixSelectedRunMirrorsCandidateLiveDB",
		"direct call (issue #4617): picks the same run as the ListCIAutofixCandidateRefs per_branch CTE " +
			"for the newest run, a cancelled newest, a newer non-candidate kind and a newer run without " +
			"mr_iid; pgx.ErrNoRows when nothing qualifies; carries the raw run and owner overrides"},
	{"ListActiveCIFixRunIDsForRef", "ci_autofix.sql", "TestListActiveCIFixRunIDsForRefLiveDB",
		"direct call (issue #4617): returns only the owner's active ci_fix id on the ref, not a completed " +
			"one and not visible to another user"},
	{"GetActiveCIFixTargetForRef", "ci_autofix.sql", unpinnedPin,
		"Arrived in PRD #71 M6 for the detector's active-run swallow cap. No live-DB test in " +
			"internal/store executes it yet: its only production caller is the M6 poller detector " +
			"(internal/poller/ci_autofix.go), which is exercised by unit tests against a fake store " +
			"(poller is not in inventoryPackages, and has no live-DB test). The `status NOT IN " +
			"(completed,failed,cancelled)` active-set predicate and the pipeline_ref scoping are " +
			"therefore unpinned against the real schema — a live pin belongs with a future M-b " +
			"integration test, recorded here rather than left silent"},

	{"TouchCLIToken", "cli_tokens.sql", unassertedPin,
		"EXECUTES on every accepted Bearer request in the CLI live-DB suite " +
			"(middleware/cli_auth.go:92), so it is not UNPINNED — but nothing anywhere asserts " +
			"last_used_at, last_used_ip, or the `last_used_at < now() - interval '1 minute'` skip " +
			"that keeps a single-replica api off a write per CLI call. `rg last_used_at` over the " +
			"whole tree hits only models.go, the generated file, and the handler DTO: no test. And " +
			"the caller SWALLOWS its error (log-and-continue, because a forensic stamp must not fail " +
			"an auth decision), so even 'it ran without erroring' is unobservable. last_used_ip is " +
			"described in the query as the only detection control the design has"},

	// ── findings.sql — the incidental-findings store (PRD #333 M1) ─────────────────────
	// All twelve are driven by one live test, TestIncidentalFindingsLiveDB, which walks the
	// whole lifecycle (insert evidence → open coordinate → claim → settle/revert → re-open →
	// dismiss) plus the disposition-driven backlog. Each row below names the discriminating
	// assertion, not mere reachability.
	{"InsertFinding", "findings.sql", "TestIncidentalFindingsLiveDB",
		"direct call via the insFinding helper: three evidence rows at the SAME location across " +
			"two runs of repoA and one of repoB, which is what makes the coordinate-collapse and " +
			"cross-repo-split assertions below able to fail"},
	{"CountFindingsForRun", "findings.sql", "TestIncidentalFindingsLiveDB",
		"direct call: asserts runA1 holds exactly 1 evidence row (the per-run cap input, D11)"},
	{"UpsertOpenDisposition", "findings.sql", "TestIncidentalFindingsLiveDB",
		"direct call via upsertOpen (returns did-insert by discriminating pgx.ErrNoRows on " +
			"conflict). Discriminating in both directions: the first upsert on a coordinate INSERTs, " +
			"a second on the SAME coordinate is a no-op (ON CONFLICT DO NOTHING), the same location " +
			"under repoB INSERTs a distinct coordinate, and an upsert on a FILED coordinate does NOT " +
			"resurrect it (the D6-suppression subtest)"},
	{"UpdateDispositionLastTitle", "findings.sql", "TestIncidentalFindingsLiveDB",
		"direct call: refreshes last_title on an OPEN row (n=1, read back), the guard that keeps " +
			"the backlog current since UpsertOpenDisposition does DO NOTHING on conflict"},
	{"ReopenDispositionOnHashMismatch", "findings.sql", "TestIncidentalFindingsLiveDB",
		"direct call: an IDENTICAL content_hash affects 0 rows (stays filed — D6 suppression) " +
			"while a DIFFERENT hash affects 1 and clears the resolved state (status→open, " +
			"filed_issue_iid + resolved_at NULLed, last_title refreshed) — the D3 re-open, both " +
			"directions"},
	{"ClaimFindingForFiling", "findings.sql", "TestIncidentalFindingsLiveDB",
		"direct call: the guarded open→filing claim moves exactly 1 row and a SECOND claim on the " +
			"now-filing coordinate moves 0 — the claim-first double-file safety (D4)"},
	{"SettleFindingFiled", "findings.sql", "TestIncidentalFindingsLiveDB",
		"direct call: filing→filed stamps the iid and moves 1 row; reached after a re-claim in the " +
			"revert subtest, and the status is read back as 'filed'"},
	{"RevertFindingFiling", "findings.sql", "TestIncidentalFindingsLiveDB",
		"direct call, both directions: a filing coordinate reverts to open (n=1, retryable), and a " +
			"revert of a SETTLED (filed) row affects 0 rows — the status='filing' guard stops a late " +
			"revert resurrecting a filed link"},
	{"DismissFinding", "findings.sql", "TestIncidentalFindingsLiveDB",
		"direct call: a NULL reason VIOLATES the status/reason CHECK (errors, status unchanged) and " +
			"a reason moves open→dismissed (n=1, read back)"},
	{"GetIncidentalFinding", "findings.sql", "TestIncidentalFindingsLiveDB",
		"direct call, owner scoping both directions: the owner resolves the row by id, a foreign " +
			"user id on the SAME finding gets pgx.ErrNoRows (the 404 predicate)"},
	{"CountOpenFindingsForUser", "findings.sql", "TestIncidentalFindingsLiveDB",
		"direct call: counts open COORDINATES (2 across two repos), and ?repo= narrows to 1 — the " +
			"nav-badge / meta count (D8)"},
	{"ListFindingsBacklog", "findings.sql", "TestIncidentalFindingsLiveDB",
		"direct call via the backlog helper: dedupes a two-run finding into ONE coordinate reading " +
			"seen_in_runs=2 (repoB reads 1), buckets by status (all / to_file='open' / dismissed), " +
			"filters by ?repo= and by ?run= (a SEMI-JOIN that does NOT shrink seen_in_runs), excludes " +
			"an evidence row with no disposition (disposition-driven, D7), and returns nothing for a " +
			"foreign user"},
	{"CountFindingsByStatusForUser", "findings.sql", "TestFindingsStatsLiveDB",
		"direct call via the /findings/stats handler: the per-status FILTER aggregate is read back as " +
			"the canonical TriageDTO (total incl. a filing row, todo=open / filed / done / dismissed, " +
			"false_positives=not_an_issue), repo-scoped and ignoring ?run"},
	{"ListFindingEvidenceForDispositions", "findings.sql", "TestFindingsE2EHappyPathLiveDB",
		"driven through the real ListFindings handler (listBacklog -> FindingsBacklog -> " +
			"attachFindingEvidence): the batched evidence/occurrence fetch runs once for the page's " +
			"dispositions. The newest-preview-capped and occurrences-newest-first-cap-20 property " +
			"assertions live in workersvc TestFindingsBacklogEvidenceLiveDB (workersvc is not in " +
			"inventoryPackages)"},
	{"BulkDismissFindings", "findings.sql", "TestBulkDismissFindingsLiveDB",
		"direct call via the /findings/dismiss handler: the owner-scoped, status='open'-guarded bulk " +
			"UPDATE dismisses only the caller's open coordinates (a foreign id and a non-open row are " +
			"skipped silently) and returns the re-read rows"},
	{"UndoDismissFinding", "findings.sql", "TestUndoDismissFindingLiveDB",
		"direct call via DELETE /findings/{id}/dismiss: a dismissed coordinate returns to open with " +
			"dismiss_reason/resolved_at cleared (n=1), and a non-dismissed or foreign row yields " +
			"pgx.ErrNoRows -> 404"},
	{"MarkFindingDoneByCoordinate", "findings.sql", "TestMarkFindingDoneLiveDB",
		"direct call via POST /findings/{id}/done (issue #1723): done from open / filed (iid+url " +
			"kept, close_synced_at untouched) / dismissed (reason cleared) / done / sync done (set_via " +
			"-> NULL, close_synced_at preserved); the absent-disposition INSERT arm stores the canonical " +
			"content_hash + title; a filing row returns pgx.ErrNoRows -> 409 with the row unchanged; a " +
			"second user and an admin get 404. The close-sync interplay is in forgesvc " +
			"TestFindingCloseSyncKeepsHumanDoneLiveDB (forgesvc is not in inventoryPackages)"},
	{"BulkMarkFindingsDone", "findings.sql", "TestBulkMarkFindingsDoneLiveDB",
		"direct call via POST /findings/done (issue #1723): open/filed/dismissed/done move to a human " +
			"done and are returned; a duplicate id is applied once, filing/foreign/unknown ids are " +
			"skipped, a second user and an admin move nothing"},
	{"UndoFindingDisposition", "findings.sql", "TestUndoFindingDispositionLiveDB",
		"direct call via DELETE /findings/{id}/disposition (issue #1723): a done carrying an issue " +
			"link returns to filed (iid kept, resolved_at non-null; a sync done keeps close_synced_at), " +
			"a done from open/dismissed and a dismissal return to open (resolved_at/reason NULL); " +
			"open/filed/filing/foreign/admin/unknown -> 404"},
	{"SweepStrandedFilingFindings", "findings.sql", "TestSweepStrandedFilingFindingsLiveDB",
		"direct call, both directions and fixture-scoped: a `filing` coordinate whose filing_since " +
			"is older than the cutoff is reset to `open` (n>=1, read back as open with filing_since " +
			"NULL, and it reappears in the to_file bucket / open_count) while a `filing` coordinate " +
			"with a FRESH filing_since (within the cutoff) is NOT reset — the clamp that protects a " +
			"slow-but-alive CreateIssue mid-flight (M5 review reaper)"},

	// ── intake_pause.sql — instance maintenance mode (PRD #3454) ───────────────────────
	// Execution counts observed with log_statement=all over TestIntakePause*, TestMaintenance*,
	// TestQueueReason*, TestEphemeralProvision*IntakePause* across store, handler and workersvc
	// (excluding STATEMENT: echoes): Get 26, Lock 45, Ensure 45, Update 31, InsertEvent 31,
	// ListEvents 7, RunAdmittable 169, Snapshot/Active/Held/Custody/Queued/IdleBound 11 each,
	// ListRunQueueReasons 19. None is zero. A receipt of that sweep, not a live count.
	{"GetInstanceIntakePause", "intake_pause.sql", "TestIntakePauseMissingRowLiveDB",
		"direct call at intake_pause_livedb_test.go (reads back by_user_id and by_label after a " +
			"re-seeded row is lifted); also reached through store.ReadInstanceIntakePause in " +
			"several tests of the same file"},
	{"LockInstanceIntakePause", "intake_pause.sql", "TestIntakePauseTransitionsLiveDB",
		"reached through store.SetInstanceIntakePause (row lock before the transition); the test " +
			"asserts changed/no-op for every pause and lift transition"},
	{"EnsureInstanceIntakePauseRow", "intake_pause.sql", "TestIntakePauseMissingRowLiveDB",
		"reached through store.SetInstanceIntakePause, which re-seeds a deleted singleton row; the " +
			"test deletes the row, lifts the pause and asserts the row is back unpaused with one off event"},
	{"UpdateInstanceIntakePause", "intake_pause.sql", "TestIntakePauseTransitionsLiveDB",
		"reached through store.SetInstanceIntakePause; asserts the resulting state and the " +
			"changed flag per transition (TestIntakePauseReasonEditKeepsAttributionLiveDB covers the " +
			"reason-edit path)"},
	{"InsertInstanceIntakePauseEvent", "intake_pause.sql", "TestIntakePauseTransitionsLiveDB",
		"reached through store.SetInstanceIntakePause in the same transaction as the update; " +
			"asserted by reading the events back, and TestIntakePauseRollbackIsAtomicLiveDB asserts " +
			"a rolled-back transition leaves no event"},
	{"ListInstanceIntakePauseEvents", "intake_pause.sql", "TestIntakePauseTransitionsLiveDB",
		"direct call at intake_pause_livedb_test.go, asserting the event sequence and order"},
	{"RunAdmittableForEphemeralProvision", "intake_pause.sql", "TestEphemeralProvisionOneRechecksIntakePauseLiveDB",
		"../handler: prov.ProvisionPass -> provisionOne recheck under the advisory lock; the test " +
			"enables the pause mid-pass and asserts no worker is created (replacing the query with " +
			"SELECT true reddens it). The batch test also executes it but never depends on its answer"},
	{"MaintenanceSnapshotNow", "intake_pause.sql", "TestMaintenanceReadoutPartitionLiveDB",
		"reached through store.ReadMaintenanceReadout (one statement-time clock shared by every " +
			"section); executed; the test asserts only that as_of is set"},
	{"ListMaintenanceActiveRuns", "intake_pause.sql", "TestMaintenanceReadoutPartitionLiveDB",
		"reached through store.ReadMaintenanceReadout; the partition test asserts which seeded runs " +
			"land in the active section"},
	{"ListMaintenanceHeldRuns", "intake_pause.sql", "TestMaintenanceReadoutPartitionLiveDB",
		"reached through store.ReadMaintenanceReadout; asserts the held section membership"},
	{"ListMaintenanceCustodyRuns", "intake_pause.sql", "TestMaintenanceReadoutPartitionLiveDB",
		"reached through store.ReadMaintenanceReadout; asserts the custody section membership"},
	{"ListMaintenanceQueuedRuns", "intake_pause.sql", "TestMaintenanceReadoutPartitionLiveDB",
		"reached through store.ReadMaintenanceReadout; asserts the queued section membership " +
			"(TestMaintenanceReadoutCapLiveDB asserts the row cap)"},
	{"ListMaintenanceIdleBoundWorkers", "intake_pause.sql", "TestMaintenanceReadoutPartitionLiveDB",
		"reached through store.ReadMaintenanceReadout; asserts the idle-bound worker section"},
	{"ListRunAdmissionQueueReasons", "intake_pause.sql", "TestCodexAdmissionReadProjectionsLiveDB",
		"../handler: executed indirectly through h.overlayQueueReasons; asserts owner class and " +
			"eligibility time, foreign-admin privacy, expiry, and maintenance precedence"},
	{"ListRunQueueReasons", "intake_pause.sql", "TestQueueReasonLiveDB",
		"../handler: runs_dto.go batch lookup behind the run reads; asserts queue_reason for queued " +
			"runs while paused and its absence once lifted. Also called from workersvc/jobs.go"},
	{"ParkCredentialDisabledRun", "credential_disabled.sql", "TestCredentialDisabledParkPromoteLiveDB",
		"store-level park then promote; the workersvc finisher tests (TestFinishRunClaimCredentialDisabledStaleLiveDB) drive it through finishRunClaim"},
	{"ParkRunOverrideUnavailableRun", "credential_disabled.sql", "TestClaimRunOverrideUnavailableClaudeLiveDB",
		"../workersvc: Service.Claim -> finishRunClaim parks the exact claim; TestRunOverrideParkRestoresFreshGrantLiveDB asserts the Fresh restore and TestFinishRunOverrideNonExactClaimWritesNothingLiveDB the fence"},
	{"InsertRunOverrideUnavailableMessage", "credential_disabled.sql", "TestClaimRunOverrideUnavailableClaudeLiveDB",
		"../workersvc: written inside the park transaction; the test reads the message payload back, counts exactly one per park and checks runs.last_seq covers it"},
	{"ParkCredentialDisabledChatRun", "credential_disabled.sql", unpinnedPin,
		"declared when this file joined the inventory for PRD #3250; only the fake store in workersvc/service_test.go references it, so no live test executes it"},
	{"ListCredentialDisabledRuns", "credential_disabled.sql", "TestCredentialDisabledWorklistCursorLiveDB",
		"keyset paging of the held-run worklist"},
	{"PromoteCredentialDisabledRun", "credential_disabled.sql", "TestCredentialDisabledParkPromoteLiveDB",
		"store-level promote of a held run; the workersvc promoter tests reach it through the promoter pass"},
	{"ReassignCredentialDisabledRun", "credential_disabled.sql", "TestCredentialPromoterLockOrderVsReassignmentLiveDB",
		"../workersvc: reached through the owner reassignment"},
	{"LockSecretEnablementForShareNowait", "credential_disabled.sql", unpinnedPin,
		"declared when this file joined the inventory for PRD #3250; no test names this query. It runs inside the credential finisher or promoter path, which no test asserts statement by statement, so it is not observed here"},
	{"RewriteProviderDestinationHoldStale", "credential_disabled.sql", "TestProviderDestinationHoldGoesStaleWhileParkedLiveDB",
		"../workersvc: reached through the promoter pass; asserts the destination hold becomes provider_binding_stale with the pause anchor kept and that re-allowlisting never re-queues it"},
	{"RewriteProviderDestinationHoldNotGranted", "credential_disabled.sql", "TestOperatorPromoterRevokedGrantRewritesHoldLiveDB",
		"../workersvc: reached through the promoter pass; asserts a revoked organization grant rewrites the destination hold to provider_not_granted, which never auto-promotes"},
	{"ListCredentialDisabledUsers", "credential_disabled.sql", "TestCredentialDisabledUsersWorklistLiveDB",
		"the promoter sweep's owner worklist"},
	{"LockCredentialDisabledRunForPromotion", "credential_disabled.sql", "TestCredentialPromoterTriggersLiveDB",
		"../workersvc: the promoter's candidate lock"},
	{"LockRunForCredentialSwitch", "credential_disabled.sql", unpinnedPin,
		"declared when this file joined the inventory for PRD #3250; no test names this query. It runs inside the credential finisher or promoter path, which no test asserts statement by statement, so it is not observed here"},
	{"LockWorkerBindingForShare", "credential_disabled.sql", unpinnedPin,
		"declared when this file joined the inventory for PRD #3250; no test names this query. It runs inside the credential finisher or promoter path, which no test asserts statement by statement, so it is not observed here"},
	{"LockUserJudgeBindingForShare", "credential_disabled.sql", unpinnedPin,
		"declared when this file joined the inventory for PRD #3250; no test names this query. It runs inside the credential finisher or promoter path, which no test asserts statement by statement, so it is not observed here"},
	{"LockSecretForPromotion", "credential_disabled.sql", unpinnedPin,
		"declared when this file joined the inventory for PRD #3250; no test names this query. It runs inside the credential finisher or promoter path, which no test asserts statement by statement, so it is not observed here"},
	{"LockDefaultAnthropicSecretForShare", "credential_disabled.sql", unpinnedPin,
		"declared when this file joined the inventory for PRD #3250; no test names this query. It runs inside the credential finisher or promoter path, which no test asserts statement by statement, so it is not observed here"},
	{"HasEnabledAnthropicForJudgeAuto", "credential_disabled.sql", "TestCodexPooledAliasInvisibleToAnthropicReadersLiveDB",
		"asserts the pooled Codex alias is invisible to it"},
	{"SettleCredentialDisabledPause", "credential_disabled.sql", "TestCredentialPromoterUntimedRunsIgnoreSpentBudgetLiveDB",
		"../workersvc: the promoter's pending-pause settle arm"},
	{"SettleCredentialDisabledSpentBudget", "credential_disabled.sql", "TestCredentialPromoterUntimedRunsIgnoreSpentBudgetLiveDB",
		"../workersvc: the promoter's spent-budget settle arm"},
	{"RecordScheduleHeldFire", "credential_disabled.sql", "TestRunScheduleLastFireLiveDB",
		"records last_fire for a held one-time schedule"},
	// Issue #4007 slice A, M1: the terminal preservation store. Later milestones add their writers.
	{"HasOpenGuardedHoldForWorker", "terminal_preservation.sql", "TestTerminalPreservationGateLiveDB",
		"../workersvc: the TerminalPreservationGate hold predicate; asserts an open guarded hold of this worker " +
			"passes and a run with no hold of this worker is refused with no write"},
	{"InsertTerminalPreservation", "terminal_preservation.sql", "TestTerminalPreservationQueriesLiveDB",
		"direct call; asserts the insert-or-load contract on a repeated insert"},
	{"GetTerminalPreservationByRun", "terminal_preservation.sql", "TestTerminalPreservationQueriesLiveDB",
		"direct call; asserts the ref and lifetime of the loaded row"},
	{"InsertTerminalContribution", "terminal_preservation.sql", "TestTerminalPreservationQueriesLiveDB",
		"direct call; asserts the prepared and recorded births and the nullable hold and prior tip"},
	{"GetTerminalContributionByRunGeneration", "terminal_preservation.sql", "TestTerminalPreservationQueriesLiveDB",
		"direct call; asserts the generation selects its own row"},
	{"ListTerminalContributionsForRun", "terminal_preservation.sql", "TestTerminalPreservationQueriesLiveDB",
		"direct call; asserts the newest-generation-first order"},
	{"ListTerminalPreservationsDue", "terminal_preservation.sql", "TestTerminalPreservationDueListLiveDB",
		"direct call; asserts the state filter, the future exclusion, the (next_check_at, id) order and the limit"},
	{"CountLiveTerminalPreservationsForRepo", "terminal_preservation.sql", "TestDeleteWithLiveTerminalPreservationIs409LiveDB",
		"../handler: the DELETE /api/repos/{id} pre-check; asserts a pointer-bearing row blocks and a bound row does not"},
	{"ListLiveTerminalRefsForRepo", "terminal_preservation.sql", "TestDeleteWithLiveTerminalPreservationIs409LiveDB",
		"../handler: names the refs/uzi-terminal ref in the repo-removal 409"},
	{"CountLiveTerminalPreservationsForConnection", "terminal_preservation.sql", "TestDeleteWithLiveTerminalPreservationIs409LiveDB",
		"../handler: the DELETE /api/forge/connections/{id} pre-check"},
	{"ListLiveTerminalRefsForConnection", "terminal_preservation.sql", "TestDeleteWithLiveTerminalPreservationIs409LiveDB",
		"../handler: names the refs/uzi-terminal ref in the connection-removal 409"},
	// Issue #4007 slice A, M3: the worker route's writers. Each is a CAS on the expected state.
	{"GetTerminalPreservationForUpdate", "terminal_preservation.sql", "TestTerminalPreservationWritersLiveDB",
		"direct call; asserts the locked read returns the run's preservation"},
	// Issue #4007 slice A, M5: the completed-publication gate's authoritative reads.
	{"GetTerminalPreservationForShare", "terminal_preservation.sql", "TestCompletedPublicationTerminalGateLiveDB",
		"../workersvc: verifyCompletedPublication takes it FOR SHARE before the contribution; the gate cases pass through it"},
	{"GetTerminalContributionForShare", "terminal_preservation.sql", "TestCompletedPublicationTerminalGateLiveDB",
		"../workersvc: the pending, refused, published, recorded and other-generation cases decide the hold release"},
	{"MarkTerminalPreservationPublishing", "terminal_preservation.sql", "TestTerminalPreservationWritersLiveDB",
		"direct call; asserts the live pointer is set and a wrong expected state or tip changes no row"},
	{"MarkTerminalPreservationNotPublished", "terminal_preservation.sql", "TestTerminalPreservationWritersLiveDB",
		"direct call; asserts bound -> not_published once and a refused repeat"},
	{"SettleTerminalPreservationLive", "terminal_preservation.sql", "TestTerminalPreservationWritersLiveDB",
		"direct call; asserts the tip advance needs a published contribution and the old tip, and first_published_at is kept"},
	{"SettleTerminalPreservationRefused", "terminal_preservation.sql", "TestTerminalPreservationWritersLiveDB",
		"direct call; asserts back to live with a tip, to not_published without one, and refusal while a push may exist"},
	{"ScheduleTerminalPreservationCheck", "terminal_preservation.sql", "TestTerminalPreservationWritersLiveDB",
		"direct call; asserts the single-row scheduling write"},
	{"MarkTerminalContributionInvoked", "terminal_preservation.sql", "TestTerminalInvokeVersusNotPublishedLiveDB",
		"direct and two-session; asserts the marker needs a publishing preservation in both interleavings"},
	{"RecordTerminalContributionPublished", "terminal_preservation.sql", "TestTerminalPreservationWritersLiveDB",
		"direct call; asserts invoked and publish_unknown -> published and a wrong expected state changes no row"},
	{"RecordTerminalContributionRefused", "terminal_preservation.sql", "TestTerminalPreservationWritersLiveDB",
		"direct call; asserts a refusal needs its reason and the expected state"},
	{"RecordTerminalContributionUnknown", "terminal_preservation.sql", "TestTerminalPreservationWritersLiveDB",
		"direct call; asserts invoked -> publish_unknown once"},
	// Issue #4007 slice A, M4: the sweep's lanes (reconcile, stale-bound, retire).
	{"GetTerminalSweepClock", "terminal_preservation.sql", "TestTerminalSweepRetireLiveDB",
		"../workersvc: the retire observation's database-clock stamp; asserts a stale observation is discarded " +
			"with no write and a fresh one retires"},
	{"DeferTerminalPreservation", "terminal_preservation.sql", "TestTerminalSweepReconcileLiveDB",
		"../workersvc: the sweep's backoff and skip write; asserts attempts and next_check_at move on a listing error " +
			"and the state does not"},
	{"MarkTerminalPreservationAbandoned", "terminal_preservation.sql", "TestTerminalSweepReconcileLiveDB",
		"../workersvc: a foreign tip found by the reconcile lane; asserts publishing -> abandoned, the pointer cleared " +
			"and the ref never deleted"},
	{"MarkTerminalPreservationRetiring", "terminal_preservation.sql", "TestTerminalSweepRetireLiveDB",
		"../workersvc: tx-R1; asserts the stamped decision, and no row for a stale observation or a moved tip"},
	{"MarkTerminalPreservationDeleted", "terminal_preservation.sql", "TestTerminalSweepRetireIrrevocableLiveDB",
		"../workersvc: tx-R2; asserts retiring -> deleted with the pointer cleared and deleted_at set"},
	{"GetTerminalRetireBlocker", "terminal_preservation.sql", "TestTerminalSweepRetireLiveDB",
		"../workersvc: the independent protections re-checked under the run lock; asserts each keeps the ref and " +
			"writes its typed reason"},
	{"GetWorkerIdleness", "hibernation_auto.sql", "TestHibernationAutoIdlenessLiveDB",
		"issue #4207; reached through svc.HibernationAutoPass (../workersvc); the test asserts the count and anchor for every run kind and status, including a run that finished just now"},
	{"ListAutoHibernationCandidates", "hibernation_auto.sql", "TestHibernationAutoCandidateOrderingLiveDB",
		"issue #4207; reached through svc.HibernationAutoPass (../workersvc); the test asserts a pile of recently blocked workers cannot starve a clean one"},
	{"SetWorkerHibernationBlocked", "hibernation_auto.sql", "TestHibernationAutoRefusalRecordedLiveDB",
		"issue #4207; reached through svc.HibernationAutoPass (../workersvc); the test asserts the recorded reason, the since-on-change rule and the clear on admission"},
	{"ListAutoHibernationBlockers", "hibernation_auto.sql", "TestAdminHealthHibernationAutoLiveDB",
		"issue #4207; reached through GET /api/admin/health (../handler health_hibernation_auto_livedb_test.go), which asserts the listed idle and parked workers by name, the stale-marker, young-park and mixed-run exclusions; TestListAutoHibernationBlockersExactTotalLiveDB asserts the exact total and oldest since under the row limit"},
}

var sqlQueryNameRe = regexp.MustCompile(`(?m)^-- name: (\w+) `)

// scanInventoryQueryNames returns file -> the query names sqlc will generate from it.
func scanInventoryQueryNames(t *testing.T) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, name := range inventoryQueryFiles {
		path := filepath.Join("queries", name)
		b, err := os.ReadFile(path) //nolint:gosec // path is a fixed inventoryQueryFiles entry joined under the repo's own queries/ dir, not user input
		if err != nil {
			t.Fatalf("read %s: %v (inventoryQueryFiles names a file that is not there — if it was "+
				"renamed, rename it here and in the inventory)", path, err)
		}
		for _, m := range sqlQueryNameRe.FindAllStringSubmatch(string(b), -1) {
			out[name] = append(out[name], m[1])
		}
		// Per-file self-check. A file that parses to zero queries means the `-- name:` spelling
		// changed and every assertion below silently stops covering it.
		if len(out[name]) == 0 {
			t.Fatalf("%s yielded 0 query names — the `-- name:` scan is broken, so this test "+
				"proves nothing about that file", path)
		}
	}
	return out
}

// scanTestFuncNames returns every Go test function declared in inventoryPackages.
func scanTestFuncNames(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, dir := range inventoryPackages {
		ents, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read dir %s: %v", dir, err)
		}
		for _, e := range ents {
			if !strings.HasSuffix(e.Name(), "_test.go") {
				continue
			}
			path := filepath.Join(dir, e.Name())
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}
			for _, d := range f.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || fn.Recv != nil || !strings.HasPrefix(fn.Name.Name, "Test") {
					continue
				}
				out[fn.Name.Name] = path
			}
		}
	}
	return out
}

// TestQueryInventoryIsDeclared holds the inventory to the tree: every query in a covered
// file has exactly one row, every row names a query that still exists, every pin names a test
// function that still exists, and every sentinel row carries a reason.
//
// Re-read the file header before reading a green from this as coverage. It is an index.
func TestQueryInventoryIsDeclared(t *testing.T) {
	byFile := scanInventoryQueryNames(t)

	scanned := map[string]bool{}
	total := 0
	for file, names := range byFile {
		for _, n := range names {
			scanned[file+":"+n] = true
			total++
		}
	}
	// Whole-scan self-check, on top of the per-file one. Both exist because the two ways this
	// test goes vacuously green are "the glob found nothing" and "the regex matched nothing",
	// and each check catches only its own.
	if total == 0 {
		t.Fatal("scanned 0 queries across inventoryQueryFiles — this test would pass for any tree")
	}

	declared := map[string]queryPin{}
	for _, p := range queryInventory {
		key := p.file + ":" + p.query
		if prev, dup := declared[key]; dup {
			t.Errorf("%s is declared twice (pins %q and %q) — one row per query, so a reader "+
				"cannot be shown the stale half", key, prev.pin, p.pin)
			continue
		}
		declared[key] = p
	}

	// 1. Every query in the tree is declared. This is the arriving-query gate — the whole
	//    reason the file exists, and the only assertion here that fails on new work.
	var missing []string
	for key := range scanned {
		if _, ok := declared[key]; !ok {
			missing = append(missing, key)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		t.Errorf("%d covered-file query/queries have no row in queryInventory:\n  %s\n"+
			"Add a row for each. If a live test exercises it, name that test; if none does, use "+
			"UNPINNED with a reason — UNPINNED is a legal, permanent, green state and is much "+
			"better than a guessed pin.", len(missing), strings.Join(missing, "\n  "))
	}

	// 2. Every declared row still corresponds to a real query. Catches a rename or a deletion
	//    leaving a row that reads as coverage of something that no longer exists.
	var stale []string
	for key := range declared {
		if !scanned[key] {
			stale = append(stale, key)
		}
	}
	if len(stale) > 0 {
		sort.Strings(stale)
		t.Errorf("%d inventory row(s) name a query that is not in the .sql file any more:\n  %s\n"+
			"It was renamed or removed — update or delete the row.", len(stale), strings.Join(stale, "\n  "))
	}

	// 3. Every pin names a test function that exists; every sentinel row carries a reason.
	funcs := scanTestFuncNames(t)
	if len(funcs) == 0 {
		t.Fatal("parsed 0 test functions out of inventoryPackages — the pin check below would " +
			"fail for every row rather than checking anything")
	}
	for _, p := range queryInventory {
		if declaredGap(p.pin) {
			if strings.TrimSpace(p.why) == "" {
				t.Errorf("%s/%s is %s with no reason. A declared gap is allowed; an unexplained one "+
					"is not — the reason is the entire value of the row.", p.file, p.query, p.pin)
			}
			continue
		}
		if _, ok := funcs[p.pin]; !ok {
			// Remedy ORDER is deliberate. The obvious escape from this failure is to relabel the
			// row as a declared gap, and that is the one wrong answer: a truthful pin whose test
			// simply lives in a package this scan does not read would be recorded as uncovered,
			// which is a lie that reads as an audit. So the message offers the two honest fixes
			// first and the sentinel last, with the condition on it.
			t.Errorf("%s/%s is pinned to %q, which is not a test function in %v.\n"+
				"  1. If that test EXISTS but lives elsewhere, add its package to inventoryPackages "+
				"— do NOT downgrade a real pin to a sentinel to make this pass.\n"+
				"  2. If it was renamed, re-point the row.\n"+
				"  3. Only if NO test exercises the query, use UNPINNED (or EXERCISED-UNASSERTED if "+
				"something runs it without asserting) with the reason.",
				p.file, p.query, p.pin, inventoryPackages)
		}
	}
}
