package main

import (
	"testing"
	"time"

	"simple-agent/internal/driver"
	"simple-agent/internal/host"
	"simple-agent/internal/message"
	"simple-agent/internal/providers"
	"simple-agent/internal/store"
	"simple-agent/internal/timeline"
)

// TestTurnFooterSurvivesStatusLine 跑**真实的一轮**（driver → 会话日志），
// 断言回合结束行还在。
//
// 这是用户报的那个回归的端到端版：driver 在每轮收尾后追加一条 `[status]`
// 计量行，而 timeline 当时把计量行当成"不结束回合"，于是最后一轮的
// 「已完成，用时 …」整行消失 —— 会话信息与**复制按钮**都挂在这一行上
// （见 uiapp.footerActions），最终输出后面因此什么都没有。
func TestTurnFooterSurvivesStatusLine(t *testing.T) {
	dataDir := t.TempDir()
	catalog := store.NewCatalog(dataDir)
	blobs, err := store.NewBlobs(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	post := serialPost()

	local := host.NewLocal(host.Config{
		Catalog: catalog, Blobs: blobs, Runtime: &headlessRuntime{},
		Selection:    providers.Selection{ProviderID: "fake", Model: "m"},
		SystemPrompt: "你是助手", Workspace: t.TempDir(), MaxToolRounds: 3,
		ContextWindow: 200_000, Post: post,
		StatusLine: true, // 打开计量行：这正是出问题的那个配置
	})
	defer local.Close()
	if local.Active() == nil {
		local.NewSession("")
	}
	sess := local.Active().ID

	payload, _ := host.EncodePayload(host.SendPayload{Text: "在吗"})
	if _, err := local.Submit(host.Command{SessionID: sess, Kind: "send", Payload: payload}); err != nil {
		t.Fatal(err)
	}

	// 会话状态只在它自己的线程（serialPost 队列）上读
	var entries []struct {
		kind string
		text string
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		done := make(chan bool, 1)
		post(func() {
			session := local.Session(sess)
			if session == nil {
				done <- false
				return
			}
			idle := session.Busy() == driver.BusyIdle
			conv := session.Conversation()
			var snapshot []struct {
				kind string
				text string
			}
			for _, entry := range conv.Entries() {
				if entry.Message == nil {
					continue
				}
				text := ""
				for _, part := range entry.Message.Message.Parts {
					if value, ok := part.AsText(); ok {
						text += value
					}
				}
				snapshot = append(snapshot, struct {
					kind string
					text string
				}{string(entry.Message.Message.Role), text})
			}
			entries = snapshot
			// 空闲且最后一条是计量行 → 这一轮已经彻底跑完
			done <- idle && len(snapshot) >= 3 &&
				len(snapshot[len(snapshot)-1].text) > 8 &&
				snapshot[len(snapshot)-1].text[:8] == "[status]"
		})
		if <-done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(entries) < 3 {
		t.Fatalf("回合没跑完，会话里只有 %d 条消息：%+v", len(entries), entries)
	}

	// 用**会话里真实的消息**跑一遍时间线（与界面完全同一条路径）
	view := make(chan []timeline.Item, 1)
	post(func() {
		session := local.Session(sess)
		view <- timeline.Build(session.Conversation().Entries(), session.Busy() == driver.BusyIdle,
			session.Busy() != driver.BusyIdle)
	})
	items := <-view

	var footers []timeline.Item
	for _, item := range items {
		if item.Kind == timeline.KindRoundFooter {
			footers = append(footers, item)
		}
	}
	if len(footers) != 1 {
		kinds := make([]string, 0, len(items))
		for _, item := range items {
			kinds = append(kinds, string(item.Kind))
		}
		t.Fatalf("一轮应恰好有 1 条回合结束行（会话信息 + 复制按钮的宿主），实际 %d：%v",
			len(footers), kinds)
	}
	tail := timeline.TailMessage(footers[0])
	if tail == nil {
		t.Fatal("结束行没有指向最终输出消息，复制按钮会拿不到内容")
	}
	if tail.Message.Role != message.RoleAgent {
		t.Fatalf("结束行应指向 agent 的最终输出，实际 %s", tail.Message.Role)
	}
}
