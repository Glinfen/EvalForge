# EvalForge

EvalForge 是一个自托管的 Coding Agent 评测平台。用同一组编程题比较 Codex、PatchLoop 等 Agent 的得分、耗时和费用，按题查看执行轨迹、工具调用和模型用量。

[部署指南](docker/README.md) · [配置示例](.env.example) · [OpenAPI](web/openapi.json) · [内置助手](assistant/README.md)

[![EvalForge 架构。Go API 将实验和 River 作业写入 PostgreSQL，Worker 调度 Harbor 评测和 OpenHands 助手，模型请求经计量网关转发。](assets/architecture.png)](assets/architecture.puml)

## 快速开始

在装有 Docker Compose 和 Python 3.12 的 Linux 主机上，按[首次部署指南](docker/README.md#首次部署)导入 PatchLoop 源码包并启动服务。将 `.env` 中的 `ACP_API_TOKEN` 导出到当前 shell 后，运行模拟示例。

```sh
curl -fsS http://127.0.0.1:18080/readyz
python3 scripts/demo.py flow
```

## 题集准备与 Agent 接入

[启用评测](docker/README.md#启用-v2-评测)后，打开[工作台](http://127.0.0.1:18080/experiments)，选择 **新建评测**。

1. 从 Harbor 目录选择题目和一到两个 Agent 配置，确认需要下载的资源后提交。
2. 在实验详情中查看原生评分和执行轨迹。可按新规则复评历史轨迹，保留初评结果。
3. 在 **配置比较与报告** 中导出 Markdown 或 JSON，也可以让[内置助手](assistant/README.md)分析失败样本并引用原始记录。
4. 将失败样本保存为案例，发布为回归题集，供后续版本复测。

接入自定义 Linux CLI 时，在 **Harbor 目录与资源** 中指定本地源码目录。助手生成适配脚本，平台试跑验证后由你确认注册。[CLI 接入指南](assistant/README.md#接入本地-cli-agent)

[![CLI 接入时序。用户指定源码目录，助手根据只读快照生成适配文件，EvalForge 用 Harbor 试跑并展示差异，用户确认注册。](assets/cli-adapter.png)](assets/cli-adapter.puml)

## 已知评测问题

允许访问公网时，Agent 可能获取上游参考补丁。统计独立解题通过率时，需人工排除已确认受影响的样本。[SWE-rebench 案例与轨迹证据](docker/README.md#评测网络与参考答案)
