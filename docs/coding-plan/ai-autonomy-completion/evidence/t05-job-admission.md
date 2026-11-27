# T05 原恢复请求与原任务准入

本证据仅覆盖本轮原任务准入组件；T04/T05及全部 R01–R12、V01–V22、S01–S44 继续执行。正式0.2.43、账号盘和SK设置未改动，没有真实模型或云端调用。

## 实际故障及修复

实际子进程在原 Engine 的两个提交边界直接退出，跳过 Store.Close：保存恢复意图之后，以及原 job 已准入但尚未返回结果。RED显示三个准入描述符在第一个边界重启后均将原 job 永久留在 blocked。现在仅对 retry_not_dispatched/replan_latest/resume_dependency 保存原 JobBinding，绑定原 scope、资源、路径、generation、本地输入、job、base和bundle。原回执查询可以在当前自动处理授权、策略、身份、输入和冷却都有效时，重新进入同一原任务的准入。没有生成第二个 job 或新的 ActionID，也不直接写云端。27个实际进程中断场景包含AI关闭、本机取消、manager取消、新保存、错误身份、冷却和策略变化。

另一实际 Pipeline→Engine RED是管理器保存请求后，尚未把它交给worker，后续永久等待一个不存在的回执。当前worker明确返回 ErrAIReceiptAbsent；只有相同的规范原任务准入请求、当前auto/原策略/原操作范围/未取消时才能回到执行阶段。未知回执、观察未决写入、namespace、错误hash/版本/输入/目标均不能走这条路径。15个条件场景及实际原任务F3集成通过；耗尽的原周期调用预算仍耗尽，没有模型调用或预算重置。

## 准入提交时的取消与冷却

新增实际RED表明，本机取消、manager取消和新增服务端冷却若发生在保存意图后、真正准入前，仍会把原job改成queued。现在第二次AIAdmission再次检查本次ActionID的manager取消；Store在同一事务里验证规范原请求、JobBinding、原身份/generation/输入、取消、原操作结果、冷却和规则隔离，再对同一原job执行策略再准入和恢复。原ResumeJob/ReauthorizeAIJob的逻辑抽为事务内部函数，保留普通调用的原有行为。

6个实际准入边界场景通过。21个Store场景同时检查只读资格与接受事务，覆盖旧绑定/旧时间、错误hash/版本/描述符/参数/namespace/input、损坏ActionID、取消、两种冷却、未知操作、新保存、资源与bundle变化、已准入及非法结果状态。额外RED发现接受事务会放行rejected结果，现已拒绝。旧记录缺少新绑定时保持未知，交由T06版本化迁移处理。

## 成功判定

准入、读取、排队均不等于原任务完成。所有正例最终仍由原执行器完成并发布，再对原job的独立F3、所有不可变blob及完整回执绑定进行核验。故障恢复沿用原ActionID、Expected、owner、cycle和已消耗预算。原子事务失败不留下部分策略授权；结果未知时不重放云端mutation。

本轮新增70个受控场景：27实际进程中断、6实际准入边界、21Store边界、15不存在回执的条件分支、1实际Pipeline→Engine原F3/预算集成。已有部分写入、唯一创建候选、namespace和未知写入反例也纳入相关组件及race回归。

## 验证记录及边界

验证源码提交：`2d446a12674fd311fabad62566a95e1eb60b1dd7`。最终组件、`go test ./internal/bridge/... ./cmd/feishu -count=1`及相关ai/store/sync/manager race均exit0；Node47通过。全量manager210.489s/store110.046s/sync194.518s/CLI6.228s。race只有既有macOS LC_DYSYMTAB linker warning，无竞态报告。所有检查均已结束；原始日志、实际退出码和SHA清单位于本目录。

发现准入取消缺口后，中间全量运行被主动终止，exit143，保留为 before-fence-interrupted 日志；它没有计入通过结果。所有最终检查均使用之后冻结的同一份源码。

下一项必须完成只读pending在策略/source expected变化后的自动重新判断，以及独立原F3超越pending只读动作时的准确关联。T06须包含JobBinding/ReadBinding/观察快照及新状态的版本下限、旧writer拒绝、备份和引用保护。T10须补齐所有被动回执阶段转回活跃阶段的原子QueueSize准入，保留原阶段/请求/周期，不能用既有intake/wake测试代替该边界。上述项均为整体验收前的必做内容，不是本轮已完成能力；不执行中间安装。
