# 日志请求体压缩与保留策略设计

## 背景

生产环境常驻内存 300MB+。核实后端已经是 Go，内存主要来自进程内日志：

- `internal/relay/state.go` 中 `maxFinished = 50`，`RequestState.requestBody` / `responseBody` 以 `string` 保留完整请求体和响应体。
- 生产日志快照 50 条：请求体合计 `141,530,189` 字符，平均 `2.83MB/条`；Claude Code 单次请求携带约 30 万 token 上下文，单条请求体约 2.8MB。响应体合计仅 `229,830` 字符。
- 本地复现（同一镜像、2.7MB 请求体）：基线 62MiB，50 条请求后 296.5MiB，随条数线性增长。
- 清空日志后 RSS 不立即下降，是 Go 运行时惰性归还内存；主因仍是保留的请求体把活堆顶高。

## 目标

1. 50 条日志的常驻内存从约 140MB 降到 10～50MB。
2. 未超过保留上限的请求体仍可完整查看。
3. API 路径和返回类型不变，前端只增加截断提示。
4. 不改变 relay 转发、重试和流式处理逻辑。

## 非目标

- 不做日志落盘，不保留重启前的日志。
- 不处理已发现的 AxonHub Anthropic 入站流 SIGSEGV 与 `price.UpdateLLMPrice` panic，两者单独排查。
- 不默认设置 `GOMEMLIMIT`。
- 不改变日志页现有交互，截断提示除外。

## 存储模型

`RequestState` 的请求体和响应体由 `string` 改为内部结构：

```go
type storedBody struct {
    raw        string // 未压缩内容；压缩后为空。
    compressed []byte // gzip 内容；未压缩时为 nil。
    size       int    // 原始字节数，供界面展示。
    truncated  bool   // 保存的内容是否小于原始内容。
}
```

`RequestState` 增加导出字段，供状态流和日志详情展示：

```go
RequestBodySize       int  `json:"request_body_size"`
ResponseBodySize      int  `json:"response_body_size"`
RequestBodyTruncated  bool `json:"request_body_truncated"`
ResponseBodyTruncated bool `json:"response_body_truncated"`
```

`newRequestState` 立即写入 `RequestBodySize` 和 `RequestBodyTruncated`；响应体两个字段在终态写入。未导出的 `requestBody` / `responseBody` 不进入 JSON，和现在一致。

## 保存策略

常量：

| 名称 | 值 | 含义 |
|---|---:|---|
| `logBodyCompressThreshold` | 64KB | 低于该值不压缩 |
| `logBodyMaxBytes` | 4MB | 原始内容保留上限 |
| `logBodyMaxCompressed` | 1MB | 压缩内容保留上限 |
| `logBodyFallbackBytes` | 64KB | 压缩后仍过大时保留的原文前缀 |

处理规则：

| 原始大小 | 处理 |
|---|---|
| < 64KB | 原样保存，不压缩 |
| 64KB ～ 4MB | gzip `BestSpeed`；压缩后更小才保存压缩内容，否则保留原文 |
| > 4MB | 先按 UTF-8 边界截断到 4MB，再压缩 |
| 压缩后 > 1MB | 退化为保留原文前 64KB，`truncated = true` |

`size` 始终记录原始字节数；`truncated` 表示保存的内容（解压后）小于原始内容。

内存估算：

- Claude Code 请求体以重复文本为主，2.8MB 通常压缩到 100～300KB，50 条约 10～20MB。
- 最坏情况受 `logBodyMaxCompressed = 1MB` 约束，50 条约 50MB；不可压缩内容退化为 64KB 原文，50 条约 3.2MB。

## 生命周期与并发

1. **请求开始**：`newRequestState` 用 `newStoredBody(body)` 保存日志请求体。超过 4MB 时按 UTF-8 边界截断并 `strings.Clone`，释放被截掉的尾部；转发使用的 `raw.Body` 是另一份数据，不受影响。
2. **运行中**：`RequestBody` 返回原始请求体，不触发解压。
3. **请求结束**：`markSucceeded` / `markFailed` / `markCanceled` 在进入终态前完成压缩：
   - 短暂加锁，取出请求体和本次响应体字符串。
   - 释放全局 `mu`，在锁外执行截断和 gzip。
   - 重新加锁，写回两个 `storedBody`，再执行原有的 `finishLocked`。
   - 压缩不持有全局锁，避免 10～30ms 的 gzip 阻塞其他请求的状态更新；`finishLocked` 发布的终态快照已经是压缩后的状态。
4. **裁剪**：`finishLocked` 读取 `log_max_finished` 设置，收集所有已结束请求并按 ID 排序，一次性删除超出数量的最旧记录。降低设置值后，下一次请求结束即生效。
5. **清空**：`Clear()` 删除全部已结束请求，压缩块随引用释放，由 GC 回收。

