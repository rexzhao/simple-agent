package main

import (
	"errors"
	"testing"

	"simple-agent/internal/config"
)

func TestTailcatPortOf(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"", 7801},
		{":7801", 7801},
		{":9000", 9000},
		{"0.0.0.0:8000", 8000},
		{":0", 7801},        // 随机端口对隧道没有意义 → 用默认值
		{"127.0.0.1", 7801}, // 没有端口
		{":abc", 7801},
		{":70000", 7801},
	}
	for _, c := range cases {
		if got := tailcatPortOf(c.in); got != c.want {
			t.Errorf("tailcatPortOf(%q) = %d，期望 %d", c.in, got, c.want)
		}
	}
}

// 地址簿选定执行端的三种方式：--host / --connect tc… / 只有一条时不写。
func TestNewTailcatViewerSelectsTarget(t *testing.T) {
	book := &config.Config{Hosts: []config.HostEntry{
		{Name: "书房", Tailcat: sampleTailcatAddr, Token: "书房口令"},
		{Name: "公司", Tailcat: sampleTailcatAddr, Port: 9000},
	}}

	t.Run("--host", func(t *testing.T) {
		v, err := newTailcatViewer(book, "", remoteOptions{host: "公司", relayToken: "命令行口令"})
		if err != nil {
			t.Fatalf("报错：%v", err)
		}
		if v.Current() != "公司" {
			t.Errorf("当前执行端 = %q，期望 公司", v.Current())
		}
		endpoint, token, err := v.target()
		if err != nil {
			t.Fatalf("target 报错：%v", err)
		}
		if endpoint != sampleTailcatAddr+":9000" {
			t.Errorf("地址 = %q，期望端口 9000", endpoint)
		}
		// 地址簿没写 token → 退回 --token
		if token != "命令行口令" {
			t.Errorf("口令 = %q，期望回退到命令行口令", token)
		}
	})

	t.Run("地址簿里的 token 优先", func(t *testing.T) {
		v, err := newTailcatViewer(book, "", remoteOptions{host: "书房", relayToken: "命令行口令"})
		if err != nil {
			t.Fatalf("报错：%v", err)
		}
		if _, token, _ := v.target(); token != "书房口令" {
			t.Errorf("口令 = %q，期望地址簿里的口令", token)
		}
	})

	t.Run("--connect tc…", func(t *testing.T) {
		v, err := newTailcatViewer(&config.Config{}, sampleTailcatAddr+":7802", remoteOptions{relayToken: "口令"})
		if err != nil {
			t.Fatalf("报错：%v", err)
		}
		if v.Current() != "" {
			t.Errorf("临时地址不该有名字，得到 %q", v.Current())
		}
		endpoint, token, err := v.target()
		if err != nil {
			t.Fatalf("target 报错：%v", err)
		}
		if endpoint != sampleTailcatAddr+":7802" || token != "口令" {
			t.Errorf("target = (%q, %q)", endpoint, token)
		}
		// 只有临时地址时不给界面列表
		if v.hasBook() {
			t.Error("没有地址簿时不该出现执行端列表")
		}
	})

	t.Run("只有一条时不必写 --host", func(t *testing.T) {
		one := &config.Config{Hosts: []config.HostEntry{{Name: "唯一", Tailcat: sampleTailcatAddr}}}
		v, err := newTailcatViewer(one, "", remoteOptions{})
		if err != nil {
			t.Fatalf("报错：%v", err)
		}
		if v.Current() != "唯一" {
			t.Errorf("当前 = %q，期望 唯一", v.Current())
		}
	})

	t.Run("什么也没给", func(t *testing.T) {
		if _, err := newTailcatViewer(&config.Config{}, "", remoteOptions{}); err == nil {
			t.Error("既没有 --host 也没有 --connect 时应当报错")
		}
	})

	t.Run("--host 不存在", func(t *testing.T) {
		_, err := newTailcatViewer(book, "", remoteOptions{host: "不存在"})
		if err == nil {
			t.Fatal("应当报错")
		}
		// 错误里要能看出有哪些可选项，否则用户还得去翻配置文件
		if want := "书房"; !contains(err.Error(), want) {
			t.Errorf("错误信息里应当列出可选项：%v", err)
		}
	})

	t.Run("--connect 不是 tailcat 地址", func(t *testing.T) {
		if _, err := newTailcatViewer(&config.Config{}, "127.0.0.1:7900", remoteOptions{}); err == nil {
			t.Error("普通 host:port 不该走到 tailcat 这条路径")
		}
	})
}

