# T05 partial — 原任务最终证明与部分写入续接

本组件继续 T05，不关闭 T04/T05，也不代表 T06 迁移、真实模型或原生验收已通过。正式安装保持 0.2.43。

实际 Engine+Store 的 RED 复现两类缺口：原 job 已标 synced 后，恢复进度/补回执只检查状态和 snapshot ID，损坏正文、新人工保存、身份不可用、错误 entry/generation/identity/profile 仍可能被认为完成；runner 缺少原任务 progress 接口时，单个 refresh receipt 直接进入 learning。

现在复用原失败核验的发布/快照契约：绑定原 job、entry、generation、账号及 profile、活对象和原 checkpoint，逐个校验所有非空 blob SHA256，再重查原状态。回执重建前还检查当前账号身份。已有已提交历史回执仍可只读查询；新保存不会继承旧任务的完成状态。缺 progress 能力时保留原请求和周期，进入只读等待，不以刷新动作替代原任务最终核验。

9 个真实执行器场景通过：完整完成、正文损坏、新保存、身份检查失败、错误 entry/generation/identity/profile、尚未发布。完整正例取得绑定原请求的完成回执；所有反例均不把原任务标为完成。正常发布后查询不重复写云端。

部分写入另有实际 RED：第一步写成功但响应与回读丢失，补观察成功后仍无法自动继续。原因包括空 bundle（实际使用启动规则）被误认作规则切换而转入 convert，以及 awaiting_verification 在原步骤已独立确认后仍被一概拒绝。

现在先校验每个已记账原操作的 before/after 快照、资源身份、内容 hash 和原 codec 后验；拒绝缺回读或结果不一致。仅已核验部分交回原 syncDoc 继续剩余步骤，保留原 job、输入、规则 artifact 和全部准入门禁。空 bundle 只按其既有启动规则语义比较，没有改写原 job 的规则绑定，也没有使被隔离的规则恢复有效。

7 个部分写入场景通过：正常续接、损坏且无法重新读取、缓存损坏后被真实源读取恢复、权限撤销、AI 关闭、新人工编辑、取消续接。正常及可修缓存正例均恰好 2 次写入，未重放第一步，原 job 最终取得独立完成证明。其余条件均不准许剩余写入。

缓存损坏反例最初还能继续，经检查确认 PutBlob 的既有耐久重写会在新源读取后恢复同 SHA 文件；测试现明确区分“仍损坏且上游不可读”和“已用源读取恢复并重新验证”。后者验证修复前 hash 失败、修复后全部 blob hash 通过，再允许正常续接，未放松产品校验。

源码 `d71dd753e7793daa8c99e9e1210c022e10ca261f` 的定向组件、全量 `go test ./internal/bridge/... ./cmd/feishu -count=1`、相关 ai/store/sync/manager race 和 Node47 均 exit0。全量 manager194.092s/store95.660s/sync161.528s/CLI7.129s；race 仅既有 macOS linker warning，无竞态报告。最终退出码均已落盘。无真实密钥读取、模型或云端调用、生产设置及安装变更。
