# T05 原执行器恢复矩阵（持续验收）

此矩阵归并V06/V07已有代码证据，不能替代T11冻结独立评测、T12本机原7项结果或宣告T04/T05完成。完整R01–R12、V01–V22、S01–S44不变。

| 事实场景 | 允许续接及成功判据 | 对照与代码证据 |
| --- | --- | --- |
| 原mutation从未派发 | 原guard的durable NotDispatched；仅准入同job，独立F3才成功 | sync/ai_recovery_not_dispatched_test.go：TestAIRecoveryGuardRejectionUsesDurableNotDispatchedEvidence；不能把前步已写误称整个job未派发 |
| 原job准入请求未到worker | 明确ErrAIReceiptAbsent及当前身份/策略一致时，仅重送同原请求；同cycle预算 | sync/ai_job_missing_admission_test.go：TestMissingWorkerAdmissionContinuesSamePipelineRequestAndBudget；unknown不会走absence分支 |
| 原job准入前/后进程中断 | 原JobBinding+当前原journal守卫，恢复同job准入，不能创建替代job | sync/ai_job_admission_crash_test.go；ai_job_admission_fence_test.go；store/ai_job_recovery_test.go |
| 云端已写、响应丢失 | 保持unknown，只回读；不可重发相同mutation | sync/ai_recovery_test.go：TestAIRecoveryUnknownNeverReplays；ai_recovery_partial_test.go；ai_observe_crash_test.go |
| 多步写入、前步已核验、后步guard拒绝 | 保留已核验前步，只继续剩余原计划；F3单独确认 | sync/ai_recovery_not_dispatched_test.go：TestAIRecoveryVerifiedStepThenGuardRejectionDoesNotBecomeNeverDispatched；ai_observe_crash_test.go |
| 只读请求未到worker、策略变化或独立F3先完成 | 认证原job进度决定下一阶段，先归档完整旧请求；不虚构旧read回执 | sync/ai_read_missing_test.go、ai_read_recheck_test.go、ai_read_superseded_test.go；ai/read_missing_test.go |
| 只读实际成功、回执前崩溃 | 原读结果+原请求receipt原子提交，查询不再读云端 | sync/ai_read_recovery_crash_test.go；store/ai_read_recovery_test.go |
| 创建丢响应、候选唯一且内容吻合 | 完整父清单+原input内容核验；观察receipt原子保存候选；原执行器再次核验后认领/改名/F3 | sync/ai_recovery_creation_test.go、ai_creation_crash_test.go；store/ai_creation_observation_test.go |
| 创建多候选/不可见/不匹配/权限拒绝 | 保持原未知或技术等待，不新建、不认领，不把不可见推断为删除 | sync/ai_recovery_creation_test.go；create_observer_test.go；online_recovery_test.go |
| 目录刷新前/后中断 | 同原诊断周期、准入后verifiedAt及独立目录失败消解；读取成功不能证明其他文件job成功 | sync/ai_recovery_crash_test.go；store/ai_recovery_observation_test.go |
| 命名空间move/rename/delete | 同原namespace执行器、精确token/kind/parent/目标位置、完整清单CAS | sync/ai_namespace_resolution_test.go、namespace_online_test.go；无通用AI namespace可变重试 |
| 命名空间父依赖暂不可用 | 父任务独立确认后继续同原namespace；期间原故障保留 | sync/ai_namespace_resolution_test.go：TestAINamespaceParentDependencyKeepsOriginalFailureUntilParentReady |
| 限流/服务冷却/读中新RetryAfter | 保存最大deadline，先等再读/准入；Store重启不缩短 | sync/ai_recovery_cooldown_test.go、ai_read_recovery_cooldown_test.go、ai_read_missing_test.go |
| AI关闭/取消/撤销范围/新保存/错误账号 | 历史已提交回执只读；新准入重验当前策略/身份/版本；不丢原意图 | ai/intent_policy_test.go；sync/ai_job_admission_fence_test.go、ai_creation_crash_test.go |
| 登录凭据失效 | 无已实现自动refresh能力则waiting_login；验证凭据epoch变化再恢复 | manager/ai_observation_test.go、ai_waiting_test.go；不得伪造登录或反复开新cycle |
| 缺失apply回执经过策略变更 | 明确absence后归档原apply，当前输入/策略重验，保留原owner/cycle/预算；实际两种策略时序在预算耗尽时均完成1次写入和最终repair F3 | sync/ai_apply_missing_test.go、ai/apply_missing_test.go；最终源码c8d3b47b888f8ed1443886a38e56a2f0fbd70adf，见t05-apply-missing.md |
| 已接受AI可变job经过策略变更 | 认证原apply→accepted job绑定、当前策略下原job准入和最终原repair F3；旧请求和原owner/cycle/预算保留 | sync/ai_apply_policy_pipeline_test.go、ai/apply_continuation_test.go、ai/recovery_policy_test.go、manager/ai_apply_receipt_test.go；源码339afd71ce4c30d37562ed74e6f8790cb88d3824，见t05-accepted-policy.md |

T05技术恢复闭环已通过task-done5全量Bridge+CLI退出0，源码339afd71ce4c30d37562ed74e6f8790cb88d3824，完整退出码及归档见t05-accepted-policy-sha256.json和t05-completion-tests.log。52个新增场景补齐实际接收交接和原冲突失败F3关联；T04仍需完成T06旧任务/逻辑owner/取消/预算交接。此处不宣告全目标完成。旧writer、reader-floor、legacy滚动预算/intent采纳及保护集合属于T06；所有被动→活跃路径的原子QueueSize准入属于T10，当前入队上限不能替代它。
