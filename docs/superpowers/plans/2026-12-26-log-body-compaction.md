# 日志请求体压缩 Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 把进程内日志保留的请求/响应体改为 gzip 压缩存储，并把日志保留条数做成可配置，50 条日志常驻内存从约 140MB 降到 10～50MB。

**Architecture:** 在 `internal/relay` 新增 `storedBody`，请求结束时在全局锁外压缩请求体和响应体；`RequestState` 只保留压缩后的数据和大小/截断标记。`/request-body/:id` 与 `/response-body/:id` 按需解压，API 形状不变。新增 `log_max_finished` 设置项，`finishLocked` 按配置一次性裁剪最旧记录。

**Tech Stack:** Go 1.27、标准库 `compress/gzip`、React 19、TypeScript、TanStack Query、use-intl。

**Spec:** `docs/superpowers/specs/2026-12-26-log-body-compaction-design.md`

## Global Constraints

- 保持版本号 `v0.13.13`，不因自用调整自增。
- 不新增第三方依赖。
- 不新增数据库迁移；`log_max_finished` 设置行由 `settingRefreshCache` 自动补齐。
- 不修改 relay 的转发、重试、协议转换代码。
- Go 新增代码注释使用中文，风格与现有代码一致。
- 提交作者使用 `ulquiola <ulquiola@mocha.net>`；若本地未配置，使用 `git -c user.name=ulquiola -c user.email=ulquiola@mocha.net commit ...`。
- 每个任务结束前必须通过对应测试；最终必须通过 `go test ./...`、`go vet ./...`、前端 `tsc --noEmit`。

---

### Task 1: 新增 `storedBody` 与压缩策略

**Files:**
- Create: `internal/relay/body.go`
- Create: `internal/relay/body_test.go`

**Interfaces:**
- Consumes: 无
- Produces:
  - `type storedBody struct { raw string; compressed []byte; size int; truncated bool }`
  - `func newStoredBody(raw string) storedBody`
  - `func compactStoredBody(body storedBody) storedBody`
  - `func decodeStoredBody(body storedBody) string`
  - `func truncateUTF8(s string, max int) string`

- [ ] **Step 1: 写失败测试**

Create `internal/relay/body_test.go`:

```go
package relay

import (
	"crypto/rand"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestNewStoredBodyKeepsSmallRaw(t *testing.T) {
	body := newStoredBody("hello")
	if body.raw != "hello" || body.size != 5 || body.truncated || body.compressed != nil {
		t.Fatalf("body = %+v", body)
	}
}

func TestNewStoredBodyTruncatesUTF8(t *testing.T) {
	raw := strings.Repeat("中", logBodyMaxBytes/3+10)
	body := newStoredBody(raw)
	if body.size != len(raw) || !body.truncated {
		t.Fatalf("size = %d, truncated = %v", body.size, body.truncated)
	}
	if len(body.raw) > logBodyMaxBytes {
		t.Fatalf("stored %d bytes, want <= %d", len(body.raw), logBodyMaxBytes)
	}
	if !utf8.ValidString(body.raw) {
		t.Fatal("truncated body is not valid UTF-8")
	}
}

func TestCompactStoredBodyCompresses(t *testing.T) {
	raw := strings.Repeat("a", 1<<20)
	body := compactStoredBody(newStoredBody(raw))
	if body.raw != "" || len(body.compressed) == 0 {
		t.Fatalf("body was not compressed: raw=%d compressed=%d", len(body.raw), len(body.compressed))
	}
	if body.truncated || body.size != len(raw) {
		t.Fatalf("size = %d, truncated = %v", body.size, body.truncated)
	}
	if got := decodeStoredBody(body); got != raw {
		t.Fatalf("decoded length = %d, want %d", len(got), len(raw))
	}
}

func TestCompactStoredBodyFallsBackForIncompressible(t *testing.T) {
	raw := make([]byte, 2<<20)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	body := compactStoredBody(newStoredBody(string(raw)))
	if body.compressed != nil {
		t.Fatal("incompressible body should not be stored compressed")
	}
	if !body.truncated || body.size != len(raw) {
		t.Fatalf("size = %d, truncated = %v", body.size, body.truncated)
	}
	if len(body.raw) > logBodyFallbackBytes {
		t.Fatalf("fallback kept %d bytes, want <= %d", len(body.raw), logBodyFallbackBytes)
	}
}

func TestCompactStoredBodyKeepsRawWhenCompressionDoesNotHelp(t *testing.T) {
	raw := make([]byte, 70*1024)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	body := compactStoredBody(newStoredBody(string(raw)))
	if body.raw != string(raw) || body.compressed != nil {
		t.Fatalf("body should stay raw: raw=%d compressed=%d", len(body.raw), len(body.compressed))
	}
}

func TestDecodeStoredBodyRejectsCorruptGzip(t *testing.T) {
	if got := decodeStoredBody(storedBody{compressed: []byte("not-gzip")}); got != "" {
		t.Fatalf("got %q, want empty", got)
	}
}
```

- [ ] **Step 2: 运行测试确认失败**

Run:

```bash
cd /Users/ulquiola/Codespace/octopus
go test ./internal/relay -run 'TestNewStoredBody|TestCompactStoredBody|TestDecodeStoredBody' -count=1
```

Expected: 编译失败，提示 `undefined: newStoredBody` / `undefined: storedBody`。

- [ ] **Step 3: 实现 `storedBody`**

Create `internal/relay/body.go`:

