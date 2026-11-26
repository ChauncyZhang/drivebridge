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

可选“审阅后处理”没有交付，配置会明确拒绝该 mode；自动/仅诊断/关闭均有实现。停止挂载时的任务等 worker 可用，不能声称已实现离线完整诊断。自动发现语义退化仍依赖可机器确认的证据，界面支持隔离规则和补偿；不能宣称检测任意语义错误。新建文档首次格式降级原文仍被保留，但创建前原始样式不保证可在目标系统表达，不能承诺一键恢复不支持的格式。

## 发布门槛

真实 Responses+隔离飞书写入、macOS/Windows 原生驱动及安全存储、两平台安装包运行、独立标注120例的真实模型质量评估尚未运行。这些门槛缺失时，结论为发布验收未完成。仓库 synthetic-120.json 明确未独立标注，不用于宣称85%/90%质量目标达成。

完整日志、机器审核记录与决策清单在最终验证后归档。本报告不授权生产外部写入，也不代表已合并、推送或发布。
