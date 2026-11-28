# T06：原任务目标的只读归属核验

源码 `f1d53ec9b3cadcab9f8d1873f620634814f447d5`。新增原 protected Store 的目标归属事实读取、认证 worker `/ai/target-owner` 及 manager 固定历史 owner 的读取链路。在同一原始 View 校验 scope/source/instance/fence/revision、真实 entry/job/conflict 或 namespace 原 journal 关系，返回保持不变的 OriginalTarget 和仅补齐缺失 type/profile 的 Target。没有改写任何旧 Task、等待、预算、取消、回执或未知请求，也不把归属事实当作执行授权或云端完成。

归属取自原 Store 的已验证账号，不取自可变当前配置或 binary 的资源摘要。对于实际已有 provider object，返回基于账号+真实对象种类/token 的稳定不透明 ResourceHash：更换本地 source/profile/entry ID 后同一对象仍相同，不同账号/对象不同；不向本地事实输出暴露 provider token。未创建对象和无 EntryID 的 mkdir namespace 不伪造远方对象、文件类型或 EntryID。ResourceHash只是后续原预算别名的输入，尚不是预算迁移或新额度。

manager 使用记录中的原 Root/ConfigFile/Scope/ExpectedSource，调用者当前配置不能重定向它。认证响应仍须逐字段符合原请求，原目标、账号、source、instance、revision、fence 或联合类型不符则拒绝；尤其 namespace 没有 EntryID 时不能凭回复捏造 file kind/resource。原接口不可达时，只有取得原 runtime 锁和原 worker.lock 独占后才能只读打开既存6库；不打开运行中的 DB、不调用 Open/Bind/migrate、不创建遗失状态。离线公共读取复用从原 ReadHistoryProtectionSnapshot 提取的严格所有权/ReadOnly路径，原 history 离线反例保留。字节、mode、mtime及原 instance/revision不变。

新增12个主测试、59个局部子场景。实际行为 RED 包括原 worker 不支持路由、4种坏协议 seal、rename 缺原操作种类、无 EntryID mkdir 被当作文件拒绝、以及认证响应给无 EntryID namespace 捏造文件事实。缺 API 的编译 RED 单独保留、不计行为证明。还验证16种外来/缺失原事实、14种坏认证响应、两个原离线锁、当前配置不同、无对象 token、局部 ID 改变、账号排他下读取不重入准入等。原 f829 Store 实际 producer2/3/4/5 生命周期测试另加入对真实旧 entry/job 的归属断言，不把新版字段填入旧 Task，也不以此宣称已迁移旧任务。原二进制SHA bd1c26d0e981f8d48b11babf4a32d9ab301615f3a92876377ebaee967c39bc23、旧生产源码 tracked diff0均核对。

最终冻结8文件，25项选定主测试/96局部子测试通过，无跳过。全量 Bridge+CLI+allvfs 终态0：1853主测试通过、21主测试跳过；AI36.703s、manager376.712s、Store207.730s、history136.199s、sync350.629s。完整 Store/manager race终态0：554主测试通过、1主测试跳过，无data race；Store229.006s、manager413.780s。12个新增主测试及59个局部子场景在专项、全量和race中都真实通过，不是44场景或160样本分母。Windows/Linux Store+manager四项编译0，8份源码和设计SHA一致。三份精确旧 binary 环境在 full/race显式传入。完整全量中原 timing-only foreground 负例因未发生争用跳过；真实模型/云端/native用例仍跳过；不把这些算作通过。JS未改，无新Node运行。所有原失败、最终命令/包结果/skip/原字节与压缩字节SHA均保留。

此组件仍是事实读取交接。持久 Task Binding、原始 target/archive 别名、所有请求匹配处的有效目标、原 intake/episode关联及预算继承尚待接入；不能只添加 Binding 后放开 DueTasks，因为 Pipeline 仍有以原 t.Target 比较请求 Type/ProfileID 的入口。历史账号/根全集、原 budget/counter/attempt 迁移、完整外部引用快照、manager 元数据恢复、最终排他协调和正式 RunAIRunner 仍须完成。T04/T06开放，T07–T12及全部R/V/S范围不变，详见 next-preflight；没有运行task-done6或标记目标完成。

正式0.2.43、main f829、用户配置、账号盘、SK和钥匙串未改动，没有模型/云端/登录/安装/推送。为释放测试磁盘，仅移除前轮已终态、可重新编译的6个Windows/Linux测试输出共102868548字节；原旧源码证明二进制、全部备份及本轮输出保留，不以删除用户数据腾空间。T07真实6GiB门槛仍未验证。