```go
package relay

import (
	"bytes"
	"compress/gzip"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/log"
)

const (
	logBodyCompressThreshold = 64 * 1024  // 低于该值不压缩。
	logBodyMaxBytes          = 4 * 1024 * 1024 // 原始内容保留上限。
	logBodyMaxCompressed     = 1024 * 1024     // 压缩内容保留上限。
	logBodyFallbackBytes     = 64 * 1024       // 压缩后仍过大时保留的原文前缀。
)

// storedBody 保存日志请求体或响应体; raw 与 compressed 只有一个非空。
type storedBody struct {
	raw        string // 未压缩内容; 压缩后为空。
	compressed []byte // gzip 内容; 未压缩时为 nil。
	size       int    // 原始字节数, 供界面展示。
	truncated  bool   // 保存的内容是否小于原始内容。
}

// newStoredBody 按原始上限截断日志正文, 并记录原始大小。
func newStoredBody(raw string) storedBody {
	body := storedBody{size: len(raw)}
	if len(raw) <= logBodyMaxBytes {
		body.raw = raw
		return body
	}
	body.raw = truncateUTF8(raw, logBodyMaxBytes)
	body.truncated = true
	return body
}

// compactStoredBody 在锁外压缩正文; 超过压缩上限时只保留原文前缀, 压缩无收益时保留原文。
func compactStoredBody(body storedBody) storedBody {
	if body.raw == "" || len(body.raw) < logBodyCompressThreshold {
		return body
	}
	var buf bytes.Buffer
	writer, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return body
	}
	if _, err := writer.Write([]byte(body.raw)); err != nil {
		_ = writer.Close()
		return body
	}
	if err := writer.Close(); err != nil {
		return body
	}
	if buf.Len() > logBodyMaxCompressed {
		body.raw = truncateUTF8(body.raw, logBodyFallbackBytes)
		body.compressed = nil
		body.truncated = true
		return body
	}
	if buf.Len() >= len(body.raw) {
		return body
	}
	// 按实际大小复制, 不把 bytes.Buffer 的扩容余量一并驻留。
	body.compressed = bytes.Clone(buf.Bytes())
	body.raw = ""
	return body
}

// decodeStoredBody 返回日志正文; 解压失败或内容超限时返回空串。
func decodeStoredBody(body storedBody) string {
	if body.raw != "" {
		return body.raw
	}
	if len(body.compressed) == 0 {
		return ""
	}
	reader, err := gzip.NewReader(bytes.NewReader(body.compressed))
	if err != nil {
		log.Warnf("decode stored log body: %v", err)
		return ""
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, logBodyMaxBytes+1))
	if err != nil {
		log.Warnf("read stored log body: %v", err)
		return ""
	}
	if len(data) > logBodyMaxBytes {
		log.Warnf("stored log body exceeds %d bytes", logBodyMaxBytes)
		return ""
	}
	return string(data)
}

// truncateUTF8 在 rune 边界截断字符串, 并复制截断结果以释放尾部内存。
func truncateUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.Clone(s[:cut])
}
```

- [ ] **Step 4: 运行测试确认通过**

Run:

```bash
cd /Users/ulquiola/Codespace/octopus
go test ./internal/relay -run 'TestNewStoredBody|TestCompactStoredBody|TestDecodeStoredBody' -count=1
```

Expected: `ok github.com/bestruirui/octopus/internal/relay`

- [ ] **Step 5: 格式化并提交**

```bash
cd /Users/ulquiola/Codespace/octopus
gofmt -w internal/relay/body.go internal/relay/body_test.go
git add internal/relay/body.go internal/relay/body_test.go
git -c user.name=ulquiola -c user.email=ulquiola@mocha.net commit -m "feat: :sparkles: 日志请求体压缩存储"
```

---

### Task 2: 接入 `RequestState` 生命周期与正文接口

**Files:**
- Modify: `internal/relay/state.go:38-76`（字段）
- Modify: `internal/relay/state.go:88-115`（`newRequestState`）
- Modify: `internal/relay/state.go:250-290`（`markSucceeded` / `markFailed` / `markCanceled`）
- Modify: `internal/relay/state.go:397-416`（`RequestBody` / `ResponseBody`）
- Modify: `internal/relay/state_test.go`

**Interfaces:**
- Consumes: Task 1 的 `storedBody`、`newStoredBody`、`compactStoredBody`、`decodeStoredBody`
- Produces:
  - `RequestState.requestBody storedBody`
  - `RequestState.responseBody storedBody`
  - `RequestState.RequestBodySize int`
  - `RequestState.ResponseBodySize int`
  - `RequestState.RequestBodyTruncated bool`
  - `RequestState.ResponseBodyTruncated bool`
  - `func (r *RequestState) storeBodies(requestBody, responseBody storedBody)`
  - `func (r *RequestState) compactBodies(responseText string) (storedBody, storedBody)`

- [ ] **Step 1: 写失败测试**

在 `internal/relay/state_test.go` 增加导入和测试。最终导入块：

```go
package relay

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/bestruirui/octopus/internal/db"
	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
)
```

在文件末尾追加：

```go
// resetRequestState 清空进程内请求表, 避免测试之间共享状态。
func resetRequestState(t *testing.T) {
	t.Helper()
	mu.Lock()
	requests = make(map[uint64]*RequestState)
	watchers = make(map[chan RequestState]struct{})
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		requests = make(map[uint64]*RequestState)
		watchers = make(map[chan RequestState]struct{})
		mu.Unlock()
	})
}

func TestStoredBodyAccessorsDecode(t *testing.T) {
	resetRequestState(t)
	raw := strings.Repeat("x", 1<<20)
	mu.Lock()
	requests[1] = &RequestState{
		requestBody:  newStoredBody(raw),
		responseBody: compactStoredBody(newStoredBody(raw)),
	}
	mu.Unlock()
	if got := RequestBody(1); got != raw {
		t.Fatalf("RequestBody length = %d, want %d", len(got), len(raw))
	}
	if got := ResponseBody(1); got != raw {
		t.Fatalf("ResponseBody length = %d, want %d", len(got), len(raw))
	}
}

func TestMarkSucceededCompactsBodies(t *testing.T) {
	resetRequestState(t)
	if err := db.InitDB("sqlite", t.TempDir()+"/test.db", false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := op.InitCache(); err != nil {
		t.Fatal(err)
	}

	requestText := strings.Repeat("a", 1<<20)
	responseText := strings.Repeat("b", 1<<20)
	ctx, cancel := context.WithCancel(context.Background())
	request := &RequestState{
		requestCtx:    ctx,
		requestCancel: cancel,
		requestBody:   newStoredBody(requestText),
	}
	request.markSucceeded(responseText, nil)

	if request.requestBody.compressed == nil || request.responseBody.compressed == nil {
		t.Fatalf("bodies were not compacted: req=%+v resp=%+v", request.requestBody, request.responseBody)
	}
	if request.RequestBodySize != len(requestText) || request.ResponseBodySize != len(responseText) {
		t.Fatalf("sizes = %d/%d", request.RequestBodySize, request.ResponseBodySize)
	}
	if request.RequestBodyTruncated || request.ResponseBodyTruncated {
		t.Fatal("bodies should not be truncated")
	}
	if got := decodeStoredBody(request.requestBody); got != requestText {
		t.Fatal("request body roundtrip failed")
	}
	if got := decodeStoredBody(request.responseBody); got != responseText {
		t.Fatal("response body roundtrip failed")
	}
}
```

