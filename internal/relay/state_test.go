package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/bestruirui/octopus/internal/db"
	"github.com/bestruirui/octopus/internal/model"
	"github.com/bestruirui/octopus/internal/op"
)

func TestRequestRoundsKeepHistory(t *testing.T) {
	request := &RequestState{}
	for round := 1; round <= 25; round++ {
		request.startRound(func() {}, "ch key", fmt.Sprintf("model-%d", round), model.ProtocolOpenAIChatCompletion)
		request.finishRound(fmt.Sprintf("error-%d", round))
	}
	if len(request.Rounds) != maxRounds {
		t.Fatalf("rounds = %d, want %d", len(request.Rounds), maxRounds)
	}
	last := request.Rounds[len(request.Rounds)-1]
	if last.Round != 25 || last.Error != "error-25" || last.Sending {
		t.Fatalf("last round = %+v", last)
	}
	foundPrevious := false
	for _, round := range request.Rounds {
		if round.Round == 24 && round.Error == "error-24" {
			foundPrevious = true
		}
	}
	if !foundPrevious {
		t.Fatalf("previous failure was dropped: %+v", request.Rounds)
	}
}

func TestRequestRoundsSnapshotImmutable(t *testing.T) {
	request := &RequestState{}
	request.startRound(func() {}, "ch key", "model", model.ProtocolOpenAIChatCompletion)
	snapshot := request.Rounds
	request.finishRound("boom")
	if snapshot[len(snapshot)-1].Error != "" {
		t.Fatalf("finishRound mutated an existing snapshot")
	}
}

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

