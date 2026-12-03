package config

import (
	"strings"
	"testing"
)

// 地址簿校验：名字必须唯一、tailcat 地址必须非空。
//
// 为什么在启动时就拦：这两类错误都不可能"跑起来再说" —— 名字重复会让
// --host 指向不确定的一台，地址为空则连一次都不可能成功。
func TestValidateHosts(t *testing.T) {
	cases := []struct {
		name    string
		hosts   []HostEntry
		wantErr string
	}{
		{
			name:  "空地址簿",
			hosts: nil,
		},
		{
			name: "正常",
			hosts: []HostEntry{
				{Name: "书房", Tailcat: "tcAAAA"},
				{Name: "公司", Tailcat: "tcBBBB", Port: 9000, Token: "口令"},
			},
		},
		{
			name:    "没有名字",
			hosts:   []HostEntry{{Tailcat: "tcAAAA"}},
			wantErr: "没有 name",
		},
		{
			name:    "名字重复",
			hosts:   []HostEntry{{Name: "书房", Tailcat: "tcAAAA"}, {Name: "书房", Tailcat: "tcBBBB"}},
			wantErr: "重复",
		},
		{
			name:    "没有地址",
			hosts:   []HostEntry{{Name: "书房"}},
			wantErr: "tailcat 地址",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := Config{Hosts: c.hosts}
			err := cfg.validateHosts()
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("不该报错：%v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("应当报错（包含 %q）", c.wantErr)
			}
			if !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("错误 = %q，期望包含 %q", err.Error(), c.wantErr)
			}
		})
	}
}

func TestHostEntryEndpoint(t *testing.T) {
	if got, want := (HostEntry{Tailcat: "tcAAAA"}).Endpoint(), "tcAAAA:7801"; got != want {
		t.Errorf("默认端口 = %q，期望 %q", got, want)
	}
	if got, want := (HostEntry{Tailcat: "tcAAAA", Port: 9000}).Endpoint(), "tcAAAA:9000"; got != want {
		t.Errorf("指定端口 = %q，期望 %q", got, want)
	}
	// YAML 里多打了空格也应当能用（地址经常是复制粘贴来的）
	if got, want := (HostEntry{Tailcat: " tcAAAA "}).Endpoint(), "tcAAAA:7801"; got != want {
		t.Errorf("尾部空格 = %q，期望 %q", got, want)
	}
}

func TestFindHost(t *testing.T) {
	cfg := Config{Hosts: []HostEntry{{Name: "书房", Tailcat: "tcAAAA"}, {Name: "公司", Tailcat: "tcBBBB"}}}
	if host := cfg.FindHost("公司"); host == nil || host.Tailcat != "tcBBBB" {
		t.Errorf("FindHost(公司) = %+v", host)
	}
	if host := cfg.FindHost(""); host != nil {
		t.Errorf("空名字应当返回 nil，得到 %+v", host)
	}
	if host := cfg.FindHost("不存在"); host != nil {
		t.Errorf("不存在的名字应当返回 nil，得到 %+v", host)
	}
}

// 配置文件里照抄一段 hosts: 应当能读进来（字段名/嵌套结构对得上）。
func TestDecodeHostsYAML(t *testing.T) {
	data := []byte("hosts:\n  - name: 书房\n    tailcat: tcAAAA\n    port: 9000\n    token: 口令\n")
	var cfg Config
	if err := decode("simple-agent.yaml", data, &cfg); err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if len(cfg.Hosts) != 1 {
		t.Fatalf("hosts 条数 = %d，期望 1", len(cfg.Hosts))
	}
	host := cfg.Hosts[0]
	if host.Name != "书房" || host.Tailcat != "tcAAAA" || host.Port != 9000 || host.Token != "口令" {
		t.Errorf("解析结果是 %+v", host)
	}
}