- [ ] **Step 2: 运行测试确认失败**

Run:

```bash
cd /Users/ulquiola/Codespace/octopus
go test ./internal/relay -run 'TestStoredBodyAccessorsDecode|TestMarkSucceededCompactsBodies' -count=1
```

Expected: 编译失败，提示 `requestBody undefined` / `storeBodies` 相关错误。

- [ ] **Step 3: 修改 `RequestState` 字段**

在 `internal/relay/state.go` 中，把：

```go
	APIKeyName         string         `json:"api_key_name"`         // 发起请求时的 API Key 名称。
	Usage              llm.Usage      `json:"usage"`                // 请求结束时写入的展示用量。
```

改为：

```go
	APIKeyName           string    `json:"api_key_name"`           // 发起请求时的 API Key 名称。
	Usage                llm.Usage `json:"usage"`                  // 请求结束时写入的展示用量。
	RequestBodySize      int       `json:"request_body_size"`      // 原始请求体字节数。
	ResponseBodySize     int       `json:"response_body_size"`     // 原始响应体字节数。
	RequestBodyTruncated bool      `json:"request_body_truncated"` // 请求体是否因上限被截断。
	ResponseBodyTruncated bool     `json:"response_body_truncated"` // 响应体是否因上限被截断。
```

把：

```go
	requestBody  string // 客户端原始请求体, 体积大故不进状态流, 由独立接口按需拉取。
	responseBody string // 聚合后的完整最终响应体, 同样按需拉取。
```

改为：

```go
	requestBody  storedBody // 客户端原始请求体, 体积大故不进状态流, 由独立接口按需拉取。
	responseBody storedBody // 聚合后的完整最终响应体, 同样按需拉取。
```

- [ ] **Step 4: 修改 `newRequestState`**

把 `newRequestState` 中的：

```go
		requestBody:     body,
```

改为：

```go
		requestBody:            newStoredBody(body),
		RequestBodySize:        len(body),
		RequestBodyTruncated:   len(body) > logBodyMaxBytes,
```

注意保持结构体字段对齐；`gofmt` 会修正空白。

- [ ] **Step 5: 增加 `storeBodies` 与 `compactBodies`**

在 `markSucceeded` 之前加入：

```go
// storeBodies 写入终态正文及其大小/截断标记; 调用方必须持有锁。
func (r *RequestState) storeBodies(requestBody, responseBody storedBody) {
	r.requestBody = requestBody
	r.responseBody = responseBody
	r.RequestBodySize = requestBody.size
	r.RequestBodyTruncated = requestBody.truncated
	r.ResponseBodySize = responseBody.size
	r.ResponseBodyTruncated = responseBody.truncated
}

// compactBodies 在锁外压缩请求体和本次响应体, 避免持全局锁执行 gzip。
func (r *RequestState) compactBodies(responseText string) (storedBody, storedBody) {
	mu.Lock()
	requestBody := r.requestBody
	mu.Unlock()

	requestBody = compactStoredBody(requestBody)
	responseBody := compactStoredBody(newStoredBody(responseText))
	return requestBody, responseBody
}
```

- [ ] **Step 6: 改造三个终态方法**

把 `markSucceeded` 改为：

```go
// markSucceeded 以成功终态定稿请求。
func (r *RequestState) markSucceeded(responseBody string, usage *llm.Usage) {
	storedRequest, storedResponse := r.compactBodies(responseBody)
	mu.Lock()
	defer mu.Unlock()

	r.Status = StatusSuccess
	r.Error = ""
	r.storeBodies(storedRequest, storedResponse)
	r.finishLocked(usage)
}
```

把 `markFailed` 改为：

```go
// markFailed 以失败终态定稿请求, 最终错误取自本次失败原因。
func (r *RequestState) markFailed(err error, responseBody string, usage *llm.Usage) {
	storedRequest, storedResponse := r.compactBodies(responseBody)
	mu.Lock()
	defer mu.Unlock()

	if r.requestCtx.Err() != nil {
		r.Status = StatusCanceled
		r.Error = r.requestCtx.Err().Error()
	} else {
		r.Status = StatusFailed
		r.Error = err.Error()
	}
	r.storeBodies(storedRequest, storedResponse)
	r.finishLocked(usage)
}
```

把 `markCanceled` 改为：

```go
// markCanceled 以取消终态定稿请求, 用于客户端提前断开或主动取消。
func (r *RequestState) markCanceled(err error, responseBody string, usage *llm.Usage) {
	storedRequest, storedResponse := r.compactBodies(responseBody)
	mu.Lock()
	defer mu.Unlock()

	r.Status = StatusCanceled
	r.Error = err.Error()
	r.storeBodies(storedRequest, storedResponse)
	r.finishLocked(usage)
}
```

- [ ] **Step 7: 改造正文读取接口**

把 `RequestBody` 改为：

```go
// RequestBody 返回指定请求保存的原始请求体, 记录不存在时返回空串。
func RequestBody(id uint64) string {
	mu.Lock()
	var body storedBody
	if request := requests[id]; request != nil {
		body = request.requestBody
	}
	mu.Unlock()
	return decodeStoredBody(body)
}
```

把 `ResponseBody` 改为：

```go
// ResponseBody 返回指定请求当前保存的响应体, 记录不存在或响应未完成时返回空串。
func ResponseBody(id uint64) string {
	mu.Lock()
	var body storedBody
	if request := requests[id]; request != nil {
		body = request.responseBody
	}
	mu.Unlock()
	return decodeStoredBody(body)
}
```

- [ ] **Step 8: 运行测试确认通过**

Run:

```bash
cd /Users/ulquiola/Codespace/octopus
gofmt -w internal/relay/state.go internal/relay/state_test.go
go test ./internal/relay -run 'TestStoredBodyAccessorsDecode|TestMarkSucceededCompactsBodies' -count=1
```

Expected: `ok github.com/bestruirui/octopus/internal/relay`

- [ ] **Step 9: 提交**

