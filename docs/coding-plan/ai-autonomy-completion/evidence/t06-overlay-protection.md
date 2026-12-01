# T06 Overlay 引用保护接入

保存和修改时间在 Object.mu 之前准入；重命名、目录刷新、账号目录投影在 listMu 之前准入；目录批处理在 warmMu 之前准入；文件正文和图片缓存填充在登记共享 flight 之前准入。各子调用使用带所有权的 context，目录刷新取消后的原始诊断写仍在外层保护存续期内完成。普通已接受内容读取维持原路径，后台服务等待不持有本组件新增锁。

两个主测试、11个组件场景：8条生产路径分别在账号排他侧先持锁时等待，局部锁仍可取，不登记下载/刷新/媒体 flight，原只读引用快照可用且 Revision 不变，取消按期结束；另3条真实保存、完整重命名、目录刷新在排他释放后继续接受正确内容、路径和目录项，Revision 随提交前进。这些是组件场景，不计为全局 S01–S44 或真实模型/云端验收。

三组实际 RED 共8条：最初 Update/SetModTime 持对象锁、rename/refresh 持目录锁；追加 catalog 持目录锁、materialize 提前登记、batch 持 warmMu；最后媒体填充提前登记。各失败在增加对应准入前实际观察，原始日志保留。恢复场景是既有能力保全验证，没有把它们虚称为新增生产行为的 RED。

源码 e91ae5aab。全量 Bridge/CLI、完整 overlay/integration race、Node47、Windows/Linux 测试二进制编译终态退出0。Race 两包159个主测试通过，无 data race；既有 macOS linker warning、故障注入预期日志保留。全量 overlay71.418s、sync246.443s、CLI5.534s；race overlay77.673s、integration117.212s。38个overlay源/测试文件在最终门槛期间摘要未变；完整回归明确提供精确旧Store/history二进制。交叉平台只声明编译通过。

本组件未完成 T06。VFS/cache/path 上层预约、全局根登记/新鲜快照RPC、全部AI引用、AI3与旧逻辑归属/预算迁移仍待完成；T04及全部后续验收继续保留。现有目录批处理最多128条、每条30秒读取期间保留原 warmMu；T07需限制或拆分扫描保护周期，验证维护不会长期饥饿，不能据此组件测试宣称最终发布时延合格。lockNamespace 已无生产调用，本次未靠修改它虚构覆盖。无正式配置、账号盘、SK、钥匙串、真实模型/云端、安装或main改动。
