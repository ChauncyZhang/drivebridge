# T06 Engine 引用保护接入（组件）

本组件将账号级保护准入移到同步 Engine 的 entry lock、后台非阻塞 entry 通道、cycleGate、namespaceGate 和 AIAdmission 策略回调之前。entryLock 返回带进程内所有权的 context，所有调用点继续传入它；AI策略和实际变更回调也显式接收该 context。受保护 Store 的子事务复用同一所有权，避免在持局部锁时重新等待账号锁。RecoverCreation 在提前释放 entry 锁后仍由外层保护准入覆盖后续调度，服务 Run 和模型等待不持有长期保护锁。

7个新主测试、11个组件场景：五种同步入口在排他侧持有保护锁时，entry/cycle/namespace 局部锁仍可取、Store只读快照正常、Revision不变、取消按期返回且没有云写；已进入同步回调时排他侧确实等待，操作结束后恢复；AI策略锁不能先进入；Capture结束后不阻塞模型等待期间的发布/entry；等待繁忙entry取消释放保护所有权；继承排他所有权可穿过策略回调完成原Store规则隔离事务；由旧路径生成的已校验AI请求在升级后仍能Apply、Sync，并由原始Receipt和FinalSnapshot独立证明结果，只发生一次fixture写入。

最初RED实际检出同步/后台/cycle占entry、namespace占目录gate、refresh越过屏障、已进入文件操作没有保护所有权、AI策略先于全局准入。初次RED的namespace清理在持排他时等待WithoutCancel诊断写，修改测试清理为先释放外侧锁再drain；保留原日志为中间记录。新增测试重构一度残留未使用old变量，保存编译错误日志，不计为生产RED。最终测试没有放宽锁序/超时/无云写断言。

这仍是T06组件，尚未切换正式Native Store打开方式；VFS/overlay/cache局部锁、全局根成员/新快照RPC、完整AI引用和AI3逻辑归属迁移仍待完成，T04未关闭。测试使用受控临时Store、fixture cloud，没有调用真实模型/飞书、安装应用、读取SK或钥匙串；不能充当T11/T12真实验收。

Source 598144745dbf153db0fac0a45ddac11481c88519. Final gates: full Bridge/CLI exit0 (manager241.358s, sync270.856s); full sync race exit0 (315.307s,235 main tests, no data races; existing macOS linker warning); Node47 exit0; Windows/Linux compile-only exit0. Both old Store/history binaries explicitly supplied in full/race commands. All102 sync source/test files unchanged through these final gates. T06/T04 and the full goal remain open.