```bash
cd /Users/ulquiola/Codespace/octopus
git add internal/relay/state.go internal/relay/state_test.go
git -c user.name=ulquiola -c user.email=ulquiola@mocha.net commit -m "feat: :sparkles: 接入日志请求体压缩"
```

---

### Task 3: `log_max_finished` 设置与一次性裁剪

**Files:**
- Modify: `internal/model/setting.go:11-35`（key、默认值）
- Modify: `internal/model/setting.go:38-68`（校验）
- Create: `internal/model/setting_test.go`
- Modify: `internal/relay/state.go:76`（`maxFinished` 常量）
- Modify: `internal/relay/state.go:292-332`（`finishLocked` 裁剪）
- Modify: `internal/relay/state_test.go`

**Interfaces:**
- Consumes: Task 2 的 `RequestState`
- Produces:
  - `model.SettingKeyLogMaxFinished SettingKey = "log_max_finished"`
  - `func logMaxFinished() int`
  - `func trimFinishedLocked(limit int)`
  - `const defaultMaxFinished = 50`

- [ ] **Step 1: 写设置校验失败测试**

Create `internal/model/setting_test.go`:

```go
package model

import "testing"

func TestSettingLogMaxFinishedValidate(t *testing.T) {
	cases := []struct {
		value string
		ok    bool
	}{
		{"9", false},
		{"10", true},
		{"50", true},
		{"200", true},
		{"201", false},
		{"abc", false},
		{"", false},
	}
	for _, tc := range cases {
		setting := Setting{Key: SettingKeyLogMaxFinished, Value: tc.value}
		err := setting.Validate()
		if tc.ok && err != nil {
			t.Fatalf("value %q: unexpected error: %v", tc.value, err)
		}
		if !tc.ok && err == nil {
			t.Fatalf("value %q: expected error", tc.value)
		}
	}
}
```

- [ ] **Step 2: 运行测试确认失败**

Run:

```bash
cd /Users/ulquiola/Codespace/octopus
go test ./internal/model -run TestSettingLogMaxFinishedValidate -count=1
```

Expected: 编译失败，提示 `undefined: SettingKeyLogMaxFinished`。

- [ ] **Step 3: 增加设置项与校验**

在 `internal/model/setting.go` 的常量块中加入：

```go
	SettingKeyLogMaxFinished         SettingKey = "log_max_finished"         // 进程内最多保留的已结束请求数量(10-200)
```

在 `DefaultSettings` 中加入：

```go
		{Key: SettingKeyLogMaxFinished, Value: "50"}, // 默认保留 50 条已结束请求
```

在 `Validate` 的 `switch` 中加入：

```go
	case SettingKeyLogMaxFinished:
		count, err := strconv.Atoi(s.Value)
		if err != nil {
			return fmt.Errorf("log max finished must be an integer")
		}
		if count < 10 || count > 200 {
			return fmt.Errorf("log max finished must be between 10 and 200")
		}
		return nil
```

- [ ] **Step 4: 运行设置测试确认通过**

Run:

```bash
cd /Users/ulquiola/Codespace/octopus
gofmt -w internal/model/setting.go internal/model/setting_test.go
go test ./internal/model -run TestSettingLogMaxFinishedValidate -count=1
```

Expected: `ok github.com/bestruirui/octopus/internal/model`

- [ ] **Step 5: 写裁剪失败测试**

在 `internal/relay/state_test.go` 末尾追加：

```go
func TestTrimFinishedLockedKeepsNewest(t *testing.T) {
	resetRequestState(t)
	mu.Lock()
	for id := uint64(1); id <= 12; id++ {
		requests[id] = &RequestState{ID: id, Status: StatusSuccess}
	}
	trimFinishedLocked(10)
	if len(requests) != 10 {
		mu.Unlock()
		t.Fatalf("requests = %d, want 10", len(requests))
	}
	for id := uint64(1); id <= 2; id++ {
		if _, ok := requests[id]; ok {
			mu.Unlock()
			t.Fatalf("old request %d was kept", id)
		}
	}
	for id := uint64(3); id <= 12; id++ {
		if _, ok := requests[id]; !ok {
			mu.Unlock()
			t.Fatalf("new request %d was dropped", id)
		}
	}
	mu.Unlock()
}

func TestLogMaxFinishedFromSetting(t *testing.T) {
	resetRequestState(t)
	if err := db.InitDB("sqlite", t.TempDir()+"/test.db", false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = op.SettingSetString(model.SettingKeyLogMaxFinished, "50")
		_ = db.Close()
	})
	if err := op.InitCache(); err != nil {
		t.Fatal(err)
	}
	if err := op.SettingSetString(model.SettingKeyLogMaxFinished, "10"); err != nil {
		t.Fatal(err)
	}
	if got := logMaxFinished(); got != 10 {
		t.Fatalf("logMaxFinished = %d, want 10", got)
	}
	if err := op.SettingSetString(model.SettingKeyLogMaxFinished, "999"); err != nil {
		t.Fatal(err)
	}
	if got := logMaxFinished(); got != defaultMaxFinished {
		t.Fatalf("logMaxFinished = %d, want %d", got, defaultMaxFinished)
	}
}
```

- [ ] **Step 6: 运行测试确认失败**

Run:

```bash
cd /Users/ulquiola/Codespace/octopus
go test ./internal/relay -run 'TestTrimFinishedLockedKeepsNewest|TestLogMaxFinishedFromSetting' -count=1
```

Expected: 编译失败，提示 `undefined: trimFinishedLocked` / `undefined: logMaxFinished`。

- [ ] **Step 7: 实现配置读取与裁剪**

把 `internal/relay/state.go` 中的：

```go
const maxFinished = 50                               // 进程内最多保留的已结束请求数量。
```

改为：

```go
const defaultMaxFinished = 50 // 未配置或配置非法时保留的已结束请求数量。
```

在 `finishLocked` 之前加入：

