<!-- coding-plan: {"work_id":"ai-autonomy-completion","stage":"development","review_status":"passed","design_sha256":"36f4b8ce5813eaf4c67c223e91a60905a97ded6654497ccca98c2aeff81ed33b"} -->
# 账号盘自动处理完善 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 实现并验证设计R01–R12、V01–V22及S01–S44；系统Goal“开始优化 直到每项都验证通过”保持完整，单个阶段通过不代表Goal完成。

**Architecture:** worker持久维护事实索引并认证分页交接；runner持久intake、预算和等待生命周期；manager管理账号级维护与跨进程保护屏障；原执行器拥有写入与最终证明。AI只选择受控动作和内容候选。

**路径约定：** Files 中产品路径统一相对于 `internal/bridge/`；文档路径相对于仓库根。

**Tech Stack:** Go/bbolt、现有Responses协议、认证IPC、codec、Git历史仓库、现有macOS原生包；UI使用现有JS测试环境。

**Spec:** `docs/coding-plan/ai-autonomy-completion/design.md`（已复核，用户已明确启动执行）。

## Global Constraints

- 一个账号盘、默认自动处理，不增加用户操作目录选择；本地文件SK，不输出密钥。
- worker是mount store唯一writer，runner是AI repository唯一writer；不得同时打开运行中的mount DB。
- 不跨身份、不绕过取消/停用、不重放未知mutation、不删除保护版本、不擅自调大预算。
- 现有预算100/8/2、65536字节、队列20、90秒/300秒/3候选/24h3entry周期保持；等待/重启不重置。
- 已安装0.2.43保持可用；真实故障仅在同盘测试资源内注入，正式异常先只读核验。
- 未满足真实服务/平台/故障设施的检查保持未通过，不用mock或probe替代。
- 所有新签名为拟新增；每任务开始以已完成依赖的实际签名核对，常规实现决定记ledger，不重新询问已批准方向。

## Review Focus

1. 最近8项全queued时，全量失败仍可持久发现；任务T01/T02覆盖10000健康+100失败、分页并发和满队列。
2. 旧writer重新打开、删除源记录、崩溃恢复使索引陈旧；T01/T06/T12覆盖重建、旧协议拒绝及缺证据停写。
3. 不同profile的空EntryID、原episode重试、跨日预算、取消恢复；T02/T04覆盖目标键和唤醒反例。
4. 历史发布前新保护/失联worker、补偿前后撤权；T06/T07/T11覆盖两种屏障顺序与V19三时序。
5. 正文正确却来源不完整、未知动作被当成功、无测试匹配退出0；T03/T05/T08/T11/T12覆盖独立oracle、F3和执行数量。

## 需求和代码差异映射

| 需求 | 当前差异 | 任务 |
|---|---|---|
| R01 | discovery依赖Recent及有限status；没有全量故障交接 | T01/T02 |
| R02 | 有OnlineFailure但各域证据与明确缺失原因不足 | T03 |
| R03 | 已有7描述符及受限执行，真实上游恢复不完整 | T05/T11 |
| R04 | 一次性Compact、超时/空间缺少续跑和跨worker保护闭环 | T06/T07 |
| R05 | stopped为终态、条件恢复及后续修复关联不完整 | T04 |
| R06 | 复杂不等长冲突目前fail-closed；需可靠细分及实测 | T08 |
| R07 | 已有窄格式规则，组合覆盖/负例及跨例验证需扩大 | T09 |
| R08 | 技术共因共享诊断尚未形成完整闭环 | T10 |
| R09 | 有限额字段与错误，缺全量健康、预算归因和效果核对 | T02/T04/T10 |
| R10 | 有补偿基础，需跨版本/撤权/真实验证 | T08/T11 |
| R11 | 正式设置已绑定唯一盘，继续保证无需额外范围设置 | T02/T10/T12 |
| R12 | 新目标/屏障/索引需版本与兼容验收；不能外推旧证据 | T01/T06/T11/T12 |

### Task 1: 持久全量故障索引与分页事实（T01）

**Files:** Create `model/ai_failure.go`、`store/ai_failure_index.go`、`store/ai_failure_index_test.go`；Modify `store/store.go`统一put索引钩子和初始化，必要的删除清理入口。

