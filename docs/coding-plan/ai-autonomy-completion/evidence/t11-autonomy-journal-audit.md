# T11 多场次续跑记录汇总

候选源码 `d775f1a43d884e89a898a3368f563d8e4e36b7aa`。汇总入口读取已保存的评测记录，并按固定清单、源码及已绑定的账号重新核对终态。可读取同账号在不同操作系统生成且本机安装标识不同的记录。每一场仍须保留自己的挂载、原任务、调用和回读证据。

场次、执行编号、原任务、周期、上传回执、云端对象和独立回读都必须属于各自记录。重复的运行或证据会使汇总失败。未完成的场次保留在固定清单的分母中，输出列出缺失项目。汇总只读现有记录。

```sh
python3 scripts/ai-autonomy/evaluate_native.py --config /absolute/config.json \
  --manifest internal/bridge/integration/testdata/ai-autonomy/manifest.json \
  --resume /absolute/evaluation-journals --audit
```

将同一候选版的评测记录放到该目录即可汇总。也可通过 `--audit-journal` 增加指定记录或目录。整套验收尚有缺项时，命令仍输出报告并返回退出码 2。

- 受控用例重算一项普通文件记录及同账号的另一安装记录。第二份记录用 Windows 原生场次、独立任务和云端对象，可与原场次合计两次成功。复制原任务后更换执行编号或使用另一账号均被拦截。待完成记录保留，目录输入与逐文件输入的报告一致。
- Manager 定向竞态检查通过 18 个测试及子测试事件，直接运行的评测子进程入口跳过。核心用例重复通过 9 个事件。Windows amd64 带 `cmount` 的测试包已交叉编译。Python 入口验证了参数传递和未完成退出码。当前候选版的 AI 和飞书 CLI 全量分别通过 755 和 45 个事件，macFUSE 真实挂载保存复测通过。
- 上一版 `fd7b98a2e` 的 Manager 全量回归及飞书 CLI 分别通过 792、45 个测试及子测试事件。

真实飞书、Responses、Windows 原生场次和全清单验收仍待完成。