```go
// logMaxFinished 读取日志保留条数配置; 未配置、非法或越界时回退默认值。
func logMaxFinished() int {
	count, err := op.SettingGetInt(model.SettingKeyLogMaxFinished)
	if err != nil || count < 10 || count > 200 {
		return defaultMaxFinished
	}
	return count
}

// trimFinishedLocked 删除超出 limit 的最旧已结束请求; 调用方必须持有锁。
func trimFinishedLocked(limit int) {
	finishedIDs := make([]uint64, 0, len(requests))
	for id, request := range requests {
		if request.Status == StatusRunning || request.Status == StatusCommitted {
			continue
		}
		finishedIDs = append(finishedIDs, id)
	}
	sort.Slice(finishedIDs, func(i, j int) bool { return finishedIDs[i] < finishedIDs[j] })
	if excess := len(finishedIDs) - limit; excess > 0 {
		for _, id := range finishedIDs[:excess] {
			delete(requests, id)
		}
	}
}
```

把 `finishLocked` 末尾的：

```go
	finished := 0
	oldest := uint64(0)
	for id, request := range requests {
		if request.Status == StatusRunning || request.Status == StatusCommitted {
			continue
		}
		finished++
		if oldest == 0 || id < oldest {
			oldest = id
		}
	}
	if finished > maxFinished {
		delete(requests, oldest)
	}
```

改为：

```go
	trimFinishedLocked(logMaxFinished())
```

- [ ] **Step 8: 运行测试确认通过**

Run:

```bash
cd /Users/ulquiola/Codespace/octopus
gofmt -w internal/relay/state.go internal/relay/state_test.go
go test ./internal/relay -run 'TestTrimFinishedLockedKeepsNewest|TestLogMaxFinishedFromSetting' -count=1
```

Expected: `ok github.com/bestruirui/octopus/internal/relay`

- [ ] **Step 9: 提交**

```bash
cd /Users/ulquiola/Codespace/octopus
git add internal/model/setting.go internal/model/setting_test.go internal/relay/state.go internal/relay/state_test.go
git -c user.name=ulquiola -c user.email=ulquiola@mocha.net commit -m "feat: :sparkles: 日志保留条数可配置"
```

---

### Task 4: 前端类型、字节格式化与截断提示

**Files:**
- Modify: `web/src/api/log.ts:30-55`（`RelayLogOverview`）
- Modify: `web/src/lib/utils.ts`（新增 `formatBytes`）
- Modify: `web/src/components/modules/log/Item.tsx:10`（import）
- Modify: `web/src/components/modules/log/Item.tsx:160-175`（计算大小）
- Modify: `web/src/components/modules/log/Item.tsx:246-258`（请求提示）
- Modify: `web/src/components/modules/log/Item.tsx:435-446`（响应提示）
- Modify: `web/src/locales/zh_hans.json`
- Modify: `web/src/locales/zh_hant.json`
- Modify: `web/src/locales/en.json`

**Interfaces:**
- Consumes: 后端新增的 `request_body_size`、`response_body_size`、`request_body_truncated`、`response_body_truncated`
- Produces:
  - `RelayLogOverview.request_body_size: number`
  - `RelayLogOverview.response_body_size: number`
  - `RelayLogOverview.request_body_truncated: boolean`
  - `RelayLogOverview.response_body_truncated: boolean`
  - `formatBytes(bytes: number | undefined): { raw: number, formatted: { value: string, unit: string } }`

- [ ] **Step 1: 扩展日志类型**

在 `web/src/api/log.ts` 的 `RelayLogOverview` 中，在 `rounds: RelayRound[];` 之前加入：

```ts
    request_body_size: number;
    response_body_size: number;
    request_body_truncated: boolean;
    response_body_truncated: boolean;
```

- [ ] **Step 2: 新增字节格式化工具**

在 `web/src/lib/utils.ts` 末尾追加：

```ts
export function formatBytes(bytes: number | undefined): { raw: number, formatted: { value: string, unit: string } } {
  const raw = bytes ?? 0;
  const units = ['B', 'KB', 'MB', 'GB'];
  let value = raw;
  let unit = 0;
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024;
    unit++;
  }
  return {
    raw,
    formatted: { value: value.toFixed(unit === 0 ? 0 : 2), unit: units[unit] },
  };
}
```

- [ ] **Step 3: 在日志详情中计算大小**

把 `web/src/components/modules/log/Item.tsx` 的：

```ts
import { cn } from '@/lib/utils';
```

改为：

```ts
import { cn, formatBytes } from '@/lib/utils';
```

在 `LogDetail` 中，`const errorText = log.error ?? '';` 之后加入：

```ts
    const requestSize = formatBytes(log.request_body_size);
    const responseSize = formatBytes(log.response_body_size);
```

- [ ] **Step 4: 增加请求体截断提示**

把请求页签的：

```tsx
                                ) : (
                                    <JsonContent content={requestBody.data} fallbackText={t('noRequestContent')} />
                                )
```

改为：

```tsx
                                ) : (
                                    <>
                                        {log.request_body_truncated && (
                                            <div className="border-b border-amber-500/30 bg-amber-500/10 px-4 py-2 text-xs text-amber-600 dark:text-amber-400">
                                                {t('requestTruncated', { size: requestSize.formatted.value, unit: requestSize.formatted.unit })}
                                            </div>
                                        )}
                                        <JsonContent content={requestBody.data} fallbackText={t('noRequestContent')} />
                                    </>
                                )
```

注意：请求分支位于三元链中间，后面紧接 `) : !activeGroup ? (`，所以闭合是 `)` 而不是 `)}`。

- [ ] **Step 5: 增加响应体截断提示**

把响应页签的：

```tsx
                            ) : (
                                <JsonContent content={responseBody.data} fallbackText={t('noResponseContent')} />
                            )}
```

改为：

```tsx
                            ) : (
                                <>
                                    {log.response_body_truncated && (
                                        <div className="border-b border-amber-500/30 bg-amber-500/10 px-4 py-2 text-xs text-amber-600 dark:text-amber-400">
                                            {t('responseTruncated', { size: responseSize.formatted.value, unit: responseSize.formatted.unit })}
                                        </div>
                                    )}
                                    <JsonContent content={responseBody.data} fallbackText={t('noResponseContent')} />
                                </>
                            )}
```

- [ ] **Step 6: 补齐翻译**

在 `web/src/locales/zh_hans.json` 的 `log.card` 中，`noResponseContent` 之后加入：

```json
            "requestTruncated": "原始 {size}{unit}，仅保留部分内容",
            "responseTruncated": "原始 {size}{unit}，仅保留部分内容",
```

在 `web/src/locales/zh_hant.json` 对应位置加入：

```json
            "requestTruncated": "原始 {size}{unit}，僅保留部分內容",
            "responseTruncated": "原始 {size}{unit}，僅保留部分內容",
```

