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
