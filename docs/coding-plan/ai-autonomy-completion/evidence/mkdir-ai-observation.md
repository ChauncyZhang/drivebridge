# Original mkdir AI observation

Source commit: `e1fac83f8a1cfeb9192d66adcc684af1ce2e6591`. The full R01-R12 / V01-V22 / S01-S44 / T01-T12 goal remains active.

The original executor creates a folder under a unique temporary name, binds its remote ID, then restores the requested local name. The temporary name permits locating the same object after a lost creation response. AI does not choose a new user folder name.

The original mkdir has no Before entry. Original ResultID now connects the durable failure inventory, authenticated IPC, protected ownership, metadata capture, narrow read-only observation and original-operation completion. Namespace metadata includes operation, step, creation confirmation and resource binding; provider tokens and paths remain outside model context.

| Scenario | Behavior |
| --- | --- |
| Creation confirmed, rename dispatched with unknown response | Only observe_pending_operation is offered; match the original token, folder kind, original final name and complete original-parent listing. |
| Temporary name, replacement, wrong kind/parent, duplicate normalized token, failed read | Keep the original journal, request, cooldown and cancellation; no completion proof. |
| Accepted local rename or move | Preserve original creation parent and destination, confirm original operation, then continue the original ordered successor. |
| Historical namespace-only task | Authenticate the original ResultID; retain raw target, original evidence, owner/cycle and spent budget in the protected repository. |
| Original executor or same action completes concurrently | Return the same original completion, without replacing its identity with mutable local paths or cached parent metadata. |
| AI off after original completion | Publish only an already verified original completion under the durable cancellation fence, then terminate the passive wait. |
| Crash after dispatch, before error recording | Exact original destination proof can complete the original journal without manufacturing a historical failure. |
| Canceled or unproven parent | Retain diagnosis metadata; do not advertise an action that cannot be admitted. |

Success requires original creation/rename confirmation, original journal closure and a receipt bound to the original action. Provider reads run without account/config/entry admission; short confirmation reacquires protection and rechecks original journal, identity, generation, policy and cancellation. A read or disappearance from the failure inventory is not itself success.

An optional parent_token may be omitted from a complete requested-parent listing. Explicit foreign parents fail. The existing provider adapter coalesces fully identical raw rows and rejects contradictory rows; normalized Source duplicates are rejected.

Legacy creation-parent recovery uses the creation event bound to the exact namespace/ResultID. A historical read-only local diagnostic copy confirmed one original parent: its token was initially absent and its own remote creation was subsequently confirmed. Copy SHA was unchanged. This verifies recoverable local provenance; current cloud completion still needs online verification. No real paths, account tokens or SK are published here.

Final frozen local verification: complete bridge/CLI/VFS Go **4247 test/subtest PASS,143skip** (2028 top-level passes), UI **47PASS**, full Store/sync/AI/manager race **2478PASS,64skip**, four Windows amd64 test packages compiled. All **41 required top-level cases** passed locally. Commands and lossless raw logs with hashes: [manifest.json](mkdir-ai-observation/manifest.json). Independent review dispositions: [review.json](mkdir-ai-observation/review.json).

Windows hosted runtime remains pending; this patch does not fix the historical four runtime failures. Installed0.2.43 is unchanged. No intermediate installer, real model calls or cloud mutations occurred. Full T04/T06 original owner/global quota/root adoption and T07-T12 history, merge, formats/rules, scheduling, evaluation, native acceptance and final installation remain required.
