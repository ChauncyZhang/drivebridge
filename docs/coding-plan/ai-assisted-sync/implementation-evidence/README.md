# AI 自主同步实施证据

基线为本地 main `5098fd2e96d70eca2d82bf6272992cd511222aee`，功能分支为 `codex/ai-autonomous-sync`。本报告区分代码实现、合成环境测试与真实发布验收。

已实现的主链为：规则失败 → 后台 Responses 诊断 → 自动合并/格式修复/受限恢复 → 新鲜输入校验及原子 receipt → 原执行器写入 → 实际回读 → 窄规则学习与自动复用。用户一次配置 URL、模型、SK 和挂载范围后，自动流程不等待页面或逐项批准。AI 不具备任意代码、命令或 API 执行权。

## 需求与证据

| 需求 | 实现入口 | 可检查测试 |
| --- | --- | --- |
| R01 Responses/探测 | ai/client.go、protocol.go、capabilities.go | ai/client_test.go（含协议与探测测试） |
| R02 后台自动处理 | ai/runner.go、pipeline.go；manager/ai_runner.go、ai_ipc.go | integration/TestAIAutonomousEndToEnd，runner/lifecycle tests |
| R03 自主合并/草稿 | ai/validator.go；sync/ai_capture.go、ai_apply.go | TestAIMerge*、TestAIEditedDraftIsPrimaryAndHistoryPreimage |
| R04 格式验证 | markdown/transform_proof.go、simulation.go；sync/ai_apply.go | TestAIFormat*、TestAIPlainFormatCannotDropText、TestAIPreCreate* |
| R05 自动学习 | ai/learner.go；sync/ai_rules.go、ai_promotion.go | TestAILearnOnlyConfirmedThenReuse、TestAIRulePromotesOnlyAfterTwoConfirmedDistinctDocuments |
| R06 上游恢复 | sync/ai_recovery.go、ai_recovery_progress.go、ai_directory.go | TestAIRecovery*、TestAIDirectoryRecoveryLearnsWithoutDocumentGeneration |
| R07 固定规则/幂等 | store/ai_admission.go、ai_records.go；sync/ai_cycle.go | TestAIApplyDraftCASAndReceipt、TestAIGenerationCannotResetOriginalDiagnosticCycle |
| R08 回读/补偿 | sync/ai_apply.go、ai_undo.go；store/history.go | TestAIUndoPreservesNewEdits、TestAIPolicyOffStillVerifiesPreviouslyDispatchedWrite |
| R09 安全存储/预算/平台 | config/ai_settings.go；platform/ai_secret*；ai/budget.go | settings/session/budget/race tests；Windows 仅交叉编译 |
| R10 界面/通知 | ui/ai.go、assets/ai-view.js；manager/ai_settings.go | TestAIAutonomousUIHasNoApprovalDependency、UI/manager/packaging tests |

## 实现范围及限制

格式支持采用程序实现的有限 DSL；不能证明内容/表格关系/资源保留的转换会停止该对象。学习仅基于真实执行器回读得到的 F3 证据；同盘同类型的推广要求两个不同文档和不同输入、五个程序样例及保护负例。合成服务的 F3 用于测试执行逻辑，不表示真实云服务已通过。

恢复动作限定为元数据/文档/目录刷新、观察原操作、确认未派发后的重试、依赖恢复及合法重规划。登录、新权限、身份解锁及未实现维护动作保留为外部条件。Namespace 仅做元数据诊断，原核心 journal 决定重试；二进制仅做整体 hash 观察。未知派发永不因模型建议或一次未看见效果而重发。

可选“审阅后处理”没有交付，配置会明确拒绝该 mode；自动/仅诊断/关闭均有实现。停止挂载时的任务等 worker 可用，不能声称已实现离线完整诊断。已确认规则在使用前回放原证据；确定性的规则退化会自动持久隔离，并重建含其它有效规则的作用域。任意语义退化仍不能保证被机器识别，界面支持隔离和补偿。新建文档首次格式降级原文仍被保留，但创建前原始样式不保证可在目标系统表达，不能承诺一键恢复不支持的格式。

## 发布门槛

真实 Responses+隔离飞书写入、macOS/Windows 原生驱动及安全存储、两平台安装包运行、独立标注120例的真实模型质量评估尚未运行。这些门槛缺失时，结论为发布验收未完成。仓库 synthetic-120.json 明确未独立标注，不用于宣称85%/90%质量目标达成。

源码修复后的日志、机器审核记录与决策清单归档于本目录。参见 [审核 HTML](audit.html)、[审核 JSON](audit.json)、[原始审查](review-original.md)、[全部裁决及代价](decisions.md) 与 [执行账本](execution-ledger.md)。本报告不授权生产外部写入，也不代表已合并、推送或发布。

## 独立审查后的修复

修复涵盖格式候选与真实基线/远端的协调、删改与边界插入保护、逐冲突来源覆盖、当前草稿补偿、每次模型请求和 probe 的授权重查/在途取消、entry/身份约束前置、所有来源敏感目的地址遮蔽、配置文件隔离和 YAML 自动投影。

