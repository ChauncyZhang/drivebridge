# T11 固定清单的普通文件批量续跑

候选源码 `319ca11746ebabc3a441878f1d9b1c861438ac0c`。批量入口按固定清单选择当前系统可验收的普通文件场次。每次调用只推进一个场次，已有的本机未完成任务优先。重新启动后继续打开原记录和执行编号。存在终态凭证的场次可读取旧结果，后续场次从固定顺序选择。整套报告仍按 352 场计算，缺少证据的场次保留在分母内。

```sh
python3 scripts/ai-autonomy/evaluate_native.py --config /absolute/config.json \
  --manifest internal/bridge/integration/testdata/ai-autonomy/manifest.json \
  --resume /absolute/evaluation-journals --file-batch
```

受控用例验证空目录可选择第一场，被先启动的其他场次会优先获得续跑机会。额度不足时，仅留下同一场次和执行编号。独立核验过的普通文件保持通过记录，后续调用可以选择下一场。批量逻辑、原文件续跑和回读的定向竞态检查连续三次通过，共 21 个测试及子测试事件。飞书 CLI 45 项通过，Windows amd64 带 `cmount` 的测试包交叉编译通过。本机磁盘空间低于仓库升级回归要求，有相关用例仍待复跑。

## 正式账号只读预检

上一版自动单场候选源码 `90e13b2f8` 已从带完整 Git 元数据的干净检出构建 macOS arm64 可执行文件，确认版本戳为该提交、工作树干净。该候选可以读取本机正式账号配置和验收清单，返回 352 个应验证场次。当前运行的正式版 0.2.43 已通过认证进程身份核对，其二进制源码缺少评测构建版本和预算查询接口，两项只读查询均返回配置错误。真实服务评测需要具备相同构建版本和接口的运行进程。

真实飞书、Responses 和 Windows 原生评测仍待完成。

## 无副作用的运行环境预检

候选源码 `b2d8a8c2467abbc0e85383711562c46bdf8b36fc`。评测入口提供 `--preflight`，只读取真实配置、固定清单、当前 AI 进程的构建版本和原预算，并通过原 Worker 检查原生挂载卷。核验过程中替换进程会使预检保持未就绪。预检无需 `--resume`，也不会生成评测日志、申请模型额度、创建或改写飞书测试资源。就绪结果只说明可以开始准备环境。正式计分沿用原评测日志及其独立结果证明。

```sh
python3 scripts/ai-autonomy/evaluate_native.py --config /absolute/config.json \
  --manifest internal/bridge/integration/testdata/ai-autonomy/manifest.json \
  --executable /absolute/candidate/drivebridge --preflight
```

在真实配置中使用 macOS arm64 候选程序运行预检。关联 Git 工作树构建物缺少 Go 的源码戳，从同一提交的独立干净检出构建后核对 `vcs.revision` 及 `vcs.modified=false`。候选返回 `runner_build_unavailable`、`ready=false`、352 个必需场次，包装器准确退出 2。正式安装版本仍是 0.2.43。正式挂载的独立只读查询记录 5 个待处理项，其中 1 项为命名空间结果未确认。真实模型、飞书写入和 Windows 原生评测仍待执行。

受控测试覆盖匹配构建、旧接口、不同提交、预算耗尽、旧预算和不可信挂载卷。两轮 Manager 定向竞态共 20 个事件通过，Feishu CLI 45 项通过，Windows amd64 两包交叉编译通过。上一提交的独立 Integration 运行核验 176 场，通过审计还需五项独立跨包断言。当前提交的完整受控清单审计已启动。

## 开始验收前核对 AI 设置

候选 `9e36ff27a454ff7d0d739db1eb6ad57ef40cae4b` 的只读预检继续核对版本、原额度和原生挂载，还要求自动处理已经启用、唯一账号盘在有效范围内。本地密钥文件缺失时明确返回未就绪。核验后重新检查账号身份及设置变化。受控用例确认关闭或仅诊断、范围不符、密钥引用或本地文件缺失，以及挂载核验期间修改设置均无法获得就绪结果。检查没有生成 journal 或调用 Responses。
