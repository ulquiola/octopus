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
