# T02 后台发现、交接和分项健康验证

产品提交：`44f6df868`。本项完成开发任务T02；完整Goal仍为R01–R12/V01–V22/S01–S44，未缩小。

## 已实现并验证

- manager直接使用认证 `/ai/failures` 分页，不读取Recent或完整UI status作为发现源。
- 10000正常目录＋100失败目录，Recent8全queued：两次扫描以内全部100项持久可见，20queued＋80waiting_slot；保留各自错误码，无模型调用。源对象构造约70秒，不计入发现时限；测试独立断言发现≤20秒。完整manager包测试包含此无条件用例。
- worker重建分页在同轮有界持续读取，不每500条等待下一轮10秒；队列满、AI库重开、重复交接不吞任务。
- 真实子进程在Bolt事务中途及提交后直接退出，不执行defer：前者无部分任务/游标，后者100任务及游标/用量保留，重复投递幂等。
- 原生旧端返回config、非法目标及未知协议明确waiting_upgrade；请求超时（目录页和历史状态）持久标为未完成覆盖，不因超时取消上下文而保留旧ready。
- 历史观察经认证worker读取，按profile+身份+repository形成持久producer日志和类型化目标；无伪造EntryID，不进入文件执行器。缺少/过期健康测量等待，不猜测健康。
- 源消失只关闭清单项并等待原任务核验，不伪造F3。待维护执行由T07完成。
- 保留具体冲突原因，同时将task class映射回conflict，原自动合并回归通过；worker捕获不替换typed-owner周期ID。
- `/ai/status`区分服务ready与异常扫描coverage。AI页显示四域问题数、活动及等待名额和等待原因；总体UI不再把目录/历史失败隐藏在文件synced后。文件确认语义不变。

## 命令及实际结果

全部exit0：

1. `go test ./internal/bridge/ai ./internal/bridge/manager ./internal/bridge/ui -count=1`，见t02-packages.log。
2. `go test ./internal/bridge/store ./internal/bridge/sync ./cmd/feishu -count=1`，见t02-store-sync-cli.log。
3. `go test -race ./internal/bridge/ai ./internal/bridge/manager -run 'TestFailure|TestHistoryFailureProducer|TestAIFailurePageAuthenticated|TestAIFailurePollHistory|TestAIFailurePollTimeout|TestAIFailurePollUnsupported|TestAIStatusSeparates' -count=1`，见t02-race.log。macOS链接器有LC_DYSYMTAB警告，无race报告。
4. 对 `internal/bridge/ui/testdata/*.test.cjs` 的28个文件逐一运行node，全部通过，见t02-node.log。

关键回归曾实际失败并修复：具体冲突原因误作任务类别；捕获重写预算周期；非法分页没有明确等待；扫描及历史RPC超时保留旧ready；总体状态错误显示同步正常。对应最终定向结果及完整回归共同构成证据。

## 原生边界及后续门槛

`2026-11-27T10:48:28Z`只读检查安装0.2.43：文件synced/问题0、目录失败7、Recent8全queued、码1061007、history_timeout；旧worker调用新接口返回config。见t02-old-native-protocol.json。未打开运行中mount DB、未读取AI SK、未执行云端写入。

这证明旧协议边界，**不证明7个实际异常已诊断/处置**。V01/V02的受控发现及V03的intake进程边界已验证；V03原mutation各阶段、V04实际7项、V22新原生安装等仍由后续T03/T05/T11/T12完成。兼容协议下限及旧任务预算迁移仍属T04/T06；当前不得发布中间候选替换正式版。
