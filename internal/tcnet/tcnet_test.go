package tcnet

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tailscale/tailcat"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
)

// 一个真实的 tailcat 地址（README 里的示例，带 PSK 的完整形态）。
const sampleAddr = "tcomFwWCCcjS5nKNqAod034nWoJZW0LZqDhhC8U_dKdnDRYQ8uNGFpGQEuAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

func TestIsAddr(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{sampleAddr, true},
		{sampleAddr + ":7801", true},
		{"tc" + strings.Repeat("A", 60), true},
		{"", false},
		{"tc", false},
		{"127.0.0.1:7801", false},
		{"relay.example.com:7900", false},
		{"tcsomething.example.com", false},
		{"192.168.1.2:7801", false},
		{"tc" + strings.Repeat("A", 60) + ".example.com", false},
	}
	for _, c := range cases {
		if got := IsAddr(c.in); got != c.want {
			t.Errorf("IsAddr(%q) = %v，期望 %v", c.in, got, c.want)
		}
	}
}

func TestEndpoint(t *testing.T) {
	got, err := Endpoint(sampleAddr)
	if err != nil {
		t.Fatalf("Endpoint(地址) 报错：%v", err)
	}
	if want := net.JoinHostPort(sampleAddr, "7801"); got != want {
		t.Errorf("Endpoint = %q，期望 %q", got, want)
	}

	got, err = Endpoint(sampleAddr + ":9999")
	if err != nil {
		t.Fatalf("Endpoint(地址:端口) 报错：%v", err)
	}
	if want := net.JoinHostPort(sampleAddr, "9999"); got != want {
		t.Errorf("Endpoint = %q，期望 %q", got, want)
	}

	for _, bad := range []string{"", "127.0.0.1:7801", "relay.example.com:7900", sampleAddr + ":0", sampleAddr + ":70000", sampleAddr + ":abc"} {
		if _, err := Endpoint(bad); err == nil {
			t.Errorf("Endpoint(%q) 应当报错", bad)
		}
	}
}

func TestSplitEndpoint(t *testing.T) {
	addr, port, err := SplitEndpoint(sampleAddr + ":7802")
	if err != nil {
		t.Fatalf("SplitEndpoint 报错：%v", err)
	}
	if addr != sampleAddr || port != 7802 {
		t.Errorf("SplitEndpoint = (%q, %d)，期望 (%q, 7802)", addr, port, sampleAddr)
	}
	if _, _, err := SplitEndpoint("127.0.0.1:7801"); err == nil {
		t.Error("非 tailcat 地址应当报错")
	}
}

func TestKeyPath(t *testing.T) {
	if got := keyPath("", "default"); got != "" {
		t.Errorf("空目录应当不持久化，得到 %q", got)
	}
	// 只断言"目录 + 文件名"与扩展名：分隔符在 Windows 上是反斜杠，
	// 写死正斜杠会让测试只在 Linux 上过。
	got := keyPath(filepath.Join("data", "tailcat"), "")
	if filepath.Base(got) != "default.private.json" {
		t.Errorf("空名字应当用 default，得到 %q", got)
	}
	if filepath.Dir(got) != filepath.Join("data", "tailcat") {
		t.Errorf("目录不对：%q", got)
	}
}

// PersistedAddress 必须能**不联网**算出与执行端完全一致的地址字符串。
//
// 这条测试盯的是"地址到底固定不固定"：同一个密钥文件，任何时候、任何进程算
// 出来的都必须是同一串（否则 user 记下的地址下次就"变了"，虽然实际还能连）。
func TestPersistedAddressMatchesServerForm(t *testing.T) {
	dir := t.TempDir()

	// 还没生成密钥
	if _, err := PersistedAddress(dir, "default"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("没有密钥时应当返回 os.ErrNotExist，得到 %v", err)
	}

	// 区域还没固定（首次启动没联网时会出现）：明确报错，而不是返回一个假地址
	priv := tailcat.NewPrivateKey()
	if err := writeKey(keyPath(dir, "default"), priv); err != nil {
		t.Fatal(err)
	}
	if _, err := PersistedAddress(dir, "default"); err == nil {
		t.Fatal("区域未固定时应当报错")
	}

	// 固定区域之后：算出来的就是服务器会打印的那串（自包含形式）
	priv.Public.Region = []*tailcfg.DERPRegion{{
		RegionID:   999,
		RegionCode: "tst",
		Nodes:      []*tailcfg.DERPNode{{Name: "t1", HostName: "derp.example.com"}},
	}}
	priv.Public.RegionID = 0
	if err := writeKey(keyPath(dir, "default"), priv); err != nil {
		t.Fatal(err)
	}
	got, err := PersistedAddress(dir, "default")
	if err != nil {
		t.Fatalf("报错：%v", err)
	}
	if want := string(priv.Public.Addr()); got != want {
		t.Errorf("地址不一致：\n得到 %q\n期望 %q", got, want)
	}
	// 再读一次仍然一样（不依赖时间/网络）
	again, err := PersistedAddress(dir, "default")
	if err != nil || again != got {
		t.Errorf("两次读取不一致：%q vs %q（%v）", got, again, err)
	}
}

