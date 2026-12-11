// cnet-addressd is a standalone authenticated public-address directory.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"cnetwork/internal/addresshub"
)

func main() {
	if err := run(); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}
func run() error {
	cfgPath := flag.String("config", "/etc/cnet-addressd/server.json", "configuration file")
	initDir := flag.String("init", "", "initialize certificates and configuration in this directory, then exit")
	// -public-ip 没有默认值：每台服务器的公网 IP 都不同，初始化时必须显式传入。
	// 留空时 addresshub.Initialize 会报 "public-ip must be IPv4" 并退出，不会生成错误的证书。
	publicIP := flag.String("public-ip", "", "server public IPv4 for the certificate SAN (required with -init)")
	listen := flag.String("listen", "0.0.0.0:58119", "API listen address (initialization only)")
	state := flag.String("state", "/var/lib/cnet-addressd/state.json", "state path (initialization only)")
	port := flag.Int("proxy-port", 29991, "published proxy port (initialization only)")
	setIP := flag.String("set-ip", "", "manually publish a public IPv4 through the local admin socket")
	status := flag.Bool("status", false, "query current address through the local admin socket")
	history := flag.Bool("history", false, "query IP change history through the local admin socket")
	// 访问白名单管理命令（都走本机 admin.sock，需要 sudo）。详见 deploy/addresshub/README.md。
	show := flag.Bool("show", false, "show a readable overview: cnetwork's current address, devices and their IPs, manual entries")
	access := flag.Bool("access", false, "show allowlist devices, manual entries and the effective allowlist (JSON)")
	deviceAdd := flag.String("device-add", "", "register a client device and print its token once")
	deviceRemove := flag.String("device-remove", "", "remove a client device; its token stops working immediately")
	deviceIPRemove := flag.String("device-ip-remove", "", "remove a device IP from the allowlist now instead of waiting for it to expire")
	allowAdd := flag.String("allow-add", "", "add a manual allowlist entry (IP or CIDR)")
	allowRemove := flag.String("allow-remove", "", "remove a manual allowlist entry (IP or CIDR)")
	note := flag.String("note", "", "note for -allow-add, e.g. office")
	flag.Parse()
	setIPRequested := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "set-ip" {
			setIPRequested = true
		}
	})
	commands := 0
	for _, requested := range []bool{setIPRequested, *status, *history, *initDir != "", *show, *access, *deviceAdd != "", *deviceRemove != "", *deviceIPRemove != "", *allowAdd != "", *allowRemove != ""} {
		if requested {
			commands++
		}
	}
	if commands > 1 {
		return fmt.Errorf("use only one of -init, -set-ip, -status, -history, -show, -access, -device-add, -device-remove, -device-ip-remove, -allow-add or -allow-remove")
	}
	if *note != "" && *allowAdd == "" {
		return fmt.Errorf("-note is only valid with -allow-add")
	}
	if *initDir != "" {
		fp, err := addresshub.Initialize(*initDir, *publicIP, *listen, *state, *port)
		if err != nil {
			return err
		}
		fmt.Printf("Initialized %s (tokens are stored only in server.json).\nCertificate SHA-256: %s\n", *initDir, fp)
		return nil
	}
	cfg, err := addresshub.LoadConfig(*cfgPath)
	if err != nil {
		return err
	}
	if setIPRequested {
		return adminCommand(cfg, http.MethodPost, "/ip", map[string]string{"ip": *setIP})
	}
	if *status {
		return adminCommand(cfg, http.MethodGet, "/status", nil)
	}
	if *history {
		return adminCommand(cfg, http.MethodGet, "/history", nil)
	}
	if *show {
		return showOverview(cfg)
	}
	if *access {
		return adminCommand(cfg, http.MethodGet, "/access", nil)
	}
	if *deviceIPRemove != "" {
		return adminCommand(cfg, http.MethodPost, "/devices/ip/remove", map[string]string{"ip": *deviceIPRemove})
	}
	if *deviceAdd != "" {
		if err := adminCommand(cfg, http.MethodPost, "/devices", map[string]string{"name": *deviceAdd}); err != nil {
			return err
		}
		// 令牌只显示这一次，提醒管理员立刻保存到使用端配置里。
		fmt.Println("Save deviceToken into the client's config now; it cannot be shown again.")
		return nil
	}
	if *deviceRemove != "" {
		return adminCommand(cfg, http.MethodPost, "/devices/remove", map[string]string{"name": *deviceRemove})
	}
	if *allowAdd != "" {
		return adminCommand(cfg, http.MethodPost, "/allow", map[string]string{"cidr": *allowAdd, "note": *note})
	}
	if *allowRemove != "" {
		return adminCommand(cfg, http.MethodPost, "/allow/remove", map[string]string{"cidr": *allowRemove})
	}
	hub, err := addresshub.New(cfg)
	if err != nil {
		return err
	}
	cert, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	srv := &http.Server{Handler: hub, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 20 * time.Second, MaxHeaderBytes: 8192, Protocols: protocols,
		TLSConfig:   &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}, NextProtos: []string{"http/1.1"}},
		BaseContext: func(net.Listener) context.Context { return ctx },
		// Invalid TLS handshakes must not become an unbounded log amplification path.
		ErrorLog: log.New(io.Discard, "", 0),
	}
	ln, err := net.Listen("tcp4", cfg.Listen)
	if err != nil {
		return err
	}
	defer ln.Close()
	adminLn, err := hub.ListenAdmin()
	if err != nil {
		return err
	}
	defer adminLn.Close()
	adminSrv := &http.Server{Handler: hub.AdminHandler(), ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, IdleTimeout: 5 * time.Second, MaxHeaderBytes: 8192}
	defer adminSrv.Close()
	// 定时清理过期的设备 IP（访问白名单），随服务退出而停止。
	sweeperStop := make(chan struct{})
	defer close(sweeperStop)
	go hub.RunAccessSweeper(sweeperStop)
	done := make(chan error, 2)
	go func() { done <- adminSrv.Serve(adminLn) }()
	go func() { done <- srv.ServeTLS(addresshub.LimitListener(ln, 128), "", "") }()
	log.Printf("cnet-addressd serving HTTPS on %s, endpoint=%s, proxyPort=%d", cfg.Listen, cfg.Endpoint, cfg.ProxyPort)
	select {
	case err = <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if err = srv.Shutdown(shutdown); err != nil {
			_ = srv.Close()
			return err
		}
		return nil
	}
}
