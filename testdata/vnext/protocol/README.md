# v2 文件协议样例

TASK-03 的冻结协议基础；本目录由 `scripts/prepare_protocol_fixtures.py` 生成固定假数据，不启动 agent、Harbor、Docker 或读取 provider 凭据。TASK-05/06 已将其接到正式 worker；TASK-01/02 原型仍可独立运行。

- `run.json`：attempt owner、sample/attempt 身份、不可变 snapshot、固定镜像/版本、预分配 initial grade。`input_sha256` 对整个 run 去掉自身字段计算，绑定 evaluator、证据和 owner；区别于 tasks.input_sha256 的 snapshot 指纹。`run-grade.json` 绑定同一 source attempt，但使用独立 grade owner 和已发布证据引用，禁止 agent execution。
- `launch.json`：Go 在 durable launch intent 提交后发布；首次 started_at 加 hard_ms 得到固定 deadline，重投不能延长。必须与 run 的 owner/input hash 一致。
- `result-*.json`：执行、评分、采集和 artifact manifest 分开。verifier_error 保留 agent succeeded；超时或取消可保留 valid task.pass=true；trace_gap 不伪造完整轨迹。collection.sources 冻结已关闭来源的 source_id、最终 sequence、字节长度及 hash，供后续采集器核对固定边界；复评引用原 artifact，保留原 owner。
- `canonical-vectors.json`：复用 Go `CanonicalJSON` 的 UTF-8、排序键、紧凑分隔、非 HTML 转义规则，U+2028/U+2029 转义；保留输入数值的词法表示，金额使用 decimal string。指纹必须从收到的严格校验文档计算，不能先经过默认值填充或浮点重编码。无 Unicode 归一化。
- `reject-vectors.json`：Go/Python 共用未知字段（含大小写别名）、错误版本、类型、资源、冻结复评证据和时间格式反例；结果反例重新计算 hash，确保测到语义校验。
- `accept-vectors.json`：共用合法边界，包括复评产生新评分产物、结果仅返回新产物，以及小数秒和纳秒精度的时间戳。

v2 所有声明字段必须出现，可空指针明确传 `null`，数组传 `[]`。字段名区分大小写，拒绝未知字段、大小写别名、重复键、非法 UTF-8、未配对 surrogate、非有限数字和尾随 JSON。run/result 均从收到的文档校验指纹。协议 envelope 最大 1 MiB；单 raw trace 64 MiB、artifact 256 MiB、每次运行总量 1 GiB；trace 内联 16 KiB，每批最多 50 事件 / 256 KiB。

时长为 int64 毫秒；时间戳固定为 `YYYY-MM-DDTHH:MM:SS[.fraction]Z`，年份 0001–9999，小数秒可省略，提供时为 1–9 位。拒绝仅日期、紧凑日期、空格分隔、逗号小数、无效日历和超出纳秒的精度。launch 截止时间按精确差值核对 hard_ms，不通过截断毫秒或浮点舍入放行延长。

独立复评的 `run.evidence` 按 artifact ID 冻结 hash；同一 ID 可引用不同 pointer，但不能声明不同 hash。结果若返回原 attempt 的产物，其 ID/hash 必须匹配冻结输入且保持原 owner 和 published 状态；本轮新 verifier 输出使用 grade owner 和新的 artifact ID。结果不必重复列出所有输入元数据，但其中的 score 仍只能引用本次 manifest 中可核验的产物。实际文件和数据库记录的存在性仍由后续导入链验证。

raw trace 的来源边界与 raw_trace 产物各自累计也不能超过 64 MiB。实验组装后须设置 sealed，才允许建立 assessment；assessment 先在 draft 中物化全部成员，再封存，封存后不能追加成员。v2 attempt/grade 进入终态要求对应 execution session 已记录资源停止确认。

`result_sha256` 为移除自身字段后的 CanonicalJSON SHA-256。artifact 引用必须有匹配 hash 和 published 状态；`resources_stopped` 只是协议声明，后续控制器仍须独立 inspect 证明，不能据此单独判定资源已停止。数据库中的验证时间同样只由受信任控制器写入。

TASK-06 的 supervisor 报告位于 `shared/result.json`，其中 `resources_stopped=false`，属于未获停止证明的输入，不会直接通过终态 `ParseResultV2`/`parse_result`。Go 在持久化 stop seal、停止创建者并确认全部资源停止后，校验原始 hash/身份/版本及其余契约，补入停止事实并在 `control/result.json` 封存新的终态 hash；原报告不覆盖。数据库回滚只重导入封存结果；unknown create、daemon 不可达时不得生成该停止证明。

协议错误类别：agent_error、verifier_error、timeout、user_cancelled、execution_lost、protocol_error、collection_error、resource_error；阶段：preparing、agent、verifying、collecting、cleanup。原生 exception 类型和脱敏消息另行保存，不从文字反推执行终态。

旧 profile/snapshot/result 缺版本时按 v1 分派；旧类型及 v1 API 不接收 v2。数据库 major 是整数 1/2，文件版本是字符串 `1.0`/`2.0`。v2 的 verdict 恒为 not_run，task.pass 仅来自 score。
