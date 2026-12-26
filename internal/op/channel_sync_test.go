package op

import (
	"context"
	"testing"

	"github.com/bestruirui/octopus/internal/db"
	"github.com/bestruirui/octopus/internal/model"
)

func TestBuildChannelModelSyncPlan(t *testing.T) {
	existing := []model.ChannelModel{
		{ID: 1, Name: "manual-model", Source: model.ChannelModelSourceManual},
		{ID: 2, Name: "old-auto", Source: model.ChannelModelSourceAuto},
		{ID: 3, Name: "kept-auto", Source: model.ChannelModelSourceAuto},
	}
	fetched := map[string][]model.ChannelFetchModel{
		"key-a": {
			{Name: "manual-model", Protocols: model.ProtocolOpenAIChatCompletion},
			{Name: "new-auto", Protocols: model.ProtocolOpenAIChatCompletion},
			{Name: "kept-auto", Protocols: model.ProtocolAnthropicMessage},
		},
	}
	plan := buildChannelModelSyncPlan(existing, fetched, []string{"key-a"})
	if len(plan.create) != 1 || plan.create[0] != "new-auto" {
		t.Fatalf("create = %v", plan.create)
	}
	if len(plan.deleteIDs) != 1 || plan.deleteIDs[0] != 2 {
		t.Fatalf("deleteIDs = %v", plan.deleteIDs)
	}
	if _, ok := plan.desired["manual-model"]; ok {
		t.Fatalf("manual model must not be managed")
	}
	if got := plan.desired["new-auto"]["key-a"]; got != model.ProtocolOpenAIChatCompletion {
		t.Fatalf("new-auto protocols = %d", got)
	}
	if got := plan.desired["kept-auto"]["key-a"]; got != model.ProtocolAnthropicMessage {
		t.Fatalf("kept-auto protocols = %d", got)
	}
}

func TestBuildChannelModelSyncPlanFailedKeyUntouched(t *testing.T) {
	existing := []model.ChannelModel{{ID: 1, Name: "m", Source: model.ChannelModelSourceAuto}}
	fetched := map[string][]model.ChannelFetchModel{
		"key-a": {{Name: "m", Protocols: model.ProtocolOpenAIChatCompletion}},
	}
	plan := buildChannelModelSyncPlan(existing, fetched, []string{"key-a"})
	if _, ok := plan.desired["m"]["key-b"]; ok {
		t.Fatalf("failed key must not receive grants")
	}
}

func TestFilterDeletableModelIDs(t *testing.T) {
	candidates := []int{2, 3}
	grants := []model.ChannelGrant{
		{ChannelModelID: 2, ChannelKeyID: 10}, // 未同步凭据仍在用模型 2。
		{ChannelModelID: 3, ChannelKeyID: 20}, // 仅同步成功的凭据在用模型 3。
	}
	unsynced := map[int]struct{}{10: {}}
	filtered := filterDeletableModelIDs(candidates, grants, unsynced)
	if len(filtered) != 1 || filtered[0] != 3 {
		t.Fatalf("filtered = %v", filtered)
	}
}

// TestNormalizeChannelConfigSyncProtocols 同步协议范围只接受已知协议位, 0 表示不限制。
func TestNormalizeChannelConfigSyncProtocols(t *testing.T) {
	valid := []model.Protocol{0, model.ProtocolOpenAIChatCompletion, model.ProtocolAnthropicMessage, model.ProtocolOpenAIChatCompletion | model.ProtocolOpenAIResponse | model.ProtocolAnthropicMessage}
	for _, v := range valid {
		cfg, err := normalizeChannelConfig(model.ChannelConfig{Name: "c", BaseURL: "https://example.com", SyncProtocols: v})
		if err != nil {
			t.Fatalf("sync_protocols=%d should be valid: %v", v, err)
		}
		if cfg.SyncProtocols != v {
			t.Fatalf("sync_protocols = %d, want %d", cfg.SyncProtocols, v)
		}
	}
	for _, v := range []model.Protocol{1, 16, 64} {
		if _, err := normalizeChannelConfig(model.ChannelConfig{Name: "c", BaseURL: "https://example.com", SyncProtocols: v}); err == nil {
			t.Fatalf("sync_protocols=%d should be rejected", v)
		}
	}
}