**Interfaces:** 新增 `model.AIFailure`（Seq/Domain/Target/EpisodeID/EvidenceHash/Generation/Failure/NotBefore）、`AIFailurePageRequest{MountID,After,Through,Limit}`、`AIFailurePage{Through,Next,Done,Indexing,Items}`；`(*store.Store).AIFailuresPage(context.Context, model.AIFailurePageRequest) (model.AIFailurePage,error)`。Limit默认100、有效1..500；初始Through=0冻结high-water，Next仅推进已遍历事件。

- [x] 先写 `TestAIFailureIndexFindsAllFailedDirectories`：10000健康+100失败，页长17，必须只返回100条独立失败，包含正确entry、各自错误码/冷却；正常queued/stale不变成故障。
- [x] Run目标测试，Expected: RED（接口/行为缺失）；补 `TestAIFailurePaginationConcurrentChanges`、`TestAIFailureIndexReopenAndResolvedSources`，覆盖页间变化、恢复、源删除及重新打开。
- [x] 实现文件job/冲突、目录Online、namespace事实索引：失败→新序号，事实变化→新序号，重复相同事实不换episode；resolve/tombstone/superseded消除当前行。全局序号单调不复用；索引行不含正文/原始token。
- [x] 初始化/重开按有界batch回填并与当前事实核对；旧writer可能不维护新索引，不能仅凭存在版本标志信任旧结果。未完成返回Indexing，不报告空健康。查询对已删除/过期源再验证，不能错误恢复成功。
- [x] Run `go test ./internal/bridge/store -run TestAIFailure -count=1`，Expected:所有指定测试真实运行且PASS；再运行store回归及必要race，记录耗时/分页数量。
- [x] Commit产品及测试，记录RED/GREEN与兼容决定。

### Task 2: 认证分页交接、持久intake与分项健康（T02）

**Files:** Create `ai/intake.go`、`ai/intake_test.go`、`manager/ai_failure_discovery.go`及测试；Modify `model/ai.go`、`manager/{worker,ipc,ai_ipc}.go`、`ai/repository.go`、`ui/assets/ai-view.js`及相应Node测试。

**Interfaces:** `Manager.AIFailuresPage(ctx,mount,request)`经POST `/ai/failures`且严格绑定worker mount；`Repository.AcceptFailurePage(ctx,scope,page,limit)`持久保存规范episode/owner键、游标和waiting_slot；file/directory/namespace/profile_history使用显式目标类型，history不得伪造EntryID。

- [x] 写V01–V04集成RED：Recent8均queued仍发现全部；活动队列20，其余持久可见；进程在intake后/游标前崩溃；重复交接不重复准入。
- [x] 实现worker端直接事实分页，不依赖昂贵/截断UI status；旧端不支持时明确waiting_upgrade，禁止回退成“已扫描完”。runner先intake落盘再确认游标，队列满不吞异常；恢复/规则证明仍独立核对。
- [x] 接入manager的profile历史异常发现（只读事实及显式history目标，执行由T07实现）；新增分项健康及覆盖数据，不改变旧cloud_state的文件同步语义。
- [x] Run `go test ./internal/bridge/ai ./internal/bridge/manager ./internal/bridge/ui -count=1`、相关Node测试。Expected:完整故障处置集合可核对；跨mount/profile拒绝；无模型调用发生于纯扫描。
- [x] Commit，记录真实7目录只读发现的实施条件；当前正式运行仍旧端时不得虚构已接入。

### Task 3: 诊断事实、动作约束和具体反馈（T03）

**Files:** Modify `sync/{ai_capture,ai_directory,ai_metadata}.go`、`ai/{prompts,pipeline,protocol}.go`；Create `ai/diagnostic_evidence_test.go`，扩充manager IPC反馈测试。

**Interfaces:** 捕获输出绑定身份/阶段/API码/派发/版本/能力/证据缺口；延续`AIValidationFeedback`固定代码，新增证据类型不接受模型自证。

