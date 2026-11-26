# 实施裁决及延后项

按执行账本顺序保留全部裁决；早期的推广暂缓已由二样本/五样例推广取代。所有外部条件仍以 audit.json 为准。

1. Ruling: Native managed worktree based on local main; copy authorized untracked planning documents into it — isolation was already the approved execution approach. Cost if wrong: Additional worktree storage and a separate integration step.

2. Ruling: Add English Task prefix to I01–I14 headings in worktree plan — skill brief extractor requires it, IDs/requirements unchanged. Cost if wrong: Heading-only plan deviation; the original main planning files remain separate.

3. Ruling: Propagate scoped receiver mechanically through the complete free-function call graph, retain startup-default wrappers — avoids process-global swapping and missed nested helpers. Cost if wrong: Larger mechanical diff and continued wrapper maintenance.

4. Ruling: Legacy records remain explicitly unbound; proof of old projection must precede new AI capture/admission in I06/I09 — never label current rules as historical without evidence. Cost if wrong: Some historical documents must pause until their old projection can be proven.

5. Ruling: Upgrade backup is an explicit worker lifecycle/quiescence operation, outside foreground save, before enabling versioned writes. Cost if wrong: First activation waits for lifecycle backup and consumes local disk.

6. Ruling: Schema derives from typed output DTO and prompts are compiled constants instead of separate embedded copies — prevents schema/type drift; capability cache pins a hash of schema and prompts. Cost if wrong: Protocol/prompt updates require rebuilding the binary.

7. Ruling: Isolate lifecycle/queue foundation from worker execution composition until capture/admission exist — no unverified mutation route enabled early. Cost if wrong: End-to-end behavior was unavailable until later composition tasks.

8. Ruling: Bound DSL to program-implemented opcodes and exact source/context preconditions; unsupported structures remain protected rather than silently becoming executable conversions. Cost if wrong: Valid but unsupported repairs cannot be learned automatically.

9. Ruling: Supply explicit source byte_length and prefer full-source patches using supplied SHA — avoids model arithmetic/hash generation while retaining worker restoration and exact validation. Costs larger outputs for large context windows.

10. Ruling: Worker CompletedAIRepair IPC supplies authoritative F3 evidence — runner cannot infer completion from accepted apply receipts. Cost if wrong: Readback latency delays completion and learning.

11. Ruling: First versioned bundle activation creates one consistent local upgrade backup before reader floor changes; backup remains inside private mount state, without external side effects. Cost if wrong: Upgrade requires extra private disk and older readers cannot reopen floor5 state.

12. Ruling: Retry/resume admission is pending, never completed recovery proof until its actual outcome is verified — avoids learning from a scheduling acknowledgment. Native directory refresh is not advertised without an injected synchronous verified capability; unsupported auth/cache operations remain unavailable. Cost if wrong: Recovery may remain waiting when no independent outcome is observable.

13. Ruling: Infer only known DSL transformations deterministically from verified original/result pairs, avoiding an additional learning model call. Unknown reusable patterns remain unlearned; no arbitrary replacement text is stored. Automatic global promotion is held until independent sample/evidence requirements can be met; all currently published rules remain entry scoped. No production-quality promotion claim. Cost if wrong: Unknown patterns remain manual/unlearned; initial promotion hold was later superseded.

14. Ruling: Quarantine writes a durable shared revocation manifest under the same admission lock; offline workers check it before their next mutation, without opening the runner DB. Cost if wrong: Admission coordinates shared local files and an unavailable manifest can delay writes.

15. Ruling: Retention prunes only >7-day terminal diagnostics with no repair/recovery/rule references; original bytes, worker history and bundle pins remain conservatively retained until their owning references expire. Prevents evidence loss at the cost of additional disk use.

16. Ruling: Cancellation persists a request revocation before acknowledgment, checked at StageAI and each subsequent dispatch; cancel does not relabel already-dispatched operations as absent and does not stop their readback. Cost if wrong: Already-dispatched writes may still finish and require reconciliation or compensation.

17. Ruling: Add exact unique literal patch anchors bound to the full source SHA; resolves UTF-8 offsets in worker and rejects ambiguous anchors. This supersedes whole-source-only guidance for large outputs while retaining byte_length for short targets. Cost if wrong: Ambiguous or insufficient anchors are rejected and consume bounded replanning budget.

18. Ruling: Directory recovery captures metadata only, honors NotBefore, invokes synchronous scoped refresh, checks verified timestamp and resolved diagnostic. Directory recipe learning requires authoritative receipt and creates no document generation. TestAIDirectoryRecoveryLearnsWithoutDocumentGeneration passed (I14-directory.log). Cost if wrong: Only injected verified directory capabilities are eligible; fewer automatic recoveries.

19. Ruling: Format rules now promote automatically within the same mount/document kind only after five program-owned positive examples, protected negatives and two independently confirmed distinct documents/inputs. This supersedes the earlier blanket hold on promotion; recovery recipes remain narrow. Parent quarantine cascades to promoted children. TestAIRulePromotesOnlyAfterTwoConfirmedDistinctDocuments RED→GREEN includes actual third-document no-model sync. Cost if wrong: Two independent documents and five examples delay wider reuse; generalization can still miss semantic defects.

20. Ruling: Future learned bundles cannot override a changed manual-rule snapshot; old tasks retain their pinned semantics. New jobs skip stale manual snapshots. Cost if wrong: A manual-rule change can temporarily stop learned-rule reuse until fresh evidence exists.

