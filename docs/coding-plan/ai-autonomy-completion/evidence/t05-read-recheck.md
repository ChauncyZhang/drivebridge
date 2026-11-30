# T05 已接受读取意图的自动复核

本证据覆盖已保存到worker的纯读取请求在条件变化后的自动衔接，以及独立原任务F3对旧失败的核验关联。T04/T05及全部R01–R12、V01–V22、S01–S44仍未整体验收。正式0.2.43、账号盘和SK设置未改动，没有真实模型或云端调用。

## 行为与证据

实际Pipeline→Engine RED复现：文档恢复可读、当前策略版本改变后，旧读取请求仍停留waiting_condition。现在增加可选的认证只读复核通道，绑定原ActionID/hash/Expected。它不增加第八个恢复动作，也不代表该动作已经完成。Store先检查原请求、生产者StartedAt/ReadBinding、取消和原任务身份，并返回读取RetryAt与原job.NotBefore的较晚值，期限到达后才允许捕获当前证据。策略仍须允许当前账号盘自动处理，manager取消也必须通过检查。

程序按当前原任务状态返回恢复、合并或转换的下一阶段；任务沿用原owner/episode/cycle和已消耗预算。旧worker请求保持不可变，管理器记录observation_superseded，不给旧读取动作制造完成回执或学习证据。后续仍通过原执行器完成同步，原job独立F3才是成功依据。成功动作后的进度与本次复核共用阶段选择逻辑。

二进制策略变化单独RED：CaptureEpoch有意排除策略及易变metadata hash，导致仅改变策略时仍被误认为条件未变。现在单独确认当前策略变化，二进制原job也能自动继续。等待中的任务经过repository重启，原有/status被动唤醒机制将其送回核验阶段；唤醒本身不读取正文、不调用模型，也不要求重置耗尽的周期预算。

独立原F3的实际RED显示，原job已经完成时，旧纯读取请求会使ResolutionCandidates排除整个原失败。现在规范refresh_document/refresh_metadata请求可参与原owner/episode/generation的核验；仍要求原SourceBinding及完整不可变F3证明。旧读取请求保留，旧读取回执仍为unknown；没有额外云端读取或写入。mutable/observe_pending请求不走该替代路径，新保存、取消、错误证明和缺失F3均被拒绝。

| 受控场景 | 数量 | 已验证边界 |
|---|---:|---|
| 文档恢复、文档策略、二进制策略、等待后重启 | 4 | 原job完成一次；旧意图不改；原周期预算仍耗尽；无模型调用 |
| 关闭/审核/撤范围、两种取消、新保存、错身份、两种冷却、源未恢复 | 10 | 未授权不新增读取/写入；冷却保留原持久期限；新保存变stale |
| 原任务先完成及反例 | 7 | 原F3单独核验；旧读取不冒充成功；无新源读取 |
| 实际认证IPC | 5 | 当前mount/profile/ActionID/POST限制及原请求完整透传 |
| 复核回复约束 | 21 | 错动作/hash/Expected/owner数据、未知或矛盾计划等不能推进 |
| Store接受边界 | 10 | 旧seal缺失、取消、错误请求/资源、新generation、已有完成证明及两种持久冷却 |

本轮57个受控场景通过。未知/矛盾计划的RED修复后才可进入下一阶段；不把复核回复当作执行回执。初期fixture时钟未相对自身期限推进，修正后才判定GREEN；另以修正后的fixture临时关闭复核入口，四个正例全部失败，恢复完全相同源码后再次通过。二进制实际读取错误会返回transport error并保存unknown；fixture按该实际行为建模。原job的冷却包含调度抖动，因此校验持久化NotBefore且不早于服务端期限。

## 验证与未完成边界

最终源码提交、退出码及SHA清单由同目录manifest记录。组件、全量Bridge+CLI、相关ai/store/sync/manager race均exit0，Node47通过；race无数据竞争，只有既有macOS linker warning。全量manager209.239s/store110.657s/sync203.619s/CLI6.338s。最终检查结束后源码未改变，临时回归检查也已精确还原。

仍须完成从未送达worker的纯读取请求及source/policy变化后的完整审计和接续；当前“已接受意图”测试不证明缺失意图的场景。保存于executing阶段的请求遇到策略变化时，也必须先保留并核验原请求，再决定重新捕获，不能丢失旧读取的RetryAt或审计。这些内容、V06/V07汇总及T06的legacy/rolling/floor/保护协议、T10所有被动到活跃的原子QueueSize准入仍为必做项，不做中间安装。