在 `web/src/locales/en.json` 对应位置加入：

```json
            "requestTruncated": "Original {size}{unit}, only part is retained",
            "responseTruncated": "Original {size}{unit}, only part is retained",
```

- [ ] **Step 7: 类型检查**

Run:

```bash
cd /Users/ulquiola/Codespace/octopus/web
npm exec --yes pnpm@11.10.0 -- exec tsc --noEmit
```

Expected: 无输出，退出码 0。

- [ ] **Step 8: 提交**

```bash
cd /Users/ulquiola/Codespace/octopus
git add web/src/api/log.ts web/src/lib/utils.ts web/src/components/modules/log/Item.tsx web/src/locales/zh_hans.json web/src/locales/zh_hant.json web/src/locales/en.json
git -c user.name=ulquiola -c user.email=ulquiola@mocha.net commit -m "feat: :sparkles: 日志详情显示截断提示"
```

---

### Task 5: 设置页增加日志保留条数

**Files:**
- Modify: `web/src/api/setting.ts:12-19`（`SettingKey`）
- Modify: `web/src/components/modules/setting/Log.tsx`
- Modify: `web/src/locales/zh_hans.json`（`setting.log.maxFinished`）
- Modify: `web/src/locales/zh_hant.json`
- Modify: `web/src/locales/en.json`

**Interfaces:**
- Consumes: Task 3 的 `log_max_finished` 设置项
- Produces:
  - `SettingKey.LogMaxFinished: 'log_max_finished'`
  - 设置页“日志”卡片中的保留条数输入框

- [ ] **Step 1: 增加设置 key**

在 `web/src/api/setting.ts` 的 `SettingKey` 中加入：

```ts
    LogMaxFinished: 'log_max_finished',
```

- [ ] **Step 2: 改造日志设置卡片**

把 `web/src/components/modules/setting/Log.tsx` 整体替换为：

```tsx
import { useEffect, useRef, useState } from 'react';
import { ScrollText, Trash2 } from 'lucide-react';
import { useTranslations } from 'use-intl';
import { useClearLogs } from '@/api/log';
import { SettingKey, useSetSetting, useSettingList } from '@/api/setting';
import { Button } from '@/components/ui/button';
import { Input } from '@/components/ui/input';
import { toast } from 'sonner';

// SettingLog 提供进程内完成日志的保留条数设置和清空操作。
export function SettingLog() {
    const t = useTranslations('setting');
    const clearLogs = useClearLogs();
    const { data: settings } = useSettingList();
    const setSetting = useSetSetting();
    const [maxFinished, setMaxFinished] = useState('');
    const initialMaxFinished = useRef('');

    useEffect(() => {
        if (!settings) return;
        const setting = settings.find((item) => item.key === SettingKey.LogMaxFinished);
        if (setting) {
            queueMicrotask(() => setMaxFinished(setting.value));
            initialMaxFinished.current = setting.value;
        }
    }, [settings]);

    const handleClearLogs = () => {
        clearLogs.mutate(undefined, {
            onSuccess: () => toast.success(t('log.clearSuccess')),
            onError: () => toast.error(t('log.clearFailed')),
        });
    };

    const handleSaveMaxFinished = () => {
        const value = maxFinished.trim();
        const parsed = Number(value);
        if (!Number.isInteger(parsed) || parsed < 10 || parsed > 200) {
            toast.error(t('log.maxFinished.invalid'));
            setMaxFinished(initialMaxFinished.current);
            return;
        }
        const normalized = String(parsed);
        if (normalized === initialMaxFinished.current) return;
        setSetting.mutate({ key: SettingKey.LogMaxFinished, value: normalized }, {
            onSuccess: () => {
                toast.success(t('saved'));
                initialMaxFinished.current = normalized;
                setMaxFinished(normalized);
            },
        });
    };

    return (
        <div className="space-y-5 rounded-3xl border border-border bg-card p-6">
            <h2 className="flex items-center gap-2 text-lg font-bold text-card-foreground">
                <ScrollText className="size-5" />
                {t('log.title')}
            </h2>
            <div className="flex items-center justify-between gap-4">
                <div className="flex items-center gap-3">
                    <ScrollText className="size-5 text-muted-foreground" />
                    <span className="text-sm font-medium">{t('log.maxFinished.label')}</span>
                </div>
                <Input
                    type="number"
                    min={10}
                    max={200}
                    value={maxFinished}
                    onChange={(e) => setMaxFinished(e.target.value)}
                    onBlur={handleSaveMaxFinished}
                    className="w-48 rounded-xl"
                />
            </div>
            <div className="flex items-center justify-between gap-4">
                <div className="flex items-center gap-3">
                    <Trash2 className="size-5 text-muted-foreground" />
                    <span className="text-sm font-medium">{t('log.clear.label')}</span>
                </div>
                <Button
                    variant="destructive"
                    size="sm"
                    onClick={handleClearLogs}
                    disabled={clearLogs.isPending}
                    className="rounded-xl"
                >
                    {clearLogs.isPending ? t('log.clear.clearing') : t('log.clear.button')}
                </Button>
            </div>
        </div>
    );
}
```

- [ ] **Step 3: 补齐设置翻译**

在 `web/src/locales/zh_hans.json` 的 `setting.log` 中，`clear` 之后加入：

```json
            "maxFinished": {
                "label": "保留日志条数",
                "invalid": "日志条数必须是 10 到 200 之间的整数"
            },
```

在 `web/src/locales/zh_hant.json` 对应位置加入：

```json
            "maxFinished": {
                "label": "保留日誌條數",
                "invalid": "日誌條數必須是 10 到 200 之間的整數"
            },
```

在 `web/src/locales/en.json` 对应位置加入：

```json
            "maxFinished": {
                "label": "Retained log entries",
                "invalid": "Log entries must be an integer between 10 and 200"
            },
```

- [ ] **Step 4: 类型检查与 lint**

Run:

```bash
cd /Users/ulquiola/Codespace/octopus/web
npm exec --yes pnpm@11.10.0 -- exec tsc --noEmit
npm exec --yes pnpm@11.10.0 -- run lint
```

Expected: 两条命令均退出码 0。

- [ ] **Step 5: 提交**

