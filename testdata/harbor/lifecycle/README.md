# Harbor 生命周期 fixture

`FixtureAgent` 写入固定文本，Harbor 收集 `/tmp/workspace/answer.txt`，独立 verifier 检查内容和 UID/GID，并断言容器没有宿主 Docker socket。使用容器可写层保存工作区，避免 tmpfs 产物无法通过当前 Docker cp 路径导出。没有模型调用、provider 配置、数据库或线上服务。

## 本地定向检查

```sh
uv sync --project executor --frozen
uv run --project executor --frozen --offline pytest executor/tests/test_harbor_environment.py executor/tests/test_lifecycle_evidence.py -q
```

Windows 只证明包接口、文件内容及逻辑。`asyncio` 需要系统支持本地 socketpair；文件 fsync/rename、UID/GID、Compose 及进程停止以 Linux 实测为准。

## 服务器验证入口

Docker 仅在仓库约定的 `glinfen@lab-pc` 执行。先核查路径、权限、Docker/Compose/uv/Go；在 `/data/agent-control-plane/` 下为本次验证建立新的独立 checkout 和证据目录，不能覆盖旧部署。测试控制进程使用 root 或 UID/GID 10001，以便准备本次新建的 bind 目录；不会修改既有目录权限。无需启动 API、数据库或 River。

旧 `scripts/package_workspace.py` 尚不包含 executor。此次只需上传下面明确列出的输入：`executor/pyproject.toml`、`executor/uv.lock`、`executor/UPSTREAM.md`、`executor/acp_executor/`、`executor/tests/`、`testdata/harbor/lifecycle/`、`docker/executor.Dockerfile`、`.dockerignore`、`scripts/record_harbor_build.py`；使用 Go 入口时还需要正常项目源码。排除 `.venv`、缓存、`.env` 和运行证据。正式打包集成仍由 TASK-13 完成。

以下命令在已核查的独立服务器 checkout 中执行；`ACP_HARBOR_EVIDENCE_ROOT` 指向本次已创建且可写的绝对目录。

```sh
uv sync --project executor --frozen
docker build -f docker/executor.Dockerfile -t acp-executor:task01 .
docker pull python:3.12.12-slim-bookworm@sha256:593bd06efe90efa80dc4eee3948be7c0fde4134606dd40d8dd8dbcade98e669c
export ACP_TEST_EXECUTOR_IMAGE=$(docker image inspect --format '{{.Id}}' acp-executor:task01)
export ACP_DOCKER_TESTS=1 ACP_HARBOR_TESTS=1
uv run --project executor --frozen --offline python scripts/record_harbor_build.py
uv run --project executor --frozen --offline pytest executor/tests/test_lifecycle_docker.py -v --junitxml "$ACP_HARBOR_EVIDENCE_ROOT/lifecycle.xml"
# 等价的 Go 集成入口（二选一，不重复运行）：
go test -tags=integration ./tests/integration -run '^TestHarborLifecycle$' -v -timeout 20m
```

单场景可使用 pytest 的具体用例，例如 `executor/tests/test_lifecycle_docker.py::test_cancel_during_verifier_create`。开关关闭才 skip；显式开启后缺镜像、证据路径、权限或 Docker 都应失败。测试不会构建/拉取其他题目镜像，不执行模型或压测。

## 场景与证据

| 场景 | 控制点与关键断言 |
| --- | --- |
| 正常 trial | agent 与 separate verifier 均有实例身份；产物评分为 1；keep_containers 后三个容器、两个网络、两个卷可核查 |
| worker 失联 | 杀死独立控制进程后重新领取只 adopt；agent 运行计数为 1；真实 River worker 留待 TASK-06 |
| supervisor 强杀 | 在 agent barrier 强杀；停止全部 child；缺终态 manifest 只能报告 partial/lost |
| 发布后强杀 | 完整 manifest 已发布的结果保留原字节，不能误判 lost |
| create/start 响应丢失 | 在实际 RPC 返回后、持久化确认前阻塞并强杀；按 inspect 正证据决议，不重放操作 |
| 取消与 verifier 创建竞争 | 在创建前 barrier 取消；先停止创建者，再确认 child；停止后不得创建 verifier |
| 延迟 create | 宿主测试代理接收真实 Docker create，暂缓转发；创建者死亡及多次空容器扫描仍保持 cleanup_required；显式放行后收回迟到资源 |
| Docker 不可达 | 仅把该控制器指向不存在的 socket，不停止共享 daemon；保持活动状态，恢复后再确认 |
| owner 隔离 | 另一 owner 的容器、网络和卷身份不变，其执行仍运行 |

每个 owner 有 `input/`、`control/`、`shared/`、`evidence/`。control 只属于控制器，supervisor 只挂同绝对路径的 input/shared。child 只挂具体 Harbor 日志目录。每次创建/启动意图、逐角色实际资源、时间线、每轮停止前后 inspect 均保留；`evidence/scans/` 不覆盖历史轮次。发布结果绑定 owner、内容 hash 和文件 manifest。

未知 create/start 不会因超时或空扫描自动消失，测试 teardown 也不强删未知资源。测试失败后按输出的 owner 路径处理，恢复 Docker 后可用 `python -m acp_executor.probe finish --root <该路径> --remove` 再核查；未决意图仍不能确认时必须保留现场，不能手改意图伪装验收通过。清理只按已验证资源 ID 删除 container/network/volume，不删除镜像、不使用 prune。

2026-11-06：28 个离线用例和 10 个服务器 Docker 场景全部通过，B1 在上述原型范围内 PASS。正常 trial 经 Go 入口执行，其余 9 个故障场景单独执行，未重复运行通过的用例。交付细节见本地 `docs/vnext/DELIVERY_LOG.md`，证据在 `build/vnext/task01-local/` 和 `build/vnext/task01-server/`。
