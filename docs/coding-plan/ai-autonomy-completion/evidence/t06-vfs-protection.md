# T06 VFS 路径预约保护接入

VFS 通过可选的 AdmitHistoryReferences 后端接口，在打开/正文填充、重命名、建目录、外部发布、文件删除、空目录删除、递归删除和删除预检之前进入同一账号保护域。Overlay 的接口直接委托原受保护 Store，保留其身份和固定域。普通后端沿用原行为。重命名及删除子流程显式传递操作所有权 context；不把它存进 VFS、File 或 Cache 的服务 context，也不让打开的用户句柄长期占用保护锁。

本组件新增4个主测试、12个场景：9条路径在排他侧先持锁时，实际 VFS reservations/handles 集合不被占用，释放后正常完成；已打开读句柄不阻止取得账号排他锁；真实 Overlay 委托与 Store 保护域一致；受保护 Store、Overlay、实际 VFS cache 组合中，等待重命名不占用同一路径，已有排他所有权的协调侧仍能执行本地发布，随后重命名完成且原正文不变。它们是组件验收，不冒充全局 S01–S44、160例独立语料或真实模型/云端结果。

实际 RED 覆盖9条路径及后端能力缺失。初始 materialize 夹具调用 Stat 提前完成了正文填充，改成纯元数据 ReadDirAll 后，真实观察到旧路径持有1个 handle；最初 unlink 经 VFS.Remove 提前走已修复的 Stat/Materialize，改用原生适配器实际使用的现有 node.Remove，检出旧删除预约。额外突变只移除 managedRename 的外层准入，真实组合测试准确失败为 external update busy；原源码逐字节恢复后最终组合转绿。中间夹具记录和错误命令完整保留：独立筛选测试未使用 fstest 的全局临时远端，TestMain 清理会打印不存在目录；最终筛选 VFS 使用它自己的 -individual 参数。该参数一度误传给 overlay 包并被明确拒绝，拆开两个包的定向命令后通过，不把这次失败归因于产品代码。

源码 dd5ba292b。最终定向组件/组合、扩展全量 Bridge+CLI+全部vfs子包、完整 vfs/vfscache/overlay/integration race、Node47、Windows/Linux编译均终态退出0。Race共361个主测试通过，无 data race，只有既有 macOS linker warning 和原故障注入预期日志。Race四包分别103.039/53.466/107.024/181.630秒；全量 sync338.130s、vfs103.413s、vfscache56.912s、CLI7.711s。9个改动源/测试文件在最终门槛期间摘要未变。全量明确提供精确旧Store/history二进制；跨平台只声明编译通过。

仍未完成 T06：缓存独立检查点/归档/重试/引用释放的上层锁、全局根成员与新鲜只读快照、完整AI引用、Native/离线所有权以及AI3旧预算/取消/回执/逻辑owner迁移均继续保留。Dir.Create只创建临时节点；Linux WaitManagedRenameReady仅本地预约探测并立即释放，内部没有后端引用提交或等待Store保护锁，本次未把它们当成已完成的引用生产者。现有无context参数的缓存入口仍需后续接入，不能仅凭VFS guard宣称后台独立生产者完整。T04及R01–R12/V01–V22/S01–S44/T07–T12未缩小。正式应用、账号盘、配置、SK、钥匙串、main均未改动，无真实模型/飞书调用或安装发布。
