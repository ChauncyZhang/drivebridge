# SDD ledger — plan: docs/superpowers/plans/2026-11-27-native-ai-merge.md

Base: 10d08070ed36d925a612a6cfa92bc703410847d7.
Pre-flight: one task, no shared interfaces. Existing isolated worktree codex/ai-autonomous-sync verified.
Baseline: go test ./internal/bridge/ai -count=1 PASS.
Task 1: in progress; live cloud writes limited to newly created unique test doc; ordinary retry only sets up baseline/conflict, never accepts AI result.

Task 1: live 0.2.41 failed with correct merged text but selected_local included base and conflict span omitted newline. No cloud write by AI; remote remains actor revision 6. Read-only AI DB inspection only after PID-scoped GUI/runner stop, then GUI restored; native worker remained online. 4 calls, Active 82.948525 s, Plans 1.
Task 1: regression tests TestMergeInputProvidesExactConflictAndIndependentRanges / TestRealMergeCandidateGetsActionableSideAndCoverageFeedback RED→GREEN; program-computed ranges and typed feedback, original content/side constraints unchanged. Target AI/manager PASS; full/race/build in progress.

Final review: native_merge_review identified three Important issues; each reproduced RED in /tmp/drivebridge-ai-native-merge-review-red.log: compound unequal replacement could hide independent remote lines; malformed UTF-8/out-of-bounds decision ranges returned generic errors; independent edits lacked ledger provenance. One fix pass adds ambiguous_overlap fail-closed guard, exact source/discarded field feedback and all-change ledger coverage. Target AI/sync/manager PASS; final full and final race/build running.
Final: Ruling: ambiguous overlapping unequal multiline replacements stop automatic writes pending finer evidence — source-only ranges cannot prove which bytes are independent; avoid positional guessing — cost: some complex valid merges remain blocked.
Final: Ruling: review section 17 reference was erroneous; correct plan to actual design sections 4/11/14/16 — exact revision ends at section16 — no product behavior cost.
Final: Ruling: review did not judge live/full/release gates; finish this batch full/race/native checks and retain unrelated broader release gates open — cost: no claim of general release readiness.

Final: fixed compound independent-loss guard — TestMergeRejectsPartiallyConflictingCompoundDiscard RED→GREEN, full suite /tmp/drivebridge-ai-native-merge-verified-full.log PASS.
Final: fixed range feedback — TestMergeDecisionRangeErrorsIdentifyUTF8AndOutOfBoundsFields RED→GREEN, same full suite PASS.
Final: fixed independent-change provenance — TestMergeLedgerRequiresIndependentChangeProvenance RED→GREEN, same full suite PASS.
Final verified AI/manager race PASS. Final unsigned0.2.42 build/install PASS; preserve-stop confirmed; old conflict resumed without resave/retry, live proof pending.

Task 1 live: old conflict de3654a4 completed F3 3b02b75b-ad81-4baa-a787-9c10232fd432, independent cloud revision10 match true, no resave/retry after upgrade, zero proposal retries. New UTF8 d24d526a completed F3 and independent revision10 match, zero proposal retries. Initial ordinary triggers baseline and conflict only.
Task 1 budget evidence: old diagnostic cycle4→6 calls, restored merge2 new calls; UTF8 case2 calls; capability probe2 calls in separate cycle. Old generation2 and old job4dc72432 remain capture input; no budget reset. Final auto/local_file/synced queued/inflight/conflicts0; production0.2.32 verified.
Task 1: complete (commits 10d0807..6ab787f, tests: python3 -B docs/coding-plan/ai-assisted-sync/implementation-evidence/native-merge-2026-11-27/verify_evidence.py → PASS: two real docx F3 results and independent cloud matches; old job/generation preserved at capture; calls remain cumulative; current auto/local_file/synced queues0.)