21. Ruling: Scheduled recovery remains pending until original job F3; receipt query can promote it only from durable confirmed snapshot, and runner waits boundedly without redoing the action. TestAIRecoveryScheduledWorkNeedsReadback RED→GREEN. Cost if wrong: Slow remote readback delays task completion even after successful scheduling.

22. Ruling: Every first versioned pin requires a prepared lifecycle backup. Foreground save refuses an unprepared upgrade instead of performing a backup. Large immutable backup blobs are leased against GC and copied outside the Store mutex; local save concurrency regression RED→GREEN pending latest log check. Cost if wrong: Missing preparation refuses save admission; backups require disk and lifecycle time.

23. Ruling: Allow opaque-content format proof only when fixed DSL replay reproduces the entire candidate byte-exact, still followed by real block simulation; pre-create still requires whole Encode/Decode — permits surrounding presentation repair without granting resource rewrite. Cost if wrong: false rejection of other valid rich-content repairs; never arbitrary pass-through conversion.

24. Ruling: Do not expose optional review mode without a functioning approval executor; reject it at config validation and expose auto/diagnose/off — prioritizes the user's no-approval workflow. Cost if wrong: users wanting per-item review must wait for that optional feature; this is a documented design deviation. TestAISettingsRejectsUnimplementedReviewMode RED→GREEN.

25. Ruling: Namespace operations receive metadata-only diagnosis and no substitute mutation descriptor; unknown namespace work remains governed by original core journal. Binary observation uses complete hash without sending binary bodies — avoids guessing identity or reissuing unknown requests. Cost if wrong: fewer automatic recoveries where the core lacks an independently verifiable action.

26. Ruling: Preserve scope-correct verified local format rules when the model is disabled; UseLearnedRules independently controls them — matches design and keeps normal deterministic sync available. Cost if wrong: users must turn off the separate learned-rule switch to stop previously accepted local transformations.

27. Ruling: Shared unchanged paragraph runs use exact reversible markers and preserve order; only complete changed windows including the draft go to the model — bounded coverage without silently discarding data. Cost if wrong: repetitive/complex documents can still be refused rather than auto-repaired.

28. Ruling: Compound format/semantic conflicts return to semantic planning under the same durable budgets; only independently proven format sub-results may become rules — avoids treating a factual choice as format equivalence. Cost if wrong: some mixed repairs will not immediately create a reusable rule.

29. Ruling: AI repository schema2 owns the due/order indexes; older AI runners must refuse it — avoids stale queue indexes after downgrade. Cost if wrong: old binaries cannot operate on this new runner DB, while worker migration backup and floor5 constraints already apply.

30. Ruling: Full release model scoring requires stratified independent labels and actual local executor/readback/second-input proof, with real upstream/native gates separate — a protocol-only success cannot masquerade as release acceptance. Cost if wrong: corpus preparation and external verification remain required before release.

31. Ruling: Regrade per-document notification spam as Important and fix it — same cause is coalesced within account/service/settings revision/day and the mount preference is authoritative. Cost if wrong: distinct same-day failures with the same cause may produce only the activity-list update rather than another desktop alert.

32. Final: Ruling: Reviewer declined real Responses and actual upstream mutation judgments — retain an explicit unverified release gate; synthetic transport and worker tests establish local behavior only. Cost if wrong: real endpoint or cloud compatibility problems may remain until isolated live acceptance.

33. Final: Ruling: Reviewer declined native keychain, drivers, installed-package and upgrade judgments — retain separate macOS/Windows runtime gates, despite local compilation and packaging tests. Cost if wrong: platform-only failures may remain; Windows cross-compilation cannot establish runtime support.

34. Final: Ruling: Reviewer declined production semantic success rates — require independently labeled stratified real-model evaluation and never count the unchecked synthetic corpus as release quality evidence. Cost if wrong: release remains pending and measured automation rates may fall below the target.

35. Final: Ruling: Reviewer accepted omission of optional per-item review — retain auto/diagnose/off and reject unsupported review mode, consistent with the requested autonomous workflow. Cost if wrong: users needing per-item approval cannot use that optional mode yet.

36. Final: Ruling: Reviewer accepted only implemented independently verifiable recovery descriptors — retain bounded actions and external conditions for authentication/privilege/unsupported maintenance. Cost if wrong: some upstream faults cannot heal automatically.

37. Final: Ruling: Reviewer declined to classify the upstream lack of atomic remote CAS as a local defect — retain fresh reads, local generation/identity CAS and post-write reconciliation; preserve all remote edits visible before admission. Cost if wrong: the final upstream check/write race persists and can require compensation.

38. Final: Ruling: Reviewer did not demand arbitrary semantic equivalence or a reusable rule for every repair — retain objective source/resource/fact checks and independently proven fixed-DSL learning. Cost if wrong: machines cannot prove every semantic decision correct, and some successful repairs remain unlearned.

39. Final: Ruling: Reviewer declined to infer final full/race outcomes — author reruns the final committed code and archives actual exits, without a second reviewer. Cost if wrong: covering tests can miss defects and the fix batch has no second independent code judgment.

40. Final: Ruling: Stopped mounts wait for their worker rather than automatically remounting or opening the live mount database from the runner — preserves the existing lifecycle owner and user stop intent. Cost if wrong: complete body diagnosis/repair is delayed until the mount worker is available; offline full diagnosis is a documented deviation.

## 最终延后 Minor

- M01：runner/会话密钥可用性和诊断能力文案展示。
- M03：按对象和 journal 更严格筛选恢复描述符。

通知问题 M02 已重评 Important 并修复，不再列为延后。