// 切换执行端必须打断旧连接并清空旧主机的状态（顺序与 relay 那边一致）。
func TestTailcatViewerSwitch(t *testing.T) {
	book := &config.Config{Hosts: []config.HostEntry{
		{Name: "A", Tailcat: sampleTailcatAddr},
		{Name: "B", Tailcat: sampleTailcatAddr, Port: 7802},
	}}
	v, err := newTailcatViewer(book, "", remoteOptions{host: "A"})
	if err != nil {
		t.Fatalf("报错：%v", err)
	}
	fake := &fakeRemote{}
	v.remote = fake
	if err := v.Switch("B"); err != nil {
		t.Fatalf("Switch 报错：%v", err)
	}
	if v.Current() != "B" {
		t.Errorf("当前 = %q，期望 B", v.Current())
	}
	if got, want := fake.calls, []string{"token", "drop", "reset", "retry"}; !equalStrings(got, want) {
		t.Errorf("调用顺序 = %v，期望 %v", got, want)
	}
	if err := v.Switch("不存在"); err == nil {
		t.Error("切到不存在的执行端应当报错")
	}
}

// Executors 只列地址簿（没有自动发现，"在线"恒为 true）。
func TestTailcatViewerExecutors(t *testing.T) {
	book := &config.Config{Hosts: []config.HostEntry{
		{Name: "A", Tailcat: sampleTailcatAddr},
		{Name: "B", Tailcat: sampleTailcatAddr},
	}}
	v, err := newTailcatViewer(book, "", remoteOptions{host: "A"})
	if err != nil {
		t.Fatalf("报错：%v", err)
	}
	refs, err := v.Executors()
	if err != nil {
		t.Fatalf("Executors 报错：%v", err)
	}
	if len(refs) != 2 || refs[0].HostID != "A" || refs[1].HostID != "B" {
		t.Errorf("列表 = %+v", refs)
	}
	for _, ref := range refs {
		if !ref.Online {
			t.Errorf("%s 应当标为在线（tailcat 不做探活）", ref.HostID)
		}
	}
}

// 日志里截短地址，别把 140 字符刷进每一行。
func TestDescribeEndpoint(t *testing.T) {
	got := describeEndpoint(sampleTailcatAddr + ":7801")
	if contains(got, sampleTailcatAddr) {
		t.Errorf("应当截短：%q", got)
	}
	if got == "" {
		t.Error("不该返回空")
	}
	if out := describeEndpoint("garbage"); out != "garbage" {
		t.Errorf("解析失败时原样返回，得到 %q", out)
	}
}

// ---- 小工具 ----

const sampleTailcatAddr = "tcomFwWCCcjS5nKNqAod034nWoJZW0LZqDhhC8U_dKdnDRYQ8uNGFpGQEuAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

type fakeRemote struct{ calls []string }

func (f *fakeRemote) DropConn()        { f.calls = append(f.calls, "drop") }
func (f *fakeRemote) ResetForNewHost() { f.calls = append(f.calls, "reset") }
func (f *fakeRemote) RetryNow()        { f.calls = append(f.calls, "retry") }
func (f *fakeRemote) SetToken(string)  { f.calls = append(f.calls, "token") }

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// 握手被拒只报一次（同一个原因），换一个原因再报。
//
// 为什么重要：连接失败后管理器会不停重连，每轮都会走到这里；不去重的话
// 桌面上会不停弹同一个对话框。
func TestTailcatViewerReportsRejectedOnce(t *testing.T) {
	book := &config.Config{Hosts: []config.HostEntry{{Name: "A", Tailcat: sampleTailcatAddr}}}
	v, err := newTailcatViewer(book, "", remoteOptions{host: "A"})
	if err != nil {
		t.Fatalf("报错：%v", err)
	}
	var got []string
	v.SetOnRejected(func(err error) { got = append(got, err.Error()) })

	v.reportRejected(&handshakeRejected{reason: "token 不正确"})
	v.reportRejected(&handshakeRejected{reason: "token 不正确"})
	v.reportRejected(&handshakeRejected{reason: "协议版本不一致"})
	if len(got) != 2 || got[0] != "token 不正确" || got[1] != "协议版本不一致" {
		t.Errorf("回调 = %v，期望两个不同原因各报一次", got)
	}

	// 没有任何回调时不能崩
	v2, _ := newTailcatViewer(book, "", remoteOptions{host: "A"})
	v2.reportRejected(&handshakeRejected{reason: "x"})
}

// 握手被拒要能被识别成"重试也没用"的那类错误（界面据此弹窗）。
func TestHandshakeRejectedType(t *testing.T) {
	var err error = &handshakeRejected{reason: "执行端拒绝了连接：token 不正确"}
	var rejected *handshakeRejected
	if !errors.As(err, &rejected) {
		t.Fatal("errors.As 没认出 handshakeRejected")
	}
	if rejected.Error() != "执行端拒绝了连接：token 不正确" {
		t.Errorf("Error() = %q", rejected.Error())
	}
}