// 手写密钥（自建 derper）常常没有 RegionID：补成固定值，而不是启动失败。
//
// tailcat 会直接拒绝 RegionID=0 的区域（missing RegionID in {...}），
// 而区域号是地址的一部分，所以补的值必须**恒定**。
func TestNormalizeRegion(t *testing.T) {
	t.Run("全缺", func(t *testing.T) {
		reg := &tailcfg.DERPRegion{Nodes: []*tailcfg.DERPNode{{HostName: "derp.example.com", DERPPort: 8443}}}
		got := normalizeRegion(reg)
		if got.RegionID != fallbackRegionID {
			t.Errorf("RegionID = %d，期望 %d", got.RegionID, fallbackRegionID)
		}
		if got.Nodes[0].RegionID != fallbackRegionID {
			t.Errorf("节点 RegionID = %d，期望 %d", got.Nodes[0].RegionID, fallbackRegionID)
		}
		// 不能改调用方的对象（密钥文件里的值保持原样，下次还走同一条归一化）
		if reg.RegionID != 0 || reg.Nodes[0].RegionID != 0 {
			t.Errorf("原对象被改动了：%+v", reg)
		}
		// 两次归一化结果一致（地址才稳定）
		if again := normalizeRegion(reg); string(again.Nodes[0].HostName) != string(got.Nodes[0].HostName) || again.RegionID != got.RegionID {
			t.Errorf("两次归一化不一致")
		}
	})

	t.Run("完整就不动", func(t *testing.T) {
		reg := &tailcfg.DERPRegion{RegionID: 304, Nodes: []*tailcfg.DERPNode{{RegionID: 304, HostName: "tc304a.ipn.dev"}}}
		if got := normalizeRegion(reg); got != reg {
			t.Errorf("已经完整的区域不该被复制/修改")
		}
	})

	t.Run("只补缺的", func(t *testing.T) {
		reg := &tailcfg.DERPRegion{RegionID: 7, Nodes: []*tailcfg.DERPNode{{HostName: "a"}, {RegionID: 9, HostName: "b"}}}
		got := normalizeRegion(reg)
		if got.Nodes[0].RegionID != 7 {
			t.Errorf("缺 RegionID 的节点 = %d，期望 7", got.Nodes[0].RegionID)
		}
		if got.Nodes[1].RegionID != 9 {
			t.Errorf("已有的 RegionID 被覆盖：%d", got.Nodes[1].RegionID)
		}
	})

	t.Run("nil", func(t *testing.T) {
		if normalizeRegion(nil) != nil {
			t.Error("nil 应当返回 nil")
		}
	})
}

// 路径判定：直连 / 中转 / 未知三种都要能正确翻译，且不依赖具体 tailscale 版本
// 填了哪些字段（TSMP ping 就不填 Endpoint 和 DERPRegionCode）。
func TestPathFromPing(t *testing.T) {
	cases := []struct {
		name string
		res  *ipnstate.PingResult
		want Path
	}{
		{
			name: "打洞成功",
			res:  &ipnstate.PingResult{Endpoint: "203.0.113.7:41641", LatencySeconds: 0.012},
			want: Path{Kind: "direct", Endpoint: "203.0.113.7:41641", RTT: 12 * time.Millisecond},
		},
		{
			name: "经 DERP",
			res:  &ipnstate.PingResult{DERPRegionCode: "tok", DERPRegionID: 304, LatencySeconds: 0.045},
			want: Path{Kind: "derp", Region: "tok", RTT: 45 * time.Millisecond},
		},
		{
			name: "只有区域号",
			res:  &ipnstate.PingResult{DERPRegionID: 900},
			want: Path{Kind: "derp", Region: "900"},
		},
		{
			name: "两个都没填",
			res:  &ipnstate.PingResult{},
			want: Path{Kind: "unknown"},
		},
		{
			name: "nil",
			res:  nil,
			want: Path{Kind: "unknown"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := pathFromPing(c.res)
			if got != c.want {
				t.Errorf("pathFromPing = %+v，期望 %+v", got, c.want)
			}
		})
	}
}
