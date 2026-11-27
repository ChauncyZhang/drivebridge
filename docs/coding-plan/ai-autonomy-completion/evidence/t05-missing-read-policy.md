# T04/T05 未送达读取与已保存意图

本证据覆盖本轮组件，不代表T04/T05或完整R01–R12、V01–V22、S01–S44已经验收。正式0.2.43、账号盘和SK设置未改动，没有真实模型或云端调用。

## 未送达请求继续原任务

实际Pipeline→Engine RED中，document/binary/策略更新三个纯读取请求从未送达worker，却一直等待不存在的回执。现在仅在当前worker明确返回ErrAIReceiptAbsent且当前授权仍允许自动处理时，程序查询原job的当前进度。请求/目标/generation/identity/kind/策略/计划均须匹配；未知回执、未决写入观察和非读取请求不走这条路径。

替换未送达请求前，管理器将完整原请求保存为内容寻址artifact，并把hash加入Previous[not_admitted].EvidenceRefs。即使worker没有原意图行，仍能恢复完整旧请求。当前程序可直接选择原job下一阶段，保留原owner/episode/cycle和已消耗预算。三个实际正例完成原F3一次；旧请求始终没有被追溯认领为已接受或已完成，无额外模型调用，原周期调用预算仍耗尽。

## 策略变化先核验已保存请求

10个RED表明，apply/recovery停留executing阶段时，策略变化、关闭、审核、撤范围或取消可能清掉请求、发送动作或丢失未来NextAt。现在先将保存的意图返回原核验阶段，保留完整请求、capture、owner/cycle和期限，再决定后续操作。该迁移不调用worker、不重新准入。已有人工审核、学习和终态语义保留。

这证明了安全保留，不等于旧mutable任务的所有策略交接已经闭环；实际apply缺失回执、已接受mutable任务的当前策略再准入仍须单独验证。

## 冷却与成功判定

两个实际RED中，原job正在冷却时进度查询仍读取源；新捕获到rate-limit时，进度又没有返回期限。AIRecoveryProgress现在先返回原NotBefore，再在读取后返回服务端RetryAfter；所有新调用方及普通成功动作后的进度核验都尊重RetryAt。管理器把期限保存在原任务NextAt。已知job冷却产生0次读取，新发现源冷却产生1次读取，之后不提前执行。

另一个真实RED显示，已接受文档读取的input-version拒绝会丢掉新服务端期限，3次查回执产生3次读取。Store现在先验证原请求的生产者绑定并保存期限，再返回版本变化；3次查询及实际Store重新打开合计仅1次读取。纯读取复核也检查内层Progress.RetryAt，不能只依赖外层期限。

5个实际RED中，读取回执已经确认，但原job仍blocked；关闭、审核、撤范围或取消后却把整个原失败标成completed。现在禁用状态保留核验记录并等待原任务继续，取消则保留回执后结束自动处理。重新启用可通过原被动核验阶段接回原job，不丢owner/cycle，不重置预算。读取回执仍不代表原同步F3。

| 新场景 | 数量 |
|---|---:|
| 未送达读取→原job F3及完整旧请求artifact | 3 |
| 保存的apply/recovery执行意图切换策略/关闭/审核/撤范围/取消 | 10 |
| 原job与新发现源冷却 | 2 |
| 文档input变化前保存新冷却，包含Store重启 | 1 |
| executing读取切换策略保留原期限 | 1 |
| 禁用/取消不误报原同步完成及重新启用 | 5 |
| 明确缺失、未知回执、回复绑定与授权反例 | 21 |
| 内层progress期限 | 1 |

## 验证状态及剩余工作

最终源码：`1e290c89d1f9dde76d7451514f08de3acbf3c59f`。本轮44个受控场景、完整ai包、全量Bridge+CLI、相关race及Node47均通过。全量manager205.543s/store107.117s/sync196.673s/CLI6.244s。race35个主测试通过，无失败及数据竞争，只有既有macOS linker warning。完整原始日志、真实退出码和SHA清单位于本目录；components日志属于最终内层期限guard之前的中间组件运行，不冒充最终源码检查。最终全量和race已覆盖该guard，全部进程已结束。

后续必须完成V06/V07汇总，以及observe_pending_operation在原部分任务尚需准入时的readback后崩溃验证。已保存apply回执明确缺失后的自动衔接、已接受mutable job在当前策略下的交接，也要保留同一预算与审计并证明最终继续，不能只以“保留原请求”当作完成。T06须接入本轮artifact元数据引用及意图的保护/备份/floor/legacy迁移；T10仍须覆盖所有被动到活跃的原子QueueSize准入。T11独立160例、完整44场景及T12原native问题/最终安装门槛保留，不做中间安装。
