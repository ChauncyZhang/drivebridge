# T06 认证快照和离线只读交接组件

新增POST /history/protection-snapshot，在原认证worker端口上读取同一Store事务中的scope/root/实例/修订/fence/保护引用；请求绑定当前worker的不可变scope、完整scope hash及预期source。只读路径不重新申请共享准入，控制请求生命周期仍由原worker管理。

manager的snapshotHistoryOwner只用明确历史ownership的root/config，避免当前config改路径后重定向。响应核对schema、账号、profile/mount/root/scope/source/实例/事务revision/fence，并保留认证worker实例。失联不是离线证明：只有原runtime锁和Store worker.lock均可立即独占，才能调用新的ReadHistoryProtectionSnapshot。该函数使用原锁固定inode、无O_CREATE、bbolt ReadOnly，只接受floor6和原seal；不调用普通Open/BindScope、迁移、恢复队列、修复索引、创建备份或轮换实例。缺文件、空库、旧协议、坏记录和缺桶均拒绝。读取前后核对全root文件字节、mode和mtime，保留原实例及revision。它不扫描全体body/升级备份body哈希，也不是完整Store验证器。

12个新增主测试、33个子测试，涵盖认证读取在账号排他内成功；9条错误请求；12条认证响应错配；丢失RPC而runtime/store分别被占用；真正离线读取；跨config历史root；已知根数据库消失不重建；4类缺失状态；旧floor不迁移；5类协议/记录损坏；source和重启实例；等待错误中文消息、重试标记、IPC与退出码。原始事件独立证明：早期快照之后接受的新body出现在最终快照，等待共享准入的写入不占局部锁阻塞快照，屏障释放后原写入继续。以上不是S01–S44/160例/实际模型或云端案例完成。

初始缺API编译RED保留；实际RPC未接入时认证快照失败，而合法离线场景已通过；等待分类RED显示exit1/不可重试，修复后exit6/可重试。两次真实生产突变均退出1：绕过runtime独占会错误读取启动中的Store；RPC重新申请共享准入在排他内超时。两处源文件逐字节恢复，最终9文件在广泛验证期间摘要一致。

最终source 7a83eb4d9d60dbe96c92945d14490c99ed73cee6。定向恢复后组件、全量Bridge+CLI、完整platform/store/history/manager/integration五包race、Node47、Windows/Linux store+manager编译终态退出0。race582个主测试通过；manager314.839s/store187.985s/history119.805s/integration135.883s。全量manager278.130s/store170.548s/sync299.034s/CLI8.618s。全量/race均显式供给精确f829旧history/Store二进制，原旧进程/catalogue损坏反例继续通过；没有data race，已有macOS linker warning保留。跨平台仅声明编译。

仍未完成T06：historyProtections/HistoryCompact尚未调用新helper，仍需全局持久根成员/expectedSource/revision/握手与退休、最终排他协调、Native和全部离线路径、完整AI引用、AI3与逻辑owner/旧预算迁移。不能把只读helper成功当成候选可发布。具体下一步原始入口与锁序见t06-snapshot-next-preflight.md。T04及R/V/S/T07–T12原范围不变；正式0.2.43/账号盘/配置/SK/钥匙串/main未变，无真实模型/云端/登录/安装/推送。