`compactStoredBody` 对已压缩或内容为空的 `storedBody` 直接返回；对未压缩内容重复调用不会改变保存的内容（退化为 64KB 原文的记录再次调用时可能被压缩，解压后内容不变）。

## API 与前端

- `GET /api/v1/log/request-body/:id` 与 `GET /api/v1/log/response-body/:id` 路径和返回类型不变；内部按需解压，返回字符串。
- 解压输出限制为 `logBodyMaxBytes`，避免异常数据放大。
- `web/src/api/log.ts` 的 `RelayLogOverview` 增加四个字段：
  - `request_body_size: number`
  - `response_body_size: number`
  - `request_body_truncated: boolean`
  - `response_body_truncated: boolean`
- `web/src/components/modules/log/Item.tsx`：
  - 请求页签和响应页签在 `truncated` 时显示提示，例如“原始 2.8MB，仅保留前 64KB”。
  - 截断后的 JSON 可能不完整，`JsonContent` 已有纯文本兜底，不会白屏。
- `web/src/lib/utils.ts` 增加字节格式化工具，按现有 `formatCount` / `formatMoney` 的风格返回值和单位。
- 补齐 `zh_hans`、`zh_hant`、`en` 三份翻译。

## 配置

新增设置项：

- key：`log_max_finished`
- 默认值：`50`
- 校验：整数，范围 `10～200`
- `model.DefaultSettings` 增加该行，`Setting.Validate` 增加对应校验
- 读取：`finishLocked` 通过 `op.SettingGetInt` 读取；读取失败或越界时回退 `50`
- 生效：保存后下一次请求结束生效，无需重启

前端：

- `web/src/api/setting.ts` 的 `SettingKey` 增加 `LogMaxFinished: 'log_max_finished'`。
- 设置页“日志”卡片（`web/src/components/modules/setting/Log.tsx`）增加数量输入框，与“清空日志”并列，失焦保存并沿用现有成功提示。

设置行由 `settingRefreshCache` 自动补齐，不需要数据库迁移。压缩阈值、原始上限、压缩上限保持常量，不暴露配置。

## 错误处理与边界

- 解压失败：记录 warn 日志，接口返回空串，前端走现有“无内容/详情不可用”路径。
- 不可压缩内容：压缩后不小于原文时保留原文；超过 1MB 时退化为前 64KB 原文。
- UTF-8 截断：在 rune 边界切割；截断后 `strings.Clone` 释放尾部内存。
- 并发：请求体在请求开始后不变；响应体只在终态写入；所有读写都在 `mu` 下，压缩在锁外完成。`Clear()` 与终态写入并发时，最多对已移除的对象赋值，不影响正确性。
- 运行中的大请求仍持有原始请求体（每条最多 4MB），并发大请求较多时内存会短时上升；本次不处理，作为后续优化点。
- SSE 快照中的 `RequestState` 按值复制，`storedBody` 中的切片只复制头部，不复制压缩数据。

## 测试与验收

单元测试（`internal/relay`）：

- 小于 64KB 保持原文。
- 64KB 以上可压缩内容保存为 gzip，解压后与原文一致。
- 不可压缩内容保留原文或退化为 64KB 前缀。
- UTF-8 多字节字符在边界截断，不产生非法字节。
- 超过 4MB 的内容被截断，`size` 保留原始值，`truncated = true`。
- `RequestBody` / `ResponseBody` 在运行中返回原文、结束后返回解压内容。
- `log_max_finished` 为 10 时，第 11 条结束后只保留 10 条。
- 截断或损坏的 gzip 流解压返回空串，不返回部分内容，也不 panic。
- 解压输出超过 4MB 时拒绝，且读取在上限处停止。
- `markFailed` / `markCanceled` 与 `markSucceeded` 一样压缩正文。
- 压缩期间并发读取正文无数据竞争（配合 `-race`）。
- 保留条数在两次请求结束之间修改后，下一次结束按新值裁剪；调大不删除记录。

集成与验收：

- `go test ./...`、`go vet ./...` 通过。
- 前端 `tsc --noEmit` 通过。
- 本地镜像配合 mock 上游发送 50 个 2.8MB 请求：
  - RSS 目标低于 100MB（当前为 296MB）。
  - `/request-body/:id` 返回完整原文。
- 发送 10MB 请求：`request_body_size` 为 10MB，`request_body_truncated = true`，日志页显示截断提示。
- 构建多架构镜像并推送，生产更新后复核 RSS。

## 实施范围

后端：

- `internal/relay/state.go`
- `internal/relay/state_test.go` 或新增 `internal/relay/body_test.go`
- `internal/model/setting.go`

前端：

- `web/src/api/log.ts`
- `web/src/api/setting.ts`
- `web/src/components/modules/log/Item.tsx`
- `web/src/components/modules/setting/Log.tsx`
- `web/src/lib/utils.ts`
- `web/src/locales/zh_hans.json`、`zh_hant.json`、`en.json`

不涉及数据库迁移，不修改 relay 的转发、重试和协议转换代码。