- [x] 写V05/V21 RED，区分权限拒绝、不可见、未知码、非法/截断输出和UTF8偏移；确认原始错误文本和密钥不成为工具指令。
- [x] 实现只读核验与明确缺失原因；未经核实的1061007保持unknown；schema/字段错误在预算内修正，能力不支持明确等待。
- [x] Run AI/sync/manager目标与回归，Expected:反例0次变更，正例可进入下一合法阶段；Commit。

### Task 4: 等待原因、事件唤醒与修复关联（T04）

**Files:** Create `ai/waiting.go`、`ai/waiting_test.go`、`ai/resolution.go`；Modify `ai/{repository,pipeline,runner,budget}.go`、`manager/ai_notifications.go`及UI。

**Interfaces:** `WaitReason/ResumeCondition`绑定原Task/Cycle；`Repository.WakeEligible(ctx,event,now)`只迁移匹配且未取消任务；`ResolutionProof`绑定原owner/episode/job/generation与最终证明。

- [ ] 写V08/V09/V13/V18 RED，假时钟跨UTC日界、取消/停挂载、policy变更、较新保存和无证明恢复。
- [ ] 实现按条件唤醒及有界核验；日预算与周期上限分别处理，修复不抹原错误/用量；同原因通知合并，失败可见。
- [ ] Run ai/manager/UI套件。Expected:日限制合法恢复、周期计数不清零、取消不复活；Commit。

### Task 5: 上游恢复和未知派发实际闭环（T05）

**Files:** Modify `sync/{ai_recovery,ai_recovery_progress,online_recovery}.go`、`ai/recovery.go`；扩充sync/manager恢复及namespace测试。

**Interfaces:** 沿用`AIRecoveryRequest/AIActionResult/AICompletedRecovery`及原7动作；namespace新增动作必须经过原namespace精确身份执行器，不把普通job重试套用到目录删除/移动。

- [x] 写V06/V07 RED：请求未发、写后丢响应、部分写入、创建多候选、权限拒绝、冷却和父依赖。
- [x] 实现原任务准入、观察与后验关联；一次读成功不能代替原任务完成；未知回执不生成第二次mutation，无已实现刷新能力则等待登录。
- [x] Run sync/ai/manager恢复套件及race。Expected:可恢复夹具完成，unknown重放0，无错误认领；Commit。

### Task 6: profile保护屏障、协议下限与引用交接（T06）

**Files:** Create `platform/history_protection.go`及平台适配/测试、`manager/history_protection.go`、`store/history_protection_protocol.go`；Modify history/store新引用准入路径及reader-floor迁移。

**Interfaces:** `AcquireHistoryProtection(ctx,profileIdentity,shared bool) (release,error)`跨进程固定锁inode；`HistoryProtectionSnapshot`带profile/root/instance/revision/fence；manager排他协调发布，worker共享保护引用提交。

- [ ] 写V10/V20 RED，涵盖早期快照后新增引用、两种屏障先后顺序、失联/重启、旧writer在发布后重新启动。
- [ ] 盘点并接入未同步/冲突/补偿引用、pin、读租约和根成员变更；屏障先于entry/策略/store/history局部锁，生命周期最外层；只读快照RPC不重入引用准入。
- [ ] 在原 `history.lock` 排他内迁移 `active.json` catalogue至schema2，后续发布持续保持2；旧Repository每次locked经refreshEpoch拒绝，旧LeaseVersion经Version失败释放。已有读租约仍参与保护快照。mount store schema升6，AI repository新目标/等待迁移升3；保留旧预算/回执/取消。备份及升级在正确所有权内进行；失联仅可取得离线独占后读取，否则waiting_protection_snapshot，禁止发布/删除。
- [ ] Run platform/store/history/manager保护与迁移测试及race。Expected:无悬空引用、无死锁；旧已打开Repository、旧新启动进程、发布后旧进程三组反例明确拒绝，且不破坏已有租约；Commit。

### Task 7: 分批续跑的历史维护（T07）

**Files:** Create `history/maintenance_job.go`、`history/maintenance_job_test.go`、`manager/ai_history.go`；Modify `history/compact.go`、`manager/history_maintenance.go`。

**Interfaces:** `MaintenanceJob`绑定profile/identity/旧epoch/head/policy/candidate/checkpoint；`StepMaintenance(ctx,job,budget)`输出进度/等待/完成证明；T06屏障用于最终核验发布和延迟清理。