原生 worker 在暴露保存入口前准备默认规则 artifact 和一次升级备份；新 generation 在保存事务中选择并固定当时适用规则。DB 与 blob 拷贝的慢 I/O 不持前台 Store mutex，失败的自有备份目录会清理，并同步目录项。已验证的本机格式规则可在关闭模型后继续使用，单独关闭“使用学习规则”才停止它们。

临时 worker 离线进入可恢复等待；活跃挂载会监督 runner。关闭或取消 AI 后仍可协调已有 receipt 的结果，纯观察不占活跃队列。恢复请求保留取消 ID 和 recipe 来源，离线撤销清单在 admission 前生效。学习重放幂等、active artifact 独立固定；调度采用持久到期索引，成功任务7天后压缩模型原文，过期未引用 validation 可由 GC 释放。

预算约束包含剩余活动时间的调用 deadline、持久三方案/三周期限制和错误特定重试。大文档以多个完整变化窗口及可逆共享原文标记处理，草稿也参与窗口边界。标记哈希不算正文数字事实。格式和语义冲突叠加时转回自主合并规划，无法独立证明格式等价的混合结果不直接生成格式规则。

新增真实后台发现/IPC 测试也捕获并修复了并发调度问题：AI 提交和恢复现在经调度器消息入口排队，不能从 HTTP goroutine 直接修改调度表。修复后的最终全量及六包 race 已重跑通过。


## 最终本机验证

审核的代码提交为 `fc0ad6b3d418782759591ae610c2fa22984e66ea`；本目录后续文档提交不改变产品代码。

| 检查 | 实际结果 | 证据 |
| --- | --- | --- |
| `go test ./internal/bridge/... ./cmd/feishu -count=1` | 退出0 | [完整日志](logs/verified-final-full.log) |
| AI/markdown/store/sync/manager/integration 六包 `go test -race` | 6/6，退出0 | [完整日志](logs/verified-final-race.log) |
| 打包 Python 测试 | 55例通过，退出0 | [日志](logs/post-review-package.log) |
| AI 页面 JS 语法 | `node --check` 退出0 | 最终执行记录；仅语法校验 |
| Windows manager 交叉编译 | 退出0 | [日志](logs/release-code-windows.log)，没有真机运行 |
| 三种必需门槛缺 opt-in | 均按预期退出1 | [live](logs/release-required-live.log)、[native](logs/release-required-native.log)、[evaluation](logs/release-required-evaluation.log)；这些拒绝不代表发布通过 |

审查22项问题（含重新分级的通知问题）已修复，另有5项作者发现的问题已处理。M01 与 M03 仍为非阻塞延后项。旧失败日志保留作为历史证据，最终通过结论只引用 `verified-final-*`。race 日志保留 macOS 链接器的 LC_DYSYMTAB warning；最终退出0且无 data-race 报告。

`I14` 的代码和验收框架已交付，真实外部发布门槛未完成，因此审核结论为 **inconclusive / 发布验收未完成**。分支保留在本地，没有合并、推送或发布。

## 保存 SK 后的增量联调

后续代码与真实外部测试见 [真实联调记录](live-setup-2026-11-27.md)。旧审核结论及其代码范围保持历史状态，增量结果不表示完整发布验收通过。

## 本地明文 SK 存储增量

按用户明确偏好，0.2.39 默认持久保存已改为配置目录内的明文文件；测试配置旧钥匙串条目已迁移并删除，后台重启后的真实接口探测通过。详见 [存储改造与最新实测](local-key-2026-11-27.md)。原整体审核的历史安全存储说明、未运行门槛表仍保持其旧代码范围，最新结果以本增量为准。

## 格式协议和真实规则学习增量

0.2.40已修复mark候选choice枚举协议，完成两份真实文档的自动转换、云端回读、窄规则学习和同类文档推广；模型关闭后的不同输入复用及原阻塞样例重存同步均通过。最终测试挂载synced。预算控件已增加，旧预算保留。详见[真实格式链路记录](format-contract-2026-11-27.md)，不等同于任意格式或完整无人值守验收。

## 旧格式阻塞自动接管增量

0.2.41已实现确认规则自动接管安全的旧格式阻塞及F3历史关联。真实新样例在规则开启后无重存、无retry、无新增AI任务完成同步，job/generation/原始输入保持，历史标记resolved_by_rule；最终挂载synced。详见[自动规则恢复实测](rule-retry-2026-11-27.md)。这是路线第一项的交付，其它合并/恢复/格式扩展计划保持未完成。

## 真实 docx 自主合并增量

0.2.42为模型提供程序计算的UTF-8变更范围，修复真实冲突中“正文正确但来源账本连续被拒绝”的问题，并补齐非法范围反馈、独立改动来源及复杂复合冲突的安全停写。原有冲突升级后无需重存或retry，候选一次通过并完成F3和独立云端回读。详见[原生合并实测](native-merge-2026-11-27.md)；其它格式、上游恢复和整体发布验收仍须分别完成。
