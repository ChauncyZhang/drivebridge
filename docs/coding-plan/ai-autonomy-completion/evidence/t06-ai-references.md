# T06：Store 内 AI 历史与恢复引用

源码提交 `17cbe737d0731631283ac7b31480287894e75d03`。本轮修复 AI 原草稿、无上传 job 的观察快照、已完成 AI 合并的原执行记录，以及操作日志 before_snapshot/after_snapshot 被清理的缺口。统一从原类型字段收集引用，供 GC、历史保护快照、Validate 和缓存淘汰计划使用，覆盖验证、接受回执/原请求、恢复观察、规则及支持证据、隔离规则、trace 和规则重试。保留原日志及其 XML、投影、block map、图片和转换 artifact。保存验证时在原事务内检查原草稿存在，拒绝时不残留验证或 pin。

历史版本按原文/资源、原快照和请求归属保护；共享 codec artifact 只保护 artifact 字节，不让所有使用同一 codec 的旧版本永久保留。过期且未接受的验证仍按原规则清理。AI 证据有悬空快照、AI bucket 不完整或损坏的空 pin 时，清理返回完整性错误而不删除数据；其中缺恢复 bucket 的旧路径曾真实 panic，记录保留。支持原有“规则已完成并保存独立 final snapshot 后，旧版已清掉 job”的表示，仍保留真正 final snapshot；未完成任务缺 job 不会被判成功。该兼容表示由当前原 API 建立创建/确认记录，再显式模拟此前合法的 job 清除，不冒充精确旧 producer 证明。

新增 Store 10 主测试、history 1 主测试，另 8 个局部子场景。实际 RED 包括草稿清理/历史保护遗漏、jobless 观察、悬空证据三入口、AI 完成 job 被 prune、缓存提前删除、原操作前后快照（含非 AI 原任务）、丢失 bucket/空 pin，以及旧规则表示误拒绝。最初 legacy 夹具错误地通过普通观察绑定本地 docx，identity_changed 只是夹具错误；改用原创建日志/绑定/完成入口后，真正 RED 是 GC 丢失原 job 的完整性拒绝。所有中间日志保留，不把夹具失败计为产品缺陷。

组合测试实际执行 protected Store、原 history Ingest/Compact/Clean、Store GC、关闭重开；被引用草稿仍可按原版本读取，无关旧草稿确实过期。文档快照测试校验 XML/投影/blockmap/图片/artifact 的原字节，且同 codec 无关旧版本不被 pin。操作日志测试保留原 before/after 快照供独立核验，未把 metadata receipt 当作云端 F3。这些是组件/夹具验证，不是 S01–S44、独立 160 样本、真实模型或飞书验收。组合压缩传入冻结的保护集，不是尚未完成的 manager 最终 fence 协调。

冻结 9 个源/测试文件后，完整 `go test -count=1 -json ./internal/bridge/... ./cmd/feishu/... ./vfs/...` 终态 0：1810 主测试通过，19 主测试跳过；manager359.363s/store186.028s/history124.830s/sync338.467s。完整 Store/history/sync race 终态 0：530 主测试通过、8 主测试跳过，无 data race；store205.852s/history134.148s/sync378.875s。Windows/Linux Store 编译均 0，只声明编译。新旧进程/reader-floor 的精确 f829 Store/history 二进制在 full/race 显式供给，旧 writer 生命周期和旧 Git 损坏反例实际通过，旧 checkout tracked diff0。所有 gate 句柄终态，源码摘要全程一致。JS 未改，本轮未重复 Node，先前 Node47 仍只是先前证据。

所有跳过详见 summary；真实模型/飞书/native 环境用例依然未运行，不能计为通过。既有 timing-only legacy foreground 负例两轮均因“0 次争用锁请求，未复现”跳过，未删除或改松断言。其余原确定性用例和新清理证明保留。原始日志及大 JSONL 记录采用无损 gzip，manifest 同时记录压缩及原字节 SHA，未丢弃失败输出。设计 SHA 保持原值。

T06、T04 仍未完成：AI repository3、跨配置稳定账号/资源 owner 与原预算迁移、完整 Current/Previous/恢复/补偿/artifact 交接、历史旧根 bootstrap、根退休、最终排他新鲜协调、缓存其余入口和组合重启证明都还要继续。Store 历史兼容/资源 sibling 与 PendingHistoryBytes 及引用退役也须完成盘点；此提交不宣称全部 AI 引用或全局历史清理已验收。T07 大规模可恢复维护、T08 合并/最新三方撤销、T09 格式与规则隔离补偿、T10 调度/UI、T11 独立与真实验收、T12 最终 review/main/安装的完整范围保留，详见同目录 next-preflight。

正式安装0.2.43、main f829、账号盘、配置、SK、钥匙串未更改。无真实模型、飞书、登录、安装或 push，预算及30天/10版本/5GiB政策未变。
