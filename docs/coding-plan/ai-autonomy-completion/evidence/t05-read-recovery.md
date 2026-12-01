# T05 partial — 只读观察原子回执与未派发证明

源码 `99ca35d5f53b592d3c3d596686b37ee401e6efba`。本组件继续 T05，不关闭 T04/T05、T06 兼容及安装门禁，也不表示完整 Goal 已完成。无真实模型、云端、SK读取或正式安装变更。

## 真实中断与原子交接

实际子进程通过原 Engine 退出，跳过 Store.Close：文档/Markdown 在 fresh capture 完成、准入事务返回后退出；二进制在读取落盘后的 Reader.Close，或在 intent 落盘但尚未读取时退出。RED 中13个场景仍返回 unknown，无法自动衔接。

现在将原请求、实际观察快照及其完成回执一起提交。文档/Markdown 的完整快照先由 Store 验证全部 blob，再以同 Store 的 opaque observation 交给准入事务；hash工作在 entry/config 锁外进行，事务仍重查原 scope、对象、generation、本地输入及不可变快照。二进制在原数据生产路径验证 SHA256、完整长度和资源绑定后，将实际 snapshot 与原回执原子保存。

读取结果关联到原 ActionID/Expected；原 job 的 recovery 引用保护观察快照，不能用一个读取回执冒充原阻塞 job 的 F3。新增 `ReadBinding`/`ObservationSnapshot` 必须纳入 T06 reader-floor、备份、引用保护和旧数据准入；缺旧绑定的记录保持 unknown，不编造过去已经完成的观察。

20个进程中断场景通过。已完成读取可在 AI关闭、取消或新人工保存后查询原历史回执，查询不重读内容。尚未完成的二进制只在同一有效授权、原数据/身份/策略不变且冷却到期时续接同一只读 ActionID；AI关闭、本机或manager取消、输入/身份/策略变化及上游冷却均不发起新读取。测试分别记录 receipt 查询产生的读取和后续正常 progress 捕获，未把后者误算作回执重放。

13个 Store 场景覆盖已观察准入、既有 intent 的观察交接、二进制实际观察、声明长度错误、错误资源、新 generation、损坏快照、变更描述符、缺 input hash、错误账号、取消、缺旧绑定及损坏的原 ActionID。测试暴露并修复了两处：既有 intent 忽略新观察；损坏 ActionID 的行错误生成完成回执。失败事务不提交半个 intent 或完成证明。

## 读取失败的冷却

RED 中首次读取收到10分钟 Retry-After，随后3次查回执却产生第2至第4次读取。现在将实际读取错误的 RetryAt 持久保存（无服务端期限时采用30秒重查间隔），续接前先检查，重启不清零。实际测试在重启前后均没有提前重读；到期后沿用原 ID 仅增加一次读取并取得原回执。没有新增模型调用、candidate、周期或预算。

## 真正未派发与已验证部分写入

实际原执行器的 guard 在派发前拒绝，并保存 NotDispatched 与未变化的 before snapshot，RED 却因存在 operation ID 将其分类为 unknown，自动恢复能力不可用。现在仅当全部原操作均有明确拒绝、原 before snapshot 和完整关联时，程序承认 never-dispatched；同 entry 的早期 unknown 检查继续保留。原 job 恢复后仅写1次并独立确认、发布。

另一实际 RED 是第一步已成功并核验，第二步被 guard 拒绝。它不能被重写为“整个 job 从未派发”；但原观察动作也因没有缺失 result 而返回 unknown，无法继续。现在通过独立 snapshot hash/codec 核验，确认原步骤没有未决派发，再把剩余工作交回原执行器。总写入2次，没有重放第一步，最终证明仍属于原 job。

## 验证及未完成边界

定向组件、`go test ./internal/bridge/... ./cmd/feishu -count=1`、相关 ai/store/sync/manager race、Node47均exit0。全量 manager202.563s/store107.715s/sync174.930s/CLI6.544s；race仅有既有macOS linker warning，无竞态报告。原始RED、最终日志、退出码及SHA清单保存于同目录。

后续仍须验证并完成：策略变化/读取恢复导致 expected 改变后的自动再准入；原 mutable recovery 在 intent 与原 job 准入之间中断的完整闭环；未决只读动作被独立原F3完成超越时的准确关联。当前“策略改变后安全等待”反例没有证明之后会自动继续，不能冒充R05完成。保留原 owner/cycle/budget 和取消优先；不以独立F3已成功的特例代替原 job 仍阻塞时的恢复。T06–T12及完整 V01–V22/S01–S44 验收继续保留。
