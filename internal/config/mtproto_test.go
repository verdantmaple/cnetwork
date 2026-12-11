package config

import (
	"os"
	"strings"
	"testing"
)

// validSecret 是测试用的合法 FakeTLS 密钥：ee + 16 字节 + "example.com"。
const validSecret = "ee" + "00112233445566778899aabbccddeeff" + "6578616d706c652e636f6d"

// TestMTProtoValidate 覆盖 MTProto 段的各种校验结果。
func TestMTProtoValidate(t *testing.T) {
	ch := Channel{ID: "uk", Bind: Match{Ifname: "eth0"}, Port: 29991, Listen: "127.0.0.1"}
	cases := []struct {
		name    string
		mt      MTProto
		wantErr string // 为空表示应当通过
	}{
		{"全零值跳过校验", MTProto{}, ""},
		{"正常启用", MTProto{Enabled: true, Port: 29992, Secret: validSecret, Upstream: "socks5://127.0.0.1:7897", PublicHost: "home.example.net"}, ""},
		{"上游带密码", MTProto{Enabled: true, Port: 29992, Secret: validSecret, Upstream: "socks5://u:p@10.0.0.2:7897"}, ""},
		{"与通道端口冲突", MTProto{Enabled: true, Port: 29991, Secret: validSecret}, "已被通道 uk 使用"},
		{"启用但无端口", MTProto{Enabled: true, Secret: validSecret}, "必须指定端口"},
		{"启用但无密钥", MTProto{Enabled: true, Port: 29992}, "必须有密钥"},
		{"密钥不是 ee 开头", MTProto{Port: 29992, Secret: "dd" + validSecret[2:]}, "密钥格式错误"},
		{"上游不是 socks5", MTProto{Port: 29992, Upstream: "http://127.0.0.1:7897"}, "上游代理格式"},
		{"上游缺端口", MTProto{Port: 29992, Upstream: "socks5://127.0.0.1"}, "上游代理格式"},
		{"对外地址带协议", MTProto{Port: 29992, PublicHost: "https://home.example.net"}, "对外地址"},
		{"监听地址非法", MTProto{Port: 29992, Listen: "localhost"}, "不是合法 IP"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Default()
			cfg.Channels = []Channel{ch}
			cfg.MTProto = tc.mt
			err := cfg.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("应当通过，实际报错: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("应报含 %q 的错误，实际: %v", tc.wantErr, err)
			}
		})
	}
}

// TestMTProtoDefaultsAndDomain 验证默认监听地址和从密钥取域名。
func TestMTProtoDefaultsAndDomain(t *testing.T) {
	cfg := Default()
	cfg.MTProto = MTProto{Enabled: true, Port: 29992, Secret: validSecret}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if cfg.MTProto.Listen != "0.0.0.0" {
		t.Fatalf("默认监听地址应为 0.0.0.0，实际 %q", cfg.MTProto.Listen)
	}
	if got := MTProtoSecretDomain(validSecret); got != "example.com" {
		t.Fatalf("域名解析错误: %q", got)
	}
}

// TestMTProtoOmittedWhenEmpty 验证没配 MTProto 时保存的配置里没有这一段（老配置不被改动）。
func TestMTProtoOmittedWhenEmpty(t *testing.T) {
	path := t.TempDir() + "/c.yaml"
	cfg := Default()
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "mtproto") {
		t.Fatalf("没配 MTProto 时不应写出 mtproto 段:\n%s", raw)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.MTProto != (MTProto{}) {
		t.Fatalf("应为空: %+v", loaded.MTProto)
	}
}