```bash
cd /Users/ulquiola/Codespace/octopus
git add web/src/api/setting.ts web/src/components/modules/setting/Log.tsx web/src/locales/zh_hans.json web/src/locales/zh_hant.json web/src/locales/en.json
git -c user.name=ulquiola -c user.email=ulquiola@mocha.net commit -m "feat: :sparkles: 日志保留条数设置"
```

---

### Task 6: 全量自动化验证

**Files:**
- Verify only; no new source files.

**Interfaces:**
- Consumes: Task 1～5 的全部改动
- Produces: 可发布的代码基线

- [ ] **Step 1: 运行 Go 全量测试**

Run:

```bash
cd /Users/ulquiola/Codespace/octopus
go test ./...
```

Expected: 所有包 `ok`，无 FAIL。

- [ ] **Step 2: 运行 Go 静态检查**

Run:

```bash
cd /Users/ulquiola/Codespace/octopus
go vet ./...
```

Expected: 无输出，退出码 0。

- [ ] **Step 3: 运行前端类型检查**

Run:

```bash
cd /Users/ulquiola/Codespace/octopus/web
npm exec --yes pnpm@11.10.0 -- exec tsc --noEmit
```

Expected: 无输出，退出码 0。

- [ ] **Step 4: 运行前端 lint**

Run:

```bash
cd /Users/ulquiola/Codespace/octopus/web
npm exec --yes pnpm@11.10.0 -- run lint
```

Expected: 无错误，退出码 0。

- [ ] **Step 5: 提交验证产生的改动（如有）**

如果没有源码改动，跳过提交。若 `gofmt` 或 lint 自动修改了文件：

```bash
cd /Users/ulquiola/Codespace/octopus
git status --short
git add -u
git -c user.name=ulquiola -c user.email=ulquiola@mocha.net commit -m "test: :white_check_mark: 日志压缩全量验证"
```

---

### Task 7: 本地内存验收与镜像发布

**Files:**
- Build artifacts only; `build/` 已被忽略，不提交。

**Interfaces:**
- Consumes: Task 6 通过的代码基线
- Produces: 多架构镜像 `registry.cn-hangzhou.aliyuncs.com/ulquiola/octopus:v0.13.13` 与 `:latest`

- [ ] **Step 1: 构建前端**

Run:

```bash
cd /Users/ulquiola/Codespace/octopus/web
VITE_APP_VERSION=v0.13.13 VITE_GITHUB_REPO=https://github.com/ulquiola/octopus npm exec --yes pnpm@11.10.0 -- run build
cd ..
git checkout -- static/out/README.md 2>/dev/null || true
```

Expected: `static/out` 生成新的压缩资源；`static/out/README.md` 保持被跟踪状态。

- [ ] **Step 2: 交叉编译 Linux 二进制**

Run:

```bash
cd /Users/ulquiola/Codespace/octopus
mkdir -p build/docker/linux/amd64 build/docker/linux/arm64
BUILD_TIME="$(TZ='Asia/Shanghai' date +'%F %T %z')"
LDFLAGS="-X 'github.com/bestruirui/octopus/internal/conf.Version=v0.13.13' -X 'github.com/bestruirui/octopus/internal/conf.BuildTime=${BUILD_TIME}' -X 'github.com/bestruirui/octopus/internal/conf.Author=bestrui' -X 'github.com/bestruirui/octopus/internal/conf.Commit=$(git rev-parse --short HEAD)' -X 'github.com/bestruirui/octopus/internal/conf.Repo=https://github.com/ulquiola/octopus' -s -w"
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -tags=jsoniter -ldflags="$LDFLAGS" -o build/docker/linux/amd64/octopus .
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -tags=jsoniter -ldflags="$LDFLAGS" -o build/docker/linux/arm64/octopus .
file build/docker/linux/amd64/octopus build/docker/linux/arm64/octopus
```

Expected: 两个 ELF 静态可执行文件，分别显示 `x86-64` 和 `aarch64`。

- [ ] **Step 3: 启动 mock 上游**

启动一个返回固定 SSE 的 mock 上游（保存为 `/tmp/octo-acceptance-mock.py`）：

```python
import json
from http.server import BaseHTTPRequestHandler, HTTPServer

class H(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.0"
    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0"))
        self.rfile.read(length)
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        events = [
            {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":None}]},
            {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]},
            {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":1,"total_tokens":101}},
            "[DONE]",
        ]
        for event in events:
            line = event if isinstance(event, str) else json.dumps(event)
            self.wfile.write(f"data: {line}\n\n".encode())
        self.wfile.flush()
    def log_message(self, *args):
        pass

HTTPServer(("0.0.0.0", 18080), H).serve_forever()
```

Run:

```bash
rm -rf /tmp/octo-acceptance
mkdir -p /tmp/octo-acceptance/data
python3 /tmp/octo-acceptance-mock.py >/tmp/octo-acceptance/mock.log 2>&1 &
echo $! >/tmp/octo-acceptance/mock.pid
```

Expected: mock 进程在后台监听 18080。

- [ ] **Step 4: 构建并推送多架构镜像**

Run:

```bash
cd /Users/ulquiola/Codespace/octopus
docker buildx build --builder multiarch \
  --platform linux/amd64,linux/arm64 \
  --no-cache --provenance=false --sbom=false \
  -f scripts/dockerfile/Dockerfile \
  -t registry.cn-hangzhou.aliyuncs.com/ulquiola/octopus:v0.13.13 \
  -t registry.cn-hangzhou.aliyuncs.com/ulquiola/octopus:latest \
  --push .
```

Expected: 推送两个 manifest，输出 digest。

- [ ] **Step 5: 启动新镜像并配置渠道**

Run:

```bash
docker rm -f octo-acceptance >/dev/null 2>&1 || true
docker run -d --name octo-acceptance --platform linux/amd64 \
  --add-host=host.docker.internal:host-gateway \
  -p 18081:18081 \
  -e OCTOPUS_SERVER_PORT=18081 \
  -e OCTOPUS_DATABASE_PATH=/app/data/data.db \
  -v /tmp/octo-acceptance/data:/app/data \
  registry.cn-hangzhou.aliyuncs.com/ulquiola/octopus:v0.13.13
sleep 3
```

等待 3 秒后配置：