// initTestDB 为需要设置缓存或统计写入的测试准备独立的临时数据库, 结束后把日志保留条数恢复为默认值。
func initTestDB(t *testing.T) {
	t.Helper()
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

// 活跃请求不参与裁剪: 裁剪会一次性删除多条, 跳过条件一旦失效, 进行中的请求会连同最旧的记录一起被删掉。
func TestTrimFinishedLockedKeepsActiveRequests(t *testing.T) {
	resetRequestState(t)
	mu.Lock()
	defer mu.Unlock()

	// 两条活跃请求取最小的 ID, 即跳过条件失效时最先被误删的位置。
	requests[1] = &RequestState{ID: 1, Status: StatusRunning}
	requests[2] = &RequestState{ID: 2, Status: StatusCommitted}
	// 三种终态都算已结束。
	terminal := []Status{StatusSuccess, StatusFailed, StatusCanceled}
	finished := []uint64{3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14}
	for i, id := range finished {
		requests[id] = &RequestState{ID: id, Status: terminal[i%len(terminal)]}
	}

	const limit = 10
	trimFinishedLocked(limit)

	for _, id := range []uint64{1, 2} {
		if _, ok := requests[id]; !ok {
			t.Fatalf("active request %d was trimmed", id)
		}
	}
	// 12 条已结束裁到 10 条: 只删最旧的两条。
	if want := limit + 2; len(requests) != want {
		t.Fatalf("requests = %d, want %d", len(requests), want)
	}
	for _, id := range finished[:len(finished)-limit] {
		if _, ok := requests[id]; ok {
			t.Fatalf("old finished request %d was kept", id)
		}
	}
	for _, id := range finished[len(finished)-limit:] {
		if _, ok := requests[id]; !ok {
			t.Fatalf("finished request %d was dropped", id)
		}
	}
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

// 设置值不是整数时回退默认值: SettingSetString 不做校验, 非法值可经导入或直接改库进入缓存。
func TestLogMaxFinishedFallsBackOnNonIntegerSetting(t *testing.T) {
	initTestDB(t)
	if err := op.SettingSetString(model.SettingKeyLogMaxFinished, "abc"); err != nil {
		t.Fatal(err)
	}
	if got := logMaxFinished(); got != defaultMaxFinished {
		t.Fatalf("logMaxFinished = %d, want %d", got, defaultMaxFinished)
	}
}

// finishLocked 按配置裁剪: log_max_finished 为 10 时, 第 11 条结束后只保留 10 条。
func TestFinishLockedTrimsToConfiguredLimit(t *testing.T) {
	resetRequestState(t)
	initTestDB(t)
	if err := op.SettingSetString(model.SettingKeyLogMaxFinished, "10"); err != nil {
		t.Fatal(err)
	}

	// 请求 ID 来自进程级自增序列, 不保证从 1 开始, 故按登记时返回的 ID 断言。
	ids := make([]uint64, 0, 11)
	for i := 0; i < 11; i++ {
		request := newRequestState(context.Background(), "model", "", 0, model.ProtocolOpenAIChatCompletion, "{}", 0)
		request.markSucceeded("{}", nil)
		ids = append(ids, request.ID)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 10 {
		t.Fatalf("requests = %d, want 10 (registered IDs %v)", len(requests), ids)
	}
	if _, ok := requests[ids[0]]; ok {
		t.Fatalf("oldest request %d was kept", ids[0])
	}
	for _, id := range ids[1:] {
		if _, ok := requests[id]; !ok {
			t.Fatalf("request %d was dropped", id)
		}
	}
}

// registerRequest 以最小参数登记一条运行中的请求, 供需要经过真实登记路径的测试使用。
func registerRequest(t *testing.T, body string) *RequestState {
	t.Helper()
	return newRequestState(context.Background(), "model", "", 0, model.ProtocolOpenAIChatCompletion, body, 0)
}

// TestMarkFailedAndCanceledCompactBodies 确保 markFailed 和 markCanceled 与 markSucceeded 一样压缩正文并写入大小/截断标记。
func TestMarkFailedAndCanceledCompactBodies(t *testing.T) {
	resetRequestState(t)
	initTestDB(t)

	requestText := strings.Repeat("a", 1<<20)
	responseText := strings.Repeat("e", 1<<20)
	failed := registerRequest(t, requestText)
	failed.markFailed(errors.New("boom"), responseText, nil)
	if failed.Status != StatusFailed || failed.requestBody.compressed == nil || failed.responseBody.compressed == nil {
		t.Fatalf("failed: status = %s, request compressed = %d, response compressed = %d", failed.Status, len(failed.requestBody.compressed), len(failed.responseBody.compressed))
	}
	if failed.RequestBodySize != len(requestText) || failed.ResponseBodySize != len(responseText) || failed.RequestBodyTruncated || failed.ResponseBodyTruncated {
		t.Fatalf("failed sizes = %d/%d", failed.RequestBodySize, failed.ResponseBodySize)
	}
	if got := ResponseBody(failed.ID); got != responseText {
		t.Fatalf("failed response length = %d, want %d", len(got), len(responseText))
	}

	// 取消时没有响应体, 响应正文应保持为空。
	canceled := registerRequest(t, requestText)
	canceled.markCanceled(context.Canceled, "", nil)
	if canceled.Status != StatusCanceled || canceled.requestBody.compressed == nil {
		t.Fatalf("canceled: status = %s, request compressed = %d", canceled.Status, len(canceled.requestBody.compressed))
	}
	if canceled.responseBody.raw != "" || canceled.responseBody.compressed != nil || canceled.responseBody.size != 0 {
		t.Fatalf("canceled response: raw = %d, compressed = %d, size = %d", len(canceled.responseBody.raw), len(canceled.responseBody.compressed), canceled.responseBody.size)
	}
	if got := RequestBody(canceled.ID); got != requestText {
		t.Fatalf("canceled request length = %d, want %d", len(got), len(requestText))
	}
	if got := ResponseBody(canceled.ID); got != "" {
		t.Fatalf("canceled response = %q", got)
	}
}

// TestRequestBodyConcurrentWithCompaction 确保压缩期间并发读取正文不产生数据竞争, 读到的始终是完整原文; 需配合 -race 运行。
func TestRequestBodyConcurrentWithCompaction(t *testing.T) {
	resetRequestState(t)
	initTestDB(t)

	requestText := strings.Repeat("q", 3<<20)
	request := registerRequest(t, requestText)
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for range 8 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if got := RequestBody(request.ID); got != requestText {
					t.Errorf("RequestBody returned %d bytes during compaction, want %d", len(got), len(requestText))
					return
				}
			}
		}()
	}

	request.markSucceeded(strings.Repeat("b", 1<<20), nil)
	close(stop)
	readers.Wait()

	if got := RequestBody(request.ID); got != requestText {
		t.Fatalf("RequestBody after finish: %d bytes, want %d", len(got), len(requestText))
	}
	if got := ResponseBody(request.ID); got != strings.Repeat("b", 1<<20) {
		t.Fatalf("ResponseBody after finish: %d bytes", len(got))
	}
}