- [x] 写V10–V12 RED：至少20000版本/~6GiB受控仓库，中断3次；候选损坏、空间不足、保护集合变化和保护内容超过预算。
- [x] 实现分阶段测量、分块校验/检查点、尾部追赶、短排他发布与原宽限清理；补拷释放屏障，不占长全局锁；不删升级备份/用户原件。
- [x] 区分逻辑占用、峰值/物理空间、保护占用；合法超额返回over_budget_protected，不偷改30天/10版本/5GiB政策。
- [x] Run history/manager套件与受控大仓库验收。Expected:所有保护hash可读，恢复不从0开始，构建阻塞时读/归档能先完成；Commit。

本机集成和物理规模验收记录见 [T07 历史维护验证](evidence/t07-history-maintenance.md)。跨平台原生与发布门槛仍由 T11/T12 验收。

### Task 8: 复杂合并与安全补偿（T08）

**Files:** Modify `ai/{merge_context,validator}.go`、`sync/{ai_apply,ai_undo}.go`及三方合并测试；新增对照标注fixture。

- [x] 写V14/V19 RED：不等长复合修改、段落移动/重复锚点、删除与修改、中文转义、新草稿及并发远端变化。
- [x] 仅在可靠对应证据成立时细分；保留本地意图默认、独立变化及资源；不通过放宽验证让样例“成功”。
- [x] 补偿A授权有效完成、B派发前关闭0准入、C派发后关闭只确认三时序独立验证。
- [x] Run ai/markdown/sync和补偿套件。Expected:允许结果集合/账本完整，无法证明边界时停写；Commit。

本机复杂合并、补偿和受管 CLI 验收见 [T08 复杂合并与安全补偿验收](evidence/t08-merge-undo-validation.md)。真实服务门槛仍由 T11/T12 验收。

### Task 9: 组合格式、规则学习和隔离（T09）

**Files:** Modify `markdown/{codec,transform_proof,simulation}.go`及对应算子、`ai/learner.go`、`sync/{ai_rules,ai_promotion}.go`。

- [x] 写V15/V16 RED，组合HTML/列表/表格、图片和链接保护，以及相同结构不同正文和污染负例。
- [x] 实现受测算子组合和内容/结构/资源独立核验；F3后才发布，缺算子不能把文字标识当代码；不学习业务常量。
- [x] Run markdown/ai/sync/store规则套件。Expected:负例误命中0，推广证据可核对，坏规则隔离和补偿不覆盖新编辑；Commit。

本机规则用例和五包回归见 [规则学习与模型响应验收](evidence/t09-t11-rules-and-responses-offline.md)。真实服务与 Windows 原生验收由 T11/T12 独立记录。

### Task 10: 共因诊断、成本与单盘体验（T10）

**Files:** Create `ai/cause_group.go`、`ai/metrics.go`及测试；Modify manager通知、AI控制API及 `ui/assets/ai-view.js`。

**Interfaces:** 共因key绑定配置/身份/阶段/cause/API码/outcome/凭据epoch/policy/能力；`BudgetUsage`显示已用/剩余/未知usage，不泄露secret_ref或跨目标正文。

- [ ] 写V17/V18 RED：100个同因技术错误、夹杂不同身份或正文冲突；同原因通知20次输入。
- [ ] 共享技术诊断和冷却，逐对象核验；各域公平推进；唯一账号盘自动绑定，用户不用设置额外范围。
- [ ] Run ai/manager/UI与Node套件。Expected:稳定分组诊断最多1次、跨身份无复用、计数与请求记录一致、一次必要待办；Commit。

### Task 11: 160案例与真实服务/原生验证（T11）

**Files:** Create `integration/autonomy_evaluation_test.go`、`integration/testdata/ai-autonomy/manifest.json`及fixture；扩充 `ai/evaluation.go` 的分类/结果模型。仓库根新增 `scripts/ai-autonomy/evaluate_native.py`，证据放 `docs/coding-plan/ai-autonomy-completion/evidence/`。旧 `TestAIModelEvaluation` 仍是旧六桶门槛，不作为新160例的验收入口。