```bash
cd /tmp/octo-acceptance
rm -f cookies.txt
curl -sS -c cookies.txt -X POST http://127.0.0.1:18081/api/v1/user/login \
  -H 'Content-Type: application/json' -d '{"username":"admin","password":"admin"}' >/dev/null
curl -sS -b cookies.txt -X POST http://127.0.0.1:18081/api/v1/channel/create \
  -H 'Content-Type: application/json' \
  -d '{"name":"mock","base_url":"http://host.docker.internal:18080","enabled":true,"openai_chat_completion_path":"/v1/chat/completions","keys":[{"name":"k","key":"sk-test","enabled":true}],"models":["m"],"grants":[{"model_name":"m","key_name":"k","protocols":2}]}' >/dev/null
curl -sS -b cookies.txt -X POST http://127.0.0.1:18081/api/v1/group/create \
  -H 'Content-Type: application/json' \
  -d '{"name":"claude-test","mode":"failover","items":[{"channel_grant_id":1}]}' >/dev/null
curl -sS -b cookies.txt -X POST http://127.0.0.1:18081/api/v1/apikey/create \
  -H 'Content-Type: application/json' \
  -d '{"name":"e2e","api_key":"sk-e2e-test","enabled":true}' >/dev/null
```

- [ ] **Step 6: 发送 50 个 2.7MB 请求并测内存**

生成请求体：

```bash
python3 - <<'PY'
import json
text = ("memory test payload " * 140000)[:2_700_000]
body = {"model":"claude-test","stream":True,"messages":[{"role":"user","content":text}]}
with open("/tmp/octo-acceptance/big_chat.json", "w") as f:
    json.dump(body, f)
print("body_bytes=", len(open("/tmp/octo-acceptance/big_chat.json", "rb").read()))
PY
```

Run:

```bash
docker stats --no-stream --format 'baseline={{.MemUsage}}' octo-acceptance
for i in $(seq 1 50); do
  curl -sS -N -m 20 -o /dev/null -X POST http://127.0.0.1:18081/v1/chat/completions \
    -H 'Content-Type: application/json' -H 'Authorization: Bearer sk-e2e-test' \
    --data-binary @/tmp/octo-acceptance/big_chat.json || echo "request $i failed"
  if [ $((i % 10)) -eq 0 ]; then
    printf 'after %d: ' "$i"
    docker stats --no-stream --format '{{.MemUsage}}' octo-acceptance
  fi
done
```

Expected: 50 条后 RSS 低于 100MB（旧版本同场景为 296MB）。

- [ ] **Step 7: 验证正文接口完整性**

Run:

```bash
cd /tmp/octo-acceptance
ID=$(curl -sS -N -m 3 -b cookies.txt http://127.0.0.1:18081/api/v1/log/overview/stream 2>/dev/null | grep '^data: ' | tail -1 | sed 's/^data: //' | jq -r '.id')
curl -sS -b cookies.txt "http://127.0.0.1:18081/api/v1/log/request-body/$ID" | jq -r '.data | length'
```

Expected: 输出约 `2700000`（与生成请求体的字符数一致；JSON 转义可能造成少量差异）。

- [ ] **Step 8: 验证 10MB 截断提示**

生成 10MB 请求并发送：

```bash
python3 - <<'PY'
import json
text = ("x" * 10_000_000)
body = {"model":"claude-test","stream":True,"messages":[{"role":"user","content":text}]}
with open("/tmp/octo-acceptance/huge_chat.json", "w") as f:
    json.dump(body, f)
PY
curl -sS -N -m 30 -o /dev/null -X POST http://127.0.0.1:18081/v1/chat/completions \
  -H 'Content-Type: application/json' -H 'Authorization: Bearer sk-e2e-test' \
  --data-binary @/tmp/octo-acceptance/huge_chat.json
curl -sS -N -m 3 -b /tmp/octo-acceptance/cookies.txt http://127.0.0.1:18081/api/v1/log/overview/stream 2>/dev/null \
  | grep '^data: ' | head -1 | sed 's/^data: //' \
  | jq '{id, request_body_size, request_body_truncated}'
```

Expected: `request_body_size` 约 `10000000`，`request_body_truncated` 为 `true`。

- [ ] **Step 9: 清理验收容器**

```bash
docker rm -f octo-acceptance >/dev/null 2>&1 || true
kill "$(cat /tmp/octo-acceptance/mock.pid)" 2>/dev/null || true
rm -rf /tmp/octo-acceptance /tmp/octo-acceptance-mock.py
```

- [ ] **Step 10: 推送代码与镜像**

```bash
cd /Users/ulquiola/Codespace/octopus
git push https://github.com/ulquiola/octopus.git dev
```

镜像已在 Step 4 推送。生产机需要手动 `docker pull` 新镜像并重启容器；重启后日志为空，运行一段时间后复核 RSS。

---

## Self-Review

### Spec coverage

- 存储模型 `storedBody`、大小/截断字段：Task 1、Task 2。
- 64KB/4MB/1MB/64KB 策略：Task 1。
- 请求开始截断、终态锁外压缩、`finishLocked` 发布压缩后状态：Task 2。
- `RequestBody`/`ResponseBody` 按需解压：Task 2。
- `log_max_finished` 设置、默认 50、10～200 校验、一次性裁剪：Task 3。
- 前端四个字段、截断提示、字节格式化、三份翻译：Task 4。
- 设置页输入框：Task 5。
- 全量测试、vet、tsc、lint：Task 6。
- 50 × 2.7MB 内存验收、10MB 截断验收、镜像发布：Task 7。

### Placeholder scan

- 无 TBD/TODO；每个代码步骤都给出完整代码或命令。
- Task 7 的顺序为：构建前端/二进制 → 启动 mock → 构建推送镜像 → 启动新镜像验收。

### Type consistency

- `storedBody` 字段在 Task 1、2、3 中一致使用 `raw`、`compressed`、`size`、`truncated`。
- `newStoredBody`、`compactStoredBody`、`decodeStoredBody`、`truncateUTF8` 名称在 Task 1、2 中一致。
- `storeBodies`、`compactBodies` 在 Task 2 中定义并使用。
- `logMaxFinished`、`trimFinishedLocked`、`defaultMaxFinished` 在 Task 3 中定义并测试。
- 前端 `request_body_size` 等字段名与后端 JSON tag 一致；`SettingKey.LogMaxFinished` 与后端 `log_max_finished` 一致。
