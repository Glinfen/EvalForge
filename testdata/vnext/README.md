# TASK-02 接入契约样例

本目录用于固定接入事实，不是生产目录登记或真实模型验收。版本和源码指纹见 `versions.json`，每个原生/合成样例的来源、原始 hash、脱敏方式和 fixture hash 见 `provenance.json`；逐指标来源、schema、时间域、usage 范围及缺失策略见 `capabilities.json`。

## 固定来源与能力边界

- Harbor 固定 0.25.0，直接调用其 Codex ATIF converter 和 `RegradeTrial`；Codex adapter 文件另有 SHA-256，升级后测试会拒绝旧指纹。
- Codex 实测版本为 0.157.1，Windows x86-64 二进制 hash 已记录。`scripts/capture_codex_contract.py` 只连接本进程创建的 127.0.0.1 固定响应服务，独立空配置、无凭据；获得实际成功、HTTP 400 失败、进程强杀日志。观察到 Responses 请求 model/effort 正确传递，success=0、failure=1，强杀也可返回 1，因此不能仅凭退出码判取消。Linux 安装和真实 Harbor agent 执行尚未验证。
- PatchLoop 使用现有 `build/runner-source.lock.json` 固定源码；逐文件比对本机源码一致，没有修改其 runtime 或旧 lock。成功和审批样例来自本项目已有 `build/real-swe-20261106` 原生 CLI 快照。成功样例经历人工审批，只用于日志契约，不能计作 v2 自主运行成果。失败、取消、缺用量和截断是明确标识的合成故障样例。
- 官方 [非交互文档](https://learn.chatgpt.com/docs/non-interactive-mode) 说明 `exec --json` 的事件出口；[配置参考](https://learn.chatgpt.com/docs/config-file/config-reference) 用于核对 provider 和 approval 配置。实际采用参数以固定版本 `--help`、Harbor 源码和本次请求记录为准。Harbor Codex adapter 使用 `--dangerously-bypass-approvals-and-sandbox`，仅适用于已审查的外层隔离容器；本机捕获使用 read-only/never，不能据此声称验证了该执行策略。

## 已暴露的契约差异

PatchLoop 审批恢复的 `activity` 含 19 条 `model.completed`，其中 6 条是同一 request_id 的相同重放。去重后 13 次模型请求、14 次工具调用、12 次工具执行成功；输入 147697、输出 1005 token，与原生报告完全一致。相同身份而内容不同会拒绝转换。工具结果缺失与工具执行失败分别保留，不能用调用数量代替执行成功数量。

Codex 0.157.1 新增 `token_usage_record.response_id`，Harbor 0.25.0 仍使用 converter-local `api_call_N` 分组。薄层保留原生 response ID，并将每响应增量与累计、ATIF 总数对账，不重复相加。固定成功样例为输入 120、输出 7、其中缓存输入 20；这是 stub 返回的数字，不代表真实模型消耗。Harbor 可能把显式零计数转成 null，因此最终聚合从经过核对的原生计数保留零。

原生证据缺用量时为 unknown/null；费用没有有效证据时不填 0，也不在线查询价格。PatchLoop 费用标记为历史 estimate，Codex stub 无费用证据。未捕获工具 schema 时参数合法性为 not_supported。TTFT 保持 not_supported，stub 的 turn 级时间不能证明真实请求的首 token 延迟。原始 CLI JSON/rollout 与 ATIF 都保留，转换成功不代表采集完整。

## 复评样例

`regrade/original` 的 verifier 有意期待错误文本，初次执行应得到有效 reward=0；`regrade/corrected` 只修正 verifier，预期对相同产物得到 reward=1。原始输入、镜像、工作区声明、文件路径和 SHA-256 绑定到 `acp-replay-fixture/1`；固定 baseline 是预构建镜像中尚不存在的 answer.txt，manifest 同时保存新增文件 patch 与工作区内容指纹。

复评使用独立 grade owner，通过 Harbor `SourceTrialConfig(action="regrade")` 恢复已保存产物；agent 为上游 `NopAgent`，不启动 agent 环境。原始 trial、旧 verifier 输出和文件 manifest 不变；缺产物、内容变化、越界路径、基线、环境或 patch 不符直接报 evidence_insufficient，不启动 verifier。2026-11-06 服务端已验证 reward 0 → 1、零 agent 执行、源产物不变及缺产物拒绝，B3 的无模型契约 PASS。2 个 Docker 用例（正常 trial 回归与复评）83.94 秒通过，测试资源已清理。证据位于 `build/vnext/task02-server/evidence-task02/`，原始 replay manifest 与每轮 inspect 保留。

## 定向验证

```sh
uv run --project executor --frozen --offline pytest executor/tests/test_agent_contracts.py executor/tests/test_regrade_contract.py -m 'not docker' -q
# 已授权的独立 Linux 服务器目录：设置与 TASK-01 相同的 ACP_* 开关、固定镜像和证据根目录
uv run --project executor --frozen --offline pytest executor/tests/test_regrade_contract.py::test_native_harbor_regrade_without_agent -v
```

旧 runner 的 `test_patchloop_adapter.py` 复用相同样例检查 CLI envelope 和退出码，不让 executor 依赖整套 PatchLoop runtime。本目录的采集与脱敏脚本须显式指定已选本地证据；不扫描用户历史、不读取 `.env`。真实子集和两 agent 的无人值守联测仍在 TASK-07/14。

本地：15 个 agent 契约、7 个复评输入校验通过；28 个受影响生命周期用例回归通过。旧 runner 定向回归共 32 个唯一用例通过，1 个既有 Linux 进程组用例在 Windows 跳过。B2 的无人值守模型行为、B4 的真实采集覆盖仍标记 not_verified_TASK14；本任务不启用真实生产模板。
