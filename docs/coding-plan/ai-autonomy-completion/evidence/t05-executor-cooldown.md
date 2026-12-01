# T05 partial — 原恢复执行器冷却准入

源码 `7a8f674e2ce4d16b123422d7dae688d572f7e768`。T05从base `15db7b6fb35fb1d6b597855bccb749cae636c215` 开始，本记录仅覆盖执行器冷却缺口，不能代替整项V06/V07验收。

真实Engine+Store测试先复现：60秒冷却正确；9223372037秒（上游最大time.Duration向上取整）的换算溢出，执行器返回unknown且已调用一次目录刷新。调度层已有保护不足以阻止直接恢复请求提前准入。

执行器现在复用 `ai.RetryAfterDeadline`，在entry锁和AIRecovery intent准入之前判定期限。最后两种冷却均返回cooldown，未来RetryAt有效、刷新调用0次，AIRecoveryIntent尚不存在。

`go test ./internal/bridge/sync -run '^TestAIRecovery' -count=1 -v` exit0：最大/普通冷却、已有已落盘回执重复查询、调度接受不能代替原job回读、未知写入不重放、取消先于准入等定向行为均实际运行。相同筛选的sync race exit0，有既有LC_DYSYMTAB linker warning，无race报告。

本组件之后尚未跑整个sync/ai/manager任务门禁；此前模型配置组件158d8a5的完整Bridge通过是其源码范围的证据，不能冒充本源码T05全项通过。无真实模型、云端或原生安装调用。

后续继续原任务身份、缺/未知回执、部分写入、创建多候选、namespace及父依赖。检查发现aiRecoveryRecord目前没有准入时间，AIRecoveryReceipt只为job重试/观察类补查，refresh_directory/metadata在执行完成但receipt未落盘的边界仍需先写真实反例：既不能用一次旧成功观察当完成，也不能重放未知mutation。必要持久字段的兼容交接须落到T06安装门禁，不能凭推测关闭T04/T05。
