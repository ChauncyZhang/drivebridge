# main 推送后的真实双平台 CI

用户明确授权推送 main 并运行双平台 CI。本轮代码最终提交为 `729a7f5dfaff1653566b9e481922b6d45dd677bd`，本地 main、开发分支和远端 main 已包含全部当前开发成果。

按用户随后要求停止持续监看，在北京时间 2026-11-29 12:38 后重新查看：[第三轮运行 46222234935](https://github.com/LeoCeasar/drivebridge/actions/runs/46222234935)。结果尚未达到双平台通过标准：

| 实际系统 | Go 主用例 | 必测 14 项 | 设置/状态 UI |
|---|---|---|---|
| macOS | 1,999 通过、54 跳过 | 14 通过 | 47 通过 |
| Windows | 1,994 通过、68 跳过、4 失败 | 13 通过、1 失败 | Go 失败后未执行 |

两端执行完全相同的共享 Go 命令和 UI 工作流，Windows 结果来自真实 runner。共享实现、交叉编译或 macOS 通过，均不计作 Windows 运行通过。

Windows 当前未关闭项：

- `TestAIObservationWakeUsesAuthenticatedReadOnlyChangedEvidence`：四个子场景在原 2 秒 readiness 界限未就绪，属于必测项。
- `TestDesktopStopSerializesWithAutomaticStart`：原 context 到期。
- `TestHistoryRootsConcurrentRegistrationPreservesEveryRevision`：原并发注册 context 到期。
- `TestWorkerStartupDoesNotTakeLiveWorkerOwnership`：原 context 到期。

这些是实际失败，尚未证明其根因是产品关键路径还是测试准备/runner 负载。不能改称已验证一致，也没有增大原超时凑通过；需要继续测量 Windows 启动、所有权及持久化关键路径。

前两轮失败及修复均保留：

1. [46217372390](https://github.com/LeoCeasar/drivebridge/actions/runs/46217372390)，源码 `8deef26e`：Windows 暴露了原文件身份检查的真实缺陷及 POSIX 夹具假设。最终以同一只读句柄的 Stat 固定初始身份和元数据，保留实际 bbolt handle、最终路径及别名校验。CLI 测试改为原生子进程，锁与已关闭句柄测试使用两端等价的不变量。
2. [46220666556](https://github.com/LeoCeasar/drivebridge/actions/runs/46220666556)，源码 `059d938e`：首轮失败项及 14 必测项通过，仍有两个一秒用例把首次初始化/迁移混入被测阶段。准备工作移到计时前，原一秒、40ms、fixture 两秒界限不变；补充真正到达锁竞争分支的握手。
3. 第三轮两个一秒用例已通过；其余上述四个门槛仍失败。10,100 个目录的发现用例在第二轮从 1,283.71 秒降到 6.95 秒，目录数量、100 个失败与 20/80 队列断言保留。

同一原复核者对上述修复做定向跟进，没有新增整分支复核席位。真实行为移除实验曾删除 worker 的有界锁等待分支，测试实际失败；原文件逐字节/SHA 恢复后，相关三项 race 五轮 15 次通过。更早的编译设置失误、中间方案和所有失败日志均保留，不计为最终成功。

完整命令、各系统跳过项、失败项、原始与压缩 SHA：见 [证据清单](ci-cross-platform-summary.json)。审核结果为 **需修复**：[HTML](ci-cross-platform-audit.html) / [JSON](ci-cross-platform-audit.json)。

完整 R01–R12/V01–V22/S01–S44/T01–T12 目标未完成：T04/T06 部分完成，T07–T12 待完成。本轮另一次本机只读诊断发现，旧版新建目录的空 Before 目标会漏接 AI；main 的对应 metadata capture 仍需补齐 ResultID 绑定和原生验证。真实用户数据只留本机私有诊断目录，未随 CI 证据发布。WinFsp/FUSE、桌面 GUI、真实模型/云端和最终安装验收也未由共享 CI 代替。
