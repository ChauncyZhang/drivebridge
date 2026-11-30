# T06 下一项实际全局接入预检（snapshot组件期间只读分析）

不得把已提交的局部准入或新RPC说成T06/自动历史维护完成。snapshotHistoryOwner尚未替换historyProtections；Native仍是OpenWithOptions旧路径。

优先复用已存在的installationConfigs(ctx)与validateInstallationOwner，而不是只枚举当前config。它们能在domain/worker-state遍历所有config hash子目录的历史owner与config.ref，拒绝无法解释的lock-only目录，并绑定config hash、mount/root文件名、scope及无symlink。它们目前只服务安装，不持profile屏障，也不是有revision/expectedSource的持久根注册表。

需要加入固定账号域内持久根catalogue：记录完整历史ownership、不可替换expectedSource、根revision/epoch、pending握手与显式退休证明。共享准入先于本catalogue的局部锁；最终account排他后重读完整根revision和所有source/instance/revision/fence快照。配置删除/改StateDir不能丢旧根。已知root即使metadata-only/目录完全空也不能重建为新store。未知/未握手/旧floor/失联占用一律waiting_protection_snapshot。首次源绑定必须发生在对外暴露服务前，崩溃窗口不能把已有数据当新根。

实际生产Store打开点（rg，排除tests）：native.go216 OpenWithOptions；status.go390离线Status；status.go567 withStore；guard.go279 acquireRefs；remove.go177 auditRemoval。不能单改Native，否则其余原Open会拒绝floor6。install_lease.go192只读ValidateDirectory可审计6但已有runtime/store锁顺序要审核。原withStore回调普遍闭包捕获调用方ctx，单在withStore内部创建owned ctx不够，必须把ctx传给回调/或把操作最外层先admit，再所有锁。

RunWorker先runtime锁，再validateOwnership/recordOwner/serveWorker/factory；要把启动期账号准入移到runtime锁之前，服务使用WithoutHistoryProtection，不把启动owner捕获进长生命周期。不要把共享屏障留到worker退出，否则维护永远得不到排他。recordOwner目前没有ctx/屏障参数，要接入全局根登记且具备握手状态。

DeleteMount从desktopIntent锁→withStore→Status→stop→runtime→auditRemoval→removal journal/config删除→finishRemoval。finishRemovalRecord目前先删owner文件，再删root，靠config.ref保留config可发现性。新根catalogue必须在排他/共享正确所有权内先取得完整AI/补偿/未归档/冲突/缓存检查及显式退休证明，否则清理后missingknownroot会永久等待，或错误跳过引用；不得直接删catalogue记录来绕过。删除原件的政策不变。

acquireRefs由auth独占lifecycle外层调用，遍历多账号/历史根时需先收集排序账号准入再runtime/store锁，仍保留auth引用保护，不要因AI本地明文SK而更改飞书凭据逻辑。HistorySync使用withStore回调再repo.Ingest，需同一owned ctx；离线恢复/草稿/resolve等所有withStore回调同理。

AI repo仍schema2，AI3/完整历史引用投影/跨config逻辑owner及原预算迁移未做；不能混成global root已完整。历史现有retainVersions在source无Acknowledged时保留全部该source版本，是保守兜底，不是根登记缺失的成功证明。T07还需候选分段与短排他最终发布，当前Compact整段shared不能直接升级。

Snapshot API目前ExpectedInstance可选、ExpectedSource由manager强制必填，输出Revision由同一原始View读取；完整协调器仍需核对根revision、worker实例、保护revision及源唯一性，不能把新增helper调用成功当成候选可发布。ReadHistoryProtectionSnapshot不做全体blob或备份body哈希扫描；这不是完整Store/升级备份验收，避免在短排他窗口搬运/扫描大文件。

AI reference read-only audit: historyProtectionTx marks original pending jobs/conflict/namespace/recovery and managedBases, then matches ev.Bodies only; it does not use aiProtectedTx or match ev.Media. aiProtectedTx currently marks only Bundle pins and validation Desired/Converted. aiRecoveryRecord retains original Request, ObservationSnapshot, ReadBinding, JobBinding, Completed and Result; GC and history retention need the original references too. AI Task additionally retains Capture/Apply/Receipt/Recovery/Previous/RecoveryHistory/Completed/CompletedRecovery/Rules. EvidenceRefs are often verification hashes, not history IDs. Real history event IDs are sourceUUID:sequence. This snapshot component does NOT claim complete AI reference projection.
Space preflight: free was about8.7GiB; reproducible Go build cache is22GiB at /Users/rrong/Library/Caches/go-build, owned large scratch artifacts about472MiB. Before T07 6GiB data/peak tests, after all build/test processes are terminal, a reproducible-cache cleanup and fresh space measurement are available. Never remove originals, immutable upgrade backups, exact old f829 proof binaries, or change retention30days/min10/5GiB or budgets.
