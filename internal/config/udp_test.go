package config

import (
	"path/filepath"
	"testing"
)

func TestUDPAdvertiseIPSaveAndReload(t *testing.T) {
	for _, address := range []string{"198.51.100.10", "proxy.example.com"} {
		t.Run(address, func(t *testing.T) {
			c := Config{Channels: []Channel{{ID: "phone", Bind: Match{Ifname: "usb"}, Listen: "127.0.0.1", Port: 31234, UDPAdvertiseIP: address}}}
			if err := c.Validate(); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := c.Save(path); err != nil {
				t.Fatal(err)
			}
			loaded, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if loaded.Channels[0].UDPAdvertiseIP != address || loaded.Channels[0].Port != 31234 {
				t.Fatal("落盘后丢失映射配置")
			}
		})
	}
}

func TestUDPAdvertiseIPValidation(t *testing.T) {
	for _, ip := range []string{"", "198.51.100.10", "2001:db8::10", "proxy.example", "proxy.example.com."} {
		c := Config{Channels: []Channel{{ID: "test", Bind: Match{Ifname: "usb"}, Listen: "127.0.0.1", Port: 19876, UDPAdvertiseIP: ip}}}
		if err := c.Validate(); err != nil {
			t.Fatalf("合法地址 %q: %v", ip, err)
		}
	}
	for _, ip := range []string{"0.0.0.0", "::", "224.0.0.1", "ff02::1", "255.255.255.255", "https://proxy.example", "proxy.example:29991", "198.51.100.10:29991"} {
		c := Config{Channels: []Channel{{ID: "test", Bind: Match{Ifname: "usb"}, Listen: "127.0.0.1", Port: 19876, UDPAdvertiseIP: ip}}}
		if err := c.Validate(); err == nil {
			t.Fatalf("错误接受 %q", ip)
		}
	}
}
