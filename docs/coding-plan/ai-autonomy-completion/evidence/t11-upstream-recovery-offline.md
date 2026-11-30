# T11 上游恢复离线验证

使用真实 Store、VFS、同步引擎和 AI 恢复执行器，飞书由可控测试服务替代。20 个用例及测试前固定的输入摘要保存在 `internal/bridge/integration/testdata/ai-autonomy`。

- 6 个用例取得与原请求绑定的完成凭证。覆盖协议故障和限流解除后的原任务重试、只读元数据检查、丢失响应后按正文校验确认原上传，以及文件夹改名的精确回读与延迟确认。重新排队期间不会生成成功凭证，原任务与独立服务状态都要验证。
- 14 个用例验证等待或拒绝。包括有效限流、权限不足、回读正文不符、旧草稿或策略、取消、模型提供其他对象或云端路由，以及目录仍用临时名、改名响应成功但无实际效果、同名替代对象和对象位于其他父目录。
- 6 个目录用例从本地 VFS 创建目录并由真实同步引擎派发原始云端步骤。原对象、父目录和期望名称同时通过回读才会结案。每例确认只派发了一次创建、一次原始改名，没有额外改名或删除。四种异常仍保持原日志待核验。

本机 macOS 执行以下命令，两包通过，共 34 个测试及子测试通过。其中包括 20 个新案例及已有目录专项的 12 个子案例。

```sh
go test -race ./internal/bridge/integration ./internal/bridge/sync -run '^TestAutonomyUpstreamRecoveryCases$|^TestAIMkdirUnknownRenameObservationConfirmsOnlyExactOriginalResult$' -count=1 -json
```

合并、格式及上游恢复三组共 75 个受控用例通过。T11 仍须补齐其他用例、使用正式管理进程验证真实模型和飞书服务，以及在 Windows 原生运行。
