# T06：AI 原始证据交接与预算溯源

源码 `6d83778c2caedae9426146306c4abded8e61b53c`。原7天 Prune 会删除只剩 Previous、历史恢复、独立完成/规则/后续证明、未知 Apply、捕获或模型回复的任务；接受任务的完整输入也被直接裁掉。现在先把完整原始 JSON 写入不可变 artifact，实际同步/回读/hash 校验，再在原 bbolt 事务中核对原行字节和最新 intake/预算引用，才发布归档指针和精简重载字段。未知 Apply 保留当前原请求，状态、周期、取消、回执不会被改成 queued 或成功。无持久证据/引用的普通终态诊断仍按原7天过期，原成功任务精简及被动核验不占活动队列的断言保留。

新增 `Evidence` 读取当前记录和历史归档链，核验真实字节、schema、task/target/revision 绑定及当前状态重验；错误父链不会被新 archive 掩盖。归档和精简后的元数据都保留未知字段与精确大整数，不把所有 hash 当正文引用。实际模型/Store 动作证明仍属于原执行器，这个读取接口只证明存储交接。原 `Capture.RemoteSnapshot` 的 json:"-" 曾导致持久任务丢掉原快照 ID，现保存为 remote_snapshot；此前已经丢失的旧 ID 不会被推测重建。

还修复了预算溯源：终态任务即使没有正文/动作，只要原 attempts、cycle budget 或 entry-cycle 仍引用其周期，也保留原周期→目标记录；准备归档后新增预算引用，同样在最终事务阻止删除。测试分别以“另一周期/同一天”确认 daily_calls、“原周期/次日”确认 cycle_calls，另核验3候选、24h3周期和未完成调用原期限。这里只证明原库重启及清理不丢原计数/归属，不是跨配置/新ID/新账号路径的预算统一。

新增11主验收测试、1子进程 helper、23局部子场景。实际 RED 包括9种终态证据丢失、没有归档交接、真实文件系统失败、捕获 ID 未序列化、先抢写事务导致不能先归档、未来 revision 父链、原 task key 不符、3种预算归属丢失和新增预算引用竞态。实际子进程在 artifact 完成后/行提交前退出73，以及行提交后退出74，不执行 Close/defer；重开后原输入、候选、快照均可核验，重试复用同一原 artifact，计数和期限不重置。移除原行 CAS、归档空原记录两项真实突变均行为失败后恢复原源码。schema/身份/父链/字节损坏、未知字段及并发反例均有验证。这些是持久化组件证明，不是44场景、160独立样本或真实模型/云端 F3。

第一轮完整 Go 退出1，仅原 `TestProtectedWorkerReadyBindsSourceAndReleasesStartupAdmission` 报1秒取排他超时；同轮完整 ai/manager/sync race636主测试退出0。未把重跑通过当修复：原测试单独10次通过；受控原 Git wrapper 可稳定重现相同失败，原 goroutine 栈明确是后台 runHistory→historyUsage→history.Open→resolveGit 正当持有共享保护，故原断言把冷 Git I/O 和启动 owner 泄漏混为一谈。最终只在该作用域测试夹具指定不可用 Git，保留原1秒、根/source握手、排他只读快照和启动后保存断言；10次通过，删除真正 startupAdmission 释放后仍稳定行为失败。worker.go 已字节还原，没有放宽产品超时/断言或屏障。后台长 shared Git 阶段仍留在T07优化范围。首次诊断 import 被局部 runtime 变量遮蔽是夹具编译错误，保留并明确不计为产品 RED。

最终冻结7个源/测试文件，全量 Bridge+CLI+所有vfs终态0：1822主测试通过/19主测试跳过；AI31.453s/manager393.885s/store189.162s/history134.136s/sync365.152s。完整 ai/manager/sync race终态0：637主测试通过/8主测试跳过，无data race；AI39.130s/manager437.978s/sync414.487s。Windows/Linux AI编译0，仅声明编译；源码摘要全程一致。原f829 Store/history二进制在两轮 broad 显式供给，原旧进程/floor/损坏 Git 反例实际通过。真实模型、飞书、native用例仍跳过；helper自身跳过不代替其父验收真正启动的子进程。最终全量中的 legacy timing-only foreground 负例实际通过；最终race该负例因未发生时序争用跳过，完整summary保留。JS没改，本轮没有新Node运行。原失败/早期race不冒充最终证据；所有原日志无损gzip，manifest保留原字节与压缩字节SHA。

顺带准备了下一阶段精确旧AI producer：f829 tracked生产源码diff0，仅新增未跟踪测试helper；旧二进制实际产生4个旧任务（预算停止/queued/canceled/未知Apply），原调用/计划/rolling预留及artifact，并由原程序重开逐项验证。旧 AITarget 确实没有 Type/ProfileID，不能凭新版字段伪造旧生产数据。helper/二进制SHA与原自检日志保留；该证据只是升级输入准备，尚未做schema3升级、旧3拒绝或跨配置预算迁移，不能计通过。最初辅助脚本路径错误/未带helper的编译未作为有效证据。

T06/T04仍未完成：repository仍schema2/unscoped，仍须原所有权内完整pre3备份及版本守卫、全Current/归档/Previous/规则/资源/补偿引用交接、稳定账号/资源归属与全原预算迁移、原根全集bootstrap/退休、新鲜排他协调、余下缓存入口和组合重启。原普通7天诊断过期、8MiB artifact边界、预算及30天/10版本/5GiB历史政策未改；新增archive的显式退休/占用统计仍需后续证明。R01–R12/V01–V22/S01–S44/T07–T12完整范围不变。详见 next-preflight，不运行task-done6，不标Goal完成。

正式0.2.43、main f829、账号盘、配置、SK、钥匙串均未更改。没有真实模型、飞书、登录、安装或推送操作。
