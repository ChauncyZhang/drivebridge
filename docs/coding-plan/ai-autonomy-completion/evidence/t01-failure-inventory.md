# T01 持久故障清单验证

产品提交：`4617b70f2a04add44440eaf0de6d6668d48b1661`。正式安装0.2.43未变；仅隔离工作树内代码和测试，无云端/模型调用。

- 10000个正常目录＋100个失败目录：页长17，返回100项、6页；各自错误码及冷却准确，不输出私有路径/token。
- 冻结high-water期间新增、改变和恢复：本轮不跳到未来，下轮覆盖新事实，重复事实不产生新准入。
- 重开时分批核对源事实：找回未维护的源失败，过滤删除项，不重置未变episode/sequence。
- 文件格式失败→冲突只保留当前目标，保留同一generation周期；older未知前置任务仍可见。
- namespace区分本地finished和云端ActionPending，排除真正完成及aborted记录。
- entry改名/metadata墓碑变化重新发布关联故障；纯扫描不唤醒内容/history工作。
- 损坏序号返回错误，不panic或报告健康空清单。

验证命令及结果：

1. `go test ./internal/bridge/store -run TestAIFailure -count=1 -v`：7项PASS，exit0；见t01-target.log。
2. `go test -race ./internal/bridge/store -run TestAIFailure -count=1`：PASS，exit0；见t01-race.log。macOS链接器报告LC_DYSYMTAB工具链警告，无race报告。
3. `go test ./internal/bridge/... ./cmd/feishu -count=1`：PASS，exit0；见t01-full-go.log。

边界：本项仅完成worker store事实接口；尚未接入manager轮询/AI持久intake、UI分项健康或正式7项诊断，不代表V01/V04/V22整体通过。T02仍须证明IPC和满队列/崩溃交接；T06仍须完成兼容协议下限。