// TestChannelSyncProtocolsPersistAndApply 验证 sync_protocols 在创建/更新(含改回 0)时真实落库,
// 并按过滤后的同步结果收敛 auto 模型授权而不误删模型本身。
func TestChannelSyncProtocolsPersistAndApply(t *testing.T) {
	t.Cleanup(func() { _ = db.Close() })
	if err := db.InitDB("sqlite", t.TempDir()+"/test.db", false); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	detail := &model.ChannelDetail{
		ChannelConfig: model.ChannelConfig{
			Name: "ch", BaseURL: "https://example.com", Enabled: true, SyncProtocols: model.ProtocolOpenAIChatCompletion,
			OpenAIChatCompletionPath: "/v1/chat/completions", AnthropicMessagePath: "/v1/messages",
		},
		Keys:   []model.ChannelKeyConfig{{Name: "k", Key: "sk-t", Enabled: true}},
		Models: []string{},
	}
	created, err := ChannelCreate(detail, ctx)
	if err != nil {
		t.Fatal(err)
	}
	if created.SyncProtocols != model.ProtocolOpenAIChatCompletion {
		t.Fatalf("created sync_protocols = %d", created.SyncProtocols)
	}

	// 模拟未过滤时的旧同步结果: auto 模型曾拿到 chat+message (10)。
	fetched := map[string][]model.ChannelFetchModel{
		"k": {
			{Name: "m-full", Protocols: model.ProtocolOpenAIChatCompletion | model.ProtocolAnthropicMessage},
			{Name: "m-chat", Protocols: model.ProtocolOpenAIChatCompletion | model.ProtocolAnthropicMessage},
		},
	}
	// 首次不过滤同步得到 10
	if _, err := ChannelModelsSync(created.ID, fetched, []string{"k"}, ctx); err != nil {
		t.Fatal(err)
	}
	// 第二次只同步出 chat(2), 收敛 auto 模型
	limited := map[string][]model.ChannelFetchModel{
		"k": {{Name: "m-full", Protocols: model.ProtocolOpenAIChatCompletion}},
	}
	if _, err := ChannelModelsSync(created.ID, limited, []string{"k"}, ctx); err != nil {
		t.Fatal(err)
	}
	after, err := ChannelDetailGet(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	gotByModel := map[string]model.Protocol{}
	for _, g := range after.Grants {
		gotByModel[g.ModelName] |= g.Protocols
	}
	if gotByModel["m-full"] != model.ProtocolOpenAIChatCompletion {
		t.Fatalf("m-full protocols = %d, want chat(2)", gotByModel["m-full"])
	}
	// m-chat 不在本次 fetched 的 key 里? fetched 的 key "k" 已同步, m-chat 不在 allFetched -> 作为 auto 模型被清理是原有语义, 故此处仅断言 m-full 收敛。
	// 再验证存在协议为 0 的 fetched 项时只清授权、不删模型:
	limited["k"] = append(limited["k"], model.ChannelFetchModel{Name: "m-zero", Protocols: 0})
	if _, err := ChannelModelsSync(created.ID, limited, []string{"k"}, ctx); err != nil {
		t.Fatal(err)
	}
	after, err = ChannelDetailGet(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	foundZero := false
	for _, name := range after.Models {
		if name == "m-zero" {
			foundZero = true
		}
	}
	if !foundZero {
		t.Fatalf("model m-zero with zero protocols should not be deleted by name, models=%v", after.Models)
	}

	// 从非零改回 0(不限制) 必须能落库(检查持久化行而非仅缓存)。
	updateDetail := after
	updateDetail.SyncProtocols = 0
	if _, err := ChannelUpdate(&updateDetail, ctx); err != nil {
		t.Fatal(err)
	}
	var rawChannel model.Channel
	if err := db.GetDB().Where("id = ?", created.ID).First(&rawChannel).Error; err != nil {
		t.Fatal(err)
	}
	if rawChannel.SyncProtocols != 0 {
		t.Fatalf("persisted sync_protocols = %d, want 0", rawChannel.SyncProtocols)
	}
}
