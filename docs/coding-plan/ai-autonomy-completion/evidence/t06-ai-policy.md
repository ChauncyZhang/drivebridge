# T06：隔离规则的外层锁顺序和延迟通知

源码 `92b7ae73e2dba99e176328fd5ceab5accc3dfa07`。修复 manager.quarantineAI 在已经持有设置/策略锁时才等待受保护 AI repository 账号准入的问题。现在先取得原 repository 完整账号准入，再以同一 owned context 完成原规则隔离、读取及 quarantine.json 持久发布；账号准入和策略锁均在后续 worker 通知前释放。实际调用仍使用原 request context，原离线 manifest 的父/衍生规则拒绝语义保留。

两个新增主测试使用真实保护库、实际账号排他和设置锁。受控 Done 通知只观察实际锁等待，不改取消/期限语义，不使用 sleep 或产品测试钩子；旧代码下账号等待者实际占住设置锁，另一个策略请求超时 RED。修复后独立策略请求可继续，取消等待不改原库 revision、规则隔离状态或 manifest。复用真实排他祖先 context 仍可完成同一个父/衍生规则隔离。另以经过原 manager 端点鉴别的延迟本地 HTTP 接口，验证 manifest 在通知前已经拒绝规则，等待通知期间账号排他和策略锁都可取得；仅移除显式 pre-RPC release，会实际超时 RED，源文件已按SHA完全恢复。本地端口边界不是原生 worker/云端 F3 证明。

最终冻结2个文件，manager AI/HistorySnapshot/ProtectedWorker 相关回归终态0：38主测试、73局部子测试通过，无跳过，121.525s。选定 quarantine/HistorySnapshot/ProtectedWorker race终态0：15主测试、24局部子测试通过，无跳过/无race，3.214s。Windows/Linux manager编译0，源码SHA一致。相邻 gates/summary 提供完整命令和范围；本轮没有重新声明完整 Bridge+CLI+vfs 回归。前一轮完整1840/682结果属于6bd129907，最后T06/T12仍须新鲜整分支完整检查。原始失败/突变/通过日志无损gzip及双SHA保留。

本轮只完成 quarantineAI 这一处真实组合的外层顺序，正式 RunAIRunner 仍 legacy2。取消/凭据事件/端点等其余 manager metadata、历史账号和根全集、显式绑定迁移、跨配置原预算继承、完整引用快照及最终排他协调均仍待接入。T09还必须实测隔离 manifest 写入失败、离线/重启和补偿保留较新人工编辑；本轮没有改变原数据库隔离后文件发布的失败语义。T04/T06/T07–T12及整个场景验收仍开放，详见 next-preflight。

正式安装、main、用户配置、账号盘、SK和钥匙串未改动；没有真实模型、云端、登录、安装或推送操作。
