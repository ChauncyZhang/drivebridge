# 开发文档复核记录

对象：development.md，设计摘要绑定不变。模式：作者自查＋一次独立新上下文只读复核（completion_development_review）。没有产品改动或云端写入。

## F01 旧writer兼容入口

成立，已具体化T06。旧history Repository每次locked先refreshEpoch，loadCatalogue拒绝非schema1；迁移必须持原history.lock将active catalogue升2并持续保持。旧已打开实例与重启实例均须测试，已有读租约仍受保护。mount store升6、AI repository升3并保留原预算/回执/取消。源码核验：history/compact.go的loadCatalogue、Pin、LeaseVersion、Clean及repository.go的locked；store.go旧接受1–5，ai/repository.go旧接受1/2。此处通过的是实施契约，不是尚未实现的兼容功能。

## F02 默认预算内的160例评测入口

成立，已具体化T11。旧TestAIModelEvaluation要求daily budget覆盖所有trials且使用临时repository，旧evaluation分类仅六类，不能直接作为本轮门槛。新增八桶manifest和Go确定性入口；原生harness持久journal经原manager队列记账，保留case/run与原owner/episode，不新建临时预算。明确两条验证命令、分母冻结、缺例/缺真实层不通过及跨日恢复。T11仍需实际实施和执行；新增测试名不是已有测试结果。

## 裁决

两项意见均按现有已授权设计具体化，无新增业务取舍。作者逐条核对修订后关闭规划阻塞，开发文档review_status为passed。该状态仅表示可执行计划完成复核；所有任务checkbox未勾选，新增产品能力尚未实现。基线Go回归通过见baseline-test.json，不能推导新增功能通过。
