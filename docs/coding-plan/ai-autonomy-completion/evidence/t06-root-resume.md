# T06 interrupted publication and copy recovery

The root journal now durably saves an immutable recovery plan and raw checkpoint objects before writing or copying a journal. Four actual process interruption/failure cases resume the original instance or both original producers after only the owned injected filesystem fault is removed. Original producer DB bytes, source IDs, accepted jobs and bodies remain unchanged.

Only verified original checkpoint bytes can rebuild missing pieces. Existing valid witnesses remain byte-identical. A damaged optional object is durably quarantined before replacement; failed quarantine retains the original damaged bytes and prevents healthy publication. Unknown or contradictory plans cannot publish. Compatible old root3 writers can add real producers without optional plans; recovery retains their newer records from the original target or verified healthy mirror.

Verification: related components39pass/2helper skips; full Bridge + CLI + VFS **1924 main tests pass,26 skip**; full manager race **320 pass,2 helper skips, no data races**; Windows/Linux compilation2pass. Source8/design hashes unchanged during gates. Five deliberate removal experiments fail at behavioral assertions and restore exactly. Exact old503f source5410tracked blobs unchanged/only test helper; old schema1/2 compatibility checks remain passing.

The initial overlapping full suites had two original2s worker-readiness timeouts. Separate and controlled-pressure repeats did not reproduce them; temporary diagnostics were restored exactly. Final full/race checks ran sequentially with the same timeouts/assertions/production startup code. This is not a startup jitter fix; the original failures remain an open limitation for final performance/native verification.

T04/T06 and all remaining T07-T12/global source/bootstrap/AI scope/quota/reference/native protected3/final coordinator work remain required. No actual cloud/model requests, user configuration/Keychain or installation changes. Original main/formal remain unchanged. See next-preflight for the exact full remaining scope.
