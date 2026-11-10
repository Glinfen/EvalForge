# 固定真实开发子集

本版本只含 `open-jarvis__OpenJarvis-465`，沿用此前 SWE-rebench Harbor 转换的题目描述、原测试脚本、测试名单和日志解析器。来源仓库、base commit、原始镜像 digest、描述与验证器文件指纹写入 `manifest.json`。未包含原项目全部源码，运行时从固定公开基线镜像构建。

该题此前已经检查过，并曾按旧实验中 PatchLoop 未通过、Codex 通过的条件选出；因此只能用于开发兼容性验收，不能视为随机样本或用来报告 agent 效果比较。与六个 MVP 题目使用不同 suite，分别记录结果。本任务不调用真实模型。

任务限定为单服务、单步骤，只允许修改 `src/openjarvis/cli/agent_cmd.py`，原测试、依赖及配置不可修改。代理工作区为 `/workspace/repo`；预构建的 Python 3.13 项目依赖保留在 `/OpenJarvis/.venv`，不随代理产物覆盖。独立 verifier 从固定 Git commit 恢复新副本，应用允许的变更，并离线执行原 `test.sh`。无动态安装、联网或模型调用。

原脚本可在测试收集失败时输出 reward=0，因此外层先删除其临时 reward，再验证 JUnit 与原 `FAIL_TO_PASS`、`PASS_TO_PASS` 的全部 18 项测试一致。测试缺失、跳过、setup error、超时和矛盾报告均记为 verifier error。固定正确/错误补丁仅用于验证这条链路。

构建与恢复入口：`scripts/build_agent_tasks.py`、`scripts/prepare_harbor_tasks.py`。恢复输入包含固定镜像 ID、task 内容指纹、基线 commit 及工作区逐文件清单；不依赖历史临时容器或手工修改。