- [x] 固定manifest schema1：case_id、bucket、scenario_ids、fixture_hash、expected_disposition、allowed_outputs/semantic_invariants、resource_ledger、auto_eligible、required_layers、repetitions。八桶固定30/25/20/20/15/10/20/20，共160例，至少40个应等待/停写反例；44场景都有正反例断言。auto_eligible及允许结果在运行前冻结，oracle独立于模型，指定用例未执行必须失败。执行结果见 [固定验收清单](evidence/t11-frozen-manifest.md)。
- [ ] 新Go入口 `TestAutonomyEvaluationManifest` 验证160例/八桶/反例/44场景及分母冻结，`TestAutonomyDeterministicEvaluation` 跑组件/进程/故障注入且不产生外部调用。原生harness持久resume journal绑定manifest hash、source、case/run、原task/owner/episode及前后证明；原子写检查点，恢复先观察旧任务，再处理下一例。所有真实模型调用经现有manager队列及持久预算repository，不直接打开运行库，不使用t.TempDir新预算，不要求DailyCalls≥trials、不调大预算；遇日限额持久等待到合法日界，周期限额维持原处置，生产任务优先。代表性案例各3次独立运行。
- [ ] 在同账号盘专用测试资源验证真实7失败处置、上游恢复、docx/md、图片/表格、重启、规则复用及补偿；真实断响应/第二账号未配置时继续搭建受控条件，不能将其标通过或提前完成Goal。
- [ ] 记录source/prompt/schema/policy/bundle、dispatch/receipt/F3、token/费用未知、前后hash和失败日志。Expected:确定性恢复100%、标注可处理集≥85%、来源记录100%、规则误匹配0、第二例零模型≥90%，所有安全不变量0违例。
- [ ] Run `go test ./internal/bridge/integration -run '^TestAutonomy(EvaluationManifest|DeterministicEvaluation)$' -count=1`；运行原生入口 `python3 scripts/ai-autonomy/evaluate_native.py --config <正式config.json> --manifest internal/bridge/integration/testdata/ai-autonomy/manifest.json --resume <持久验收journal路径>`。非零退出/待日限额/缺真实层均不能生成全通过报告；无SK参数。完成率=已证明自动完成/预先冻结auto_eligible；零模型复用率=第二例零模型成功/预先冻结第二例集；计入失败与未执行，不能删改分母。Commit实测材料；无证据项继续保留，不以仅接口探测通过替代。

普通文件原生入口已支持[云端基线准备](evidence/t11-native-file-provision.md)、[保存前基线](evidence/t11-native-file-baseline.md)、[挂载基线和远端测试修改](evidence/t11-native-file-remote-edit.md)、[专用文件保存](evidence/t11-native-file-submit.md)、[原故障与任务关联](evidence/t11-native-original-discovery.md)和[最终内容独立回读](evidence/t11-native-file-readback.md)。真实飞书测试资源和终态评分待执行。

### Task 12: 全量审核、候选安装与最终完成审计（T12）

**Files:** 审核报告及安装/迁移/证据manifest；仅必要打包修复进入对应产品文件。

- [ ] Run完整Go/Node/packaging回归、相关race及原生必需验证，确认无空测试匹配。
- [ ] 一次独立整体代码审查；Important/Critical逐项RED→GREEN及全套回归；不循环派发整分支审查。
- [ ] 按此前本地安装偏好准备候选/备份与维护安装；保持一个账号盘及SK文件策略，核对真实scope、队列、目录、历史和AI分项；未验证不覆盖完成状态。
- [ ] 逐条审计R01–R12、V01–V22、S01–S44与全部阈值/命令/产物，证据弱或缺失即继续工作；全部满足后才更新系统Goal complete。

## 依赖与执行记录

T01→T02→T03/T04→T05；T06→T07，T02提供history发现而T07提供执行；T08/T09依赖既有codec/证明并与T04关联；T10整合发现/生命周期；T11覆盖所有任务，T12最终审计。共享接口的实际签名和变更在每任务brief及ledger记录。

development-gate见同目录JSON。已完成一轮独立复核并处理两项实质意见，见development-review.md。用户已明确启动完整Goal，无需再次询问是否开始。实现及证据状态以逐任务ledger为准；本计划中所有checkbox初始均未完成。
