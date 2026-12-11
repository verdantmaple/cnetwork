// cnet-receiver 是运行在 Ubuntu 服务器上的接收端：实时获取 cnetwork 的公网入口地址，
// 让服务器上的程序在 cnetwork 换 IP 后自动切过去。
//
// 它做三件事（后两件可选）：
//  1. 订阅地址服务器（cnet-addressd）推送的 cnetwork 地址，变化时写地址文件
//     （默认 /var/lib/cnet-receiver/current.json）；
//  2. forward：在本机开一个固定转发端口（如 127.0.0.1:29991），原样转发到 cnetwork 当前地址，
//     服务器上的程序把代理固定写成这个端口，IP 变了什么都不用改；
//  3. report：顺便把本服务器的公网 IP 上报进 cnetwork 的访问白名单，否则这台服务器连不上 cnetwork；
//  4. onChange：地址变化时执行一个命令（比如改某个程序的配置再重启它）。
//
// 用法：
//
//	cnet-receiver -config /etc/cnet-receiver/receiver.json
//	cnet-receiver -config ... -check     只检查配置并订阅一次，打印当前地址后退出
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	// 内嵌时区数据：写进地址文件的时间固定用北京时间，不依赖服务器装没装 tzdata、系统时区是什么。
	_ "time/tzdata"

	"cnetwork/internal/clientreport"
	"cnetwork/internal/hubclient"
)

func main() {
	if err := run(); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

// check 只订阅一次：拿到第一份地址快照就打印并返回，用来检查配置、证书和密钥是否正确。
func check(cfg Config) error {
	client, err := hubclient.NewClient(cfg.CertificateFile, 0)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	errDone := errors.New("done")
	url := hubclient.EndpointURL(cfg.Server, cfg.Endpoint, "/events")
	err = hubclient.Stream(ctx, client, url, cfg.ReadToken, func(event string, data []byte) error {
		if event != "snapshot" {
			return nil
		}
		var snap snapshot
		if err := json.Unmarshal(data, &snap); err != nil {
			return err
		}
		usable, err := validate(snap, cfg)
		if err != nil {
			return err
		}
		if usable {
			fmt.Printf("订阅正常：cnetwork 当前地址 %s:%d（版本 %d，在线）\n", snap.IP, snap.Port, snap.Version)
		} else {
			fmt.Printf("订阅正常，但 cnetwork 当前离线（最后地址 %s:%d）\n", snap.IP, snap.Port)
		}
		return errDone
	})
	if !errors.Is(err, errDone) {
		return fmt.Errorf("订阅失败: %w", err)
	}
	if cfg.Report != nil {
		rclient, err := hubclient.NewClient(cfg.CertificateFile, 10*time.Second)
		if err != nil {
			return err
		}
		st, err := clientreport.ReportOnce(context.Background(), rclient, cfg.ClientReportConfig())
		if err != nil {
			return fmt.Errorf("本机 IP 上报失败: %s", clientreport.Describe(err))
		}
		fmt.Printf("本机 IP 上报正常：设备 %s，服务器看到的出口 IP 是 %s\n", st.Device, st.IP)
	}
	return nil
}

func run() error {
	cfgPath := flag.String("config", "/etc/cnet-receiver/receiver.json", "配置文件路径")
	checkOnly := flag.Bool("check", false, "只检查配置：订阅一次、上报一次，打印结果后退出")
	flag.Parse()

	cfg, err := LoadConfig(*cfgPath)
	if err != nil {
		return err
	}
	if *checkOnly {
		return check(cfg)
	}

	// Ctrl+C 或 systemd 停止服务（SIGTERM）时正常退出。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var forward *Forwarder
	if cfg.Forward != nil {
		forward, err = NewForwarder(cfg.Forward.Listen)
		if err != nil {
			return fmt.Errorf("转发端口 %s 监听失败: %w", cfg.Forward.Listen, err)
		}
		// 填了代理账号就由接收端代为认证，本机程序连这个端口不用带账号密码。日志里不打印密码。
		if cfg.Forward.HasAuth() {
			forward.SetProxyAuth(cfg.Forward.Username, cfg.Forward.Password)
		}
		go forward.Serve()
		defer forward.Close()
		if cfg.Forward.HasAuth() {
			log.Printf("本机转发端口：%s → cnetwork 当前地址（已内置代理账号 %s，本机程序不用填账号密码）", cfg.Forward.Listen, cfg.Forward.Username)
		} else {
			log.Printf("本机转发端口：%s → cnetwork 当前地址（纯转发，本机程序自己填代理账号密码）", cfg.Forward.Listen)
		}
	}

	// 本机 IP 上报（可选），与地址订阅并行运行。
	var wg sync.WaitGroup
	if cfg.Report != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := clientreport.Run(ctx, cfg.ClientReportConfig(), nil); err != nil {
				log.Printf("本机 IP 上报无法启动: %v", err)
			}
		}()
	}

	syncer := NewSyncer(cfg, forward)
	log.Printf("cnet-receiver 已启动：服务器 %s，入口 %s，地址文件 %s", cfg.Server, cfg.Endpoint, cfg.StateFile)
	err = syncer.Run(ctx)
	stop()
	wg.Wait()
	if err != nil {
		return err
	}
	log.Print("cnet-receiver 已停止")
	return nil
}
