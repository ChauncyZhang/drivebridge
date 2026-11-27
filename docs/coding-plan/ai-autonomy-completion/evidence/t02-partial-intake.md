# T02 队列交接组件阶段证据（任务未完成）

源提交：`c4d04cf42a1a7d038ce3b3b8e5f8e081d284c744`。只验证新组件，尚未替换正式runner的Recent轮询，未安装或执行云端操作。

1. 认证IPC分页：真实worker/store；逐目标独立错误；错误mount、修改profile或身份后旧worker事实均被拒绝。
2. 100个故障持久任务，20活动＋80waiting_slot；重开、丢失交接回执后的重复页不重复准入；取消不复活，腾位可提升等待项。
3. 同episode事实更新保留TaskID/CycleID；先用1次，重开后再用7次，第9次拒绝，验证原周期8次未清零。
4. 跨scope、未知目标、分页缺口及最后一项错误整体拒绝，任务和游标均不部分提交；空scope不报告已完成健康扫描。
5. 源消失有Removed增量通知，仅waiting_recheck，不伪造F3；目录新episode替代旧源时旧规划停止，新源仍可准入。
6. 两个profile的history目标不伪造EntryID，owner/cycle独立，在维护能力落地前停放waiting_maintenance，不进入文件执行器。
7. Prune保留intake引用的取消/账本元数据，清理老正文；后续同episode事实不能复活取消或断引用。

实际命令均exit0：
- `go test ./internal/bridge/ai -count=1 -v`，见t02-partial-ai-suite.log，包含7个新intake用例及既有AI回归。
- `go test ./internal/bridge/store ./internal/bridge/manager -run '^TestAIFailure' -count=1`，见t02-partial-store-manager.log。
- `go test -race ./internal/bridge/ai -run TestFailureIntake -count=1`，见t02-partial-intake-race.log；LC_DYSYMTAB链接器警告，无race报告。

未通过/未执行：T02真实发现→intake自动接线、10000健康＋100失败的完整IPC轮询时限、profile历史源发现、总体/分项健康UI、旧协议waiting_upgrade、T02整包回归；T03–T12均未完成。滚动owner预算及旧schema兼容迁移由T04/T06继续闭合，当前不得安装候选替换正式版。