// TestFinishLockedAppliesLimitChanges 确保留存条数在两次请求结束之间被修改后, 下一次结束按新值一次性裁剪; 调大不会删除任何记录。
func TestFinishLockedAppliesLimitChanges(t *testing.T) {
	resetRequestState(t)
	initTestDB(t)

	finish := func() {
		registerRequest(t, "{}").markSucceeded("", nil)
	}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(requests)
	}
	setLimit := func(value string) {
		t.Helper()
		if err := op.SettingSetString(model.SettingKeyLogMaxFinished, value); err != nil {
			t.Fatal(err)
		}
	}

	setLimit("20")
	for range 20 {
		finish()
	}
	if got := count(); got != 20 {
		t.Fatalf("requests = %d, want 20", got)
	}

	// 调低后不立即裁剪, 等下一次请求结束才生效。
	setLimit("15")
	if got := count(); got != 20 {
		t.Fatalf("requests = %d before the next finish, want 20", got)
	}
	finish()
	if got := count(); got != 15 {
		t.Fatalf("requests = %d after lowering to 15, want 15", got)
	}

	// 调大不触发删除。
	setLimit("200")
	for range 30 {
		finish()
	}
	if got := count(); got != 45 {
		t.Fatalf("requests = %d after raising to 200, want 45", got)
	}
}

// TestRequestStateJSONShape 确保四个大小/截断字段进入状态流 JSON, 未导出的正文无论压缩前后都不会泄漏到 JSON。
func TestRequestStateJSONShape(t *testing.T) {
	resetRequestState(t)
	initTestDB(t)

	request := registerRequest(t, strings.Repeat("k", 100))
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	running := string(encoded)
	for _, want := range []string{`"request_body_size":100`, `"request_body_truncated":false`, `"response_body_size":0`, `"response_body_truncated":false`} {
		if !strings.Contains(running, want) {
			t.Errorf("running snapshot missing %s", want)
		}
	}

	request.markSucceeded(strings.Repeat("z", 1<<20), nil)
	encoded, err = json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	finished := string(encoded)
	for _, want := range []string{fmt.Sprintf(`"response_body_size":%d`, 1<<20), `"response_body_truncated":false`} {
		if !strings.Contains(finished, want) {
			t.Errorf("finished snapshot missing %s", want)
		}
	}

	assertNoLeak := func(name, text, body string) {
		t.Helper()
		for _, leak := range []string{"compressed", `"raw"`, "requestBody", "responseBody", body} {
			if strings.Contains(text, leak) {
				t.Errorf("%s snapshot leaks %q", name, leak)
			}
		}
	}
	assertNoLeak("running", running, strings.Repeat("k", 32))
	assertNoLeak("finished", finished, strings.Repeat("z", 64))
}

// TestTerminalFlagsReflectStoredBodies 确保终态的大小/截断标记取自压缩后的正文, 而不是沿用登记时的值:
// 退化为前缀的响应体在结束时标记为截断, 界面据此显示提示。
func TestTerminalFlagsReflectStoredBodies(t *testing.T) {
	resetRequestState(t)
	initTestDB(t)

	// 2MB 不可压缩的响应体压缩后超过 1MB 上限, 退化为原文前缀。
	responseText := string(pseudoRandomBytes(2 << 20))
	request := registerRequest(t, "{}")
	request.markSucceeded(responseText, nil)

	if request.ResponseBodySize != len(responseText) || !request.ResponseBodyTruncated {
		t.Fatalf("response size = %d, truncated = %v", request.ResponseBodySize, request.ResponseBodyTruncated)
	}
	if request.RequestBodySize != 2 || request.RequestBodyTruncated {
		t.Fatalf("request size = %d, truncated = %v", request.RequestBodySize, request.RequestBodyTruncated)
	}
	got := ResponseBody(request.ID)
	if len(got) == 0 || len(got) > logBodyFallbackBytes || got != responseText[:len(got)] {
		t.Fatalf("response prefix = %d bytes, want a prefix of at most %d bytes", len(got), logBodyFallbackBytes)
	}
}
