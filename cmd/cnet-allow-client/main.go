// cnet-allow-client 是使用端的 IP 上报程序（Windows / Ubuntu 通用）。
//
// 它每隔几秒（默认 3 秒）用本设备的令牌请求一次地址服务器，服务器把这次连接的来源 IP
// 记为本设备当前的公网 IP，加进 cnetwork 的访问白名单。只有在白名单里的 IP 才能连接 cnetwork。
//
// 用法：
//
//	cnet-allow-client                         使用程序旁的 allow-client.json 运行
//	cnet-allow-client -config 路径            指定配置文件
//	cnet-allow-client -once                   只上报一次并打印结果，用来检查配置
//	cnet-allow-client -log 路径               日志写到文件（Windows 计划任务后台运行时用）
//
// 注意：本机访问地址服务器必须直连，不能走 Clash 等代理，否则服务器看到的是代理的 IP。
// 程序自身已不使用系统代理设置；但 Clash 的 TUN 模式会接管所有流量，需要在 Clash 规则里
// 给地址服务器的 IP 加 DIRECT 规则（如果你用脚本自动维护 Clash 配置，记得在脚本里加上）。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"cnetwork/internal/clientreport"
	"cnetwork/internal/hubclient"
)

// configFileName 是默认配置文件名，放在程序旁边。
const configFileName = "allow-client.json"

// maxLogBytes 是日志文件的大小上限。超过后启动时清空重写，防止长期运行把磁盘写满。
const maxLogBytes = 2 << 20

func main() {
	if err := run(); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

// defaultConfigPath 返回程序所在目录下的 allow-client.json。
// 拿不到程序路径时退回当前目录。
func defaultConfigPath() string {
	exe, err := os.Executable()
	if err != nil {
		return configFileName
	}
	return filepath.Join(filepath.Dir(exe), configFileName)
}

// loadConfig 读取并校验配置文件。
//
// 文件只能包含一个 JSON 对象，不允许未知字段（写错字段名会直接报错，而不是被悄悄忽略）。
// certificateFile 是相对路径时，按配置文件所在目录展开。
func loadConfig(path string) (clientreport.Config, error) {
	var cfg clientreport.Config
	f, err := os.Open(path)
	if err != nil {
		return cfg, fmt.Errorf("打开配置文件 %s 失败: %w", path, err)
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, 16384))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("配置文件 %s 格式错误: %w", path, err)
	}
	if dec.Decode(new(any)) != io.EOF {
		return cfg, fmt.Errorf("配置文件 %s 只能包含一个 JSON 对象", path)
	}
	if cfg.CertificateFile != "" && !filepath.IsAbs(cfg.CertificateFile) {
		cfg.CertificateFile = filepath.Join(filepath.Dir(path), cfg.CertificateFile)
	}
	if err := cfg.Validate(); err != nil {
		return cfg, fmt.Errorf("配置文件 %s 有误: %w", path, err)
	}
	return cfg, nil
}

// openLog 把日志重定向到文件。文件超过 2MB 时清空重来（个人使用，不需要轮转保留旧日志）。
func openLog(path string) error {
	if st, err := os.Stat(path); err == nil && st.Size() > maxLogBytes {
		_ = os.Remove(path)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("打开日志文件 %s 失败: %w", path, err)
	}
	log.SetOutput(f)
	return nil
}

func run() error {
	cfgPath := flag.String("config", defaultConfigPath(), "配置文件路径")
	once := flag.Bool("once", false, "只上报一次并打印结果，然后退出")
	logPath := flag.String("log", "", "日志文件路径；留空输出到标准错误")
	flag.Parse()

	if *logPath != "" {
		if err := openLog(*logPath); err != nil {
			return err
		}
	}
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		return err
	}

	// -once：检查配置用，结果直接打印到标准输出。
	if *once {
		client, err := hubclient.NewClient(cfg.CertificateFile, 10*time.Second)
		if err != nil {
			return err
		}
		st, err := clientreport.ReportOnce(context.Background(), client, cfg)
		if err != nil {
			return fmt.Errorf("上报失败: %s", clientreport.Describe(err))
		}
		fmt.Printf("上报成功：设备 %s，服务器看到的出口 IP 是 %s\n", st.Device, st.IP)
		return nil
	}

	// Ctrl+C 或 systemd 停止服务（SIGTERM）时正常退出。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Printf("cnet-allow-client 已启动：服务器 %s，入口 %s，每 %d 秒上报一次", cfg.Server, cfg.Endpoint, cfg.IntervalSeconds)
	err = clientreport.Run(ctx, cfg, nil)
	if err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	log.Print("cnet-allow-client 已停止")
	return nil
}
