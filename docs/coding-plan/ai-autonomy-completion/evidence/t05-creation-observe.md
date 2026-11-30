# T05 创建候选观察与原回执原子提交

本证据仅覆盖原CreateOp的观察结果持久化。完整R01–R12、V01–V22、S01–S44保持不变；正式0.2.43、账号盘、配置和SK未改变，没有真实模型或云端调用。

RED通过真实ExecuteAIRecovery原准入回调保存意图，调用原observeAIPending后直接os.Exit(77)，跳过FinishAIRecovery与Store.Close。二进制及文档两类中，回读后的10个场景重启都无法取得原恢复回执；另外2个回读前中断反例保持unknown。

修复前，RecordCreationObserved与FinishAIRecovery是两个事务。现在读取前由Store颁发绑定原request、JobBinding和完整CreateOp的不可伪造准备对象，同时校验原input blob实际SHA。只读观察器仍要求完整合法父目录、唯一身份/临时名候选及完整内容核验；二进制流逐字节SHA核验，文档使用原codec确认语义内容。成功证据含父目录清单与实际捕获内容的摘要。最后在一个事务重查原request、scope/资源/路径/generation/input/bundle、CreateOp及取消状态，保存候选观察和原动作完成回执。

12个真实进程中断场景为binary/docx × after_read、before_read、AI关闭、取消、新保存、观察后云端变化。已提交的历史观察回执可以在后续状态变化后读取，既不冒充当前云端状态，也不完成原job。每次回执查询均0新云端读、0新云端写、0改名；未回读的中断不能生成完成回执。两个after_read正例继续进入原resume_dependency，原执行器重新核验后认领、改名、发布并取得独立原F3；全过程仅原1次创建/上传和1次改名，没有重复创建。

另16个Store事务边界覆盖不变正例、候选/父目录/input/bundle/job变化、新generation、取消、缺旧绑定/准入时间、其他Store、零准备对象、错误内容摘要、非法目录摘要、needsAttention及业务暂停。它们只隔离元数据CAS；实际内容核验由Engine/observer测试承担。拒绝时不保存完成回执或ObservationReady；全部情况都不认领/完成原job。已有AI创建多候选、错误内容、权限拒绝、不可见、新保存、取消、关闭及observer内容/清单/取消/超时测试同时回归。

最终源码 `d7a5ebf2bbb09ffe94ea82e988ef636376533b81`。28个新增受控场景、相关31个主测试race、Node47、最终全量Bridge+CLI及大规模发现夹具race均已退出0。全量manager226.516s/store119.677s/sync240.316s/CLI6.245s；大规模发现race198.94s，无数据竞争，只有既有macOS linker warning。原始日志、真实退出码及SHA清单位于同目录。首个全量命令误写不存在的cmd/drivebridge，保留失败日志，不计为通过。第二次正确命令暴露T01发现夹具的时序问题：后台30秒supervisor调用EnsureAIRunner，夹具的worker-only启动器误把_ai_runner也启动成第二个mount worker，其重复所有权探测调用/status。第二次全量仅此断言失败，其他包通过。修复只涉及该测试的启动器角色隔离；在计数窗口内主动调用EnsureAIRunner并要求ErrUnavailable，强制覆盖竞争角色而非依赖timer。测试仍严格要求0 status/model调用、100完整故障和20/80队列。保留失败日志；最终正确全量与该发现用例race重新执行，退出码读回后才接受。

Task4/5保持未完成：缺失apply回执、已接受mutable任务当前策略交接、完整V06/V07汇总，以及T06–T12全部验收仍需继续。观察动作成功不能代替文件同步成功。
