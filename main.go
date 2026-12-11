// Command wxpay-sim 是一个在本机运行的微信支付 APIv3 模拟器，
// 用来在无法使用真实商户号（例如收款功能被限制）时联调项目的支付模块。
package main

import (
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/puppyhe/wxpay-sim/internal/server"
	"github.com/puppyhe/wxpay-sim/internal/sim"
)

// Version 可以在构建时通过 -ldflags "-X main.Version=1.2.3" 注入。
var Version = "dev"

const defaultAddr = "127.0.0.1:9101"

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))

	args := os.Args[1:]
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve(args)
	case "init":
		err = initProject(args)
	case "version":
		fmt.Println("wxpay-sim", Version)
	case "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "未知命令: %s\n\n", cmd)
		usage()
		err = errors.New("未知命令")
	}
	if err != nil {
		slog.Error("退出", "cmd", cmd, "err", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Printf(`wxpay-sim %s — 微信支付 APIv3 本地模拟器

用法:
  wxpay-sim init  [选项]    生成 data/（平台密钥与一套测试商户）和 config.json
  wxpay-sim serve [选项]    启动模拟器（不带子命令时默认执行 serve）
  wxpay-sim version         显示版本

init 选项:
  -data string        数据目录（默认 data）
  -config string      要生成的配置文件路径（默认 config.json）
  -mchid string       测试商户号，默认随机生成
  -apiv3-key string   测试商户的 APIv3 密钥（32 位），默认随机生成
  -appid string       测试商户的 appid，默认随机生成
  -force              config.json 已存在时覆盖

serve 选项（未写的项取 config.json，再取默认值）:
  -addr string             监听地址（默认 127.0.0.1:9101）
  -config string           配置文件路径（默认自动加载当前目录的 config.json）
  -data string             数据目录（默认 ./data）
  -platform-mode string    应答签名方式: cert（平台证书）| public_key（微信支付公钥）
  -strict-sign             严格验签：未登记证书的商户请求一律拒绝
  -auto-pay                下单后自动模拟支付成功
  -auto-pay-delay int      自动支付延迟（毫秒）
  -public-base-url string  对外基础地址，用于拼接 h5_url 与收银台地址
  -no-persist              不落盘，所有数据只保存在内存中
  -tls-cert string         HTTPS 证书文件（PEM），与 -tls-key 一起使用
  -tls-key string          HTTPS 私钥文件（PEM）
`, Version)
}

// ---------- init ----------

// initProject 生成平台密钥与一套测试商户，并把商户密钥导出到 data/merchants/<商户号>/。
func initProject(args []string) error {
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	dataDir := fs.String("data", "data", "数据目录")
	configPath := fs.String("config", "config.json", "要生成的配置文件路径")
	mchid := fs.String("mchid", "", "测试商户号，默认随机生成")
	apiv3Key := fs.String("apiv3-key", "", "测试商户的 APIv3 密钥（32 位），默认随机生成")
	appid := fs.String("appid", "", "测试商户的 appid，默认随机生成")
	force := fs.Bool("force", false, "config.json 已存在时覆盖")
	fs.Parse(args)

	st, err := sim.New(sim.Options{DataDir: *dataDir})
	if err != nil {
		return err
	}
	defer st.Close()

	// 注意用新的变量名：把 *sim.Error 的 nil 赋给 error 接口变量，接口就不再是 nil 了。
	merchant, gerr := st.GenerateMerchant(sim.GenerateMerchantParams{MchID: *mchid, APIv3Key: *apiv3Key, AppID: *appid})
	if gerr != nil {
		return gerr
	}
	dir := filepath.Join(*dataDir, "merchants", merchant.MchID)
	merchantJSON, _ := json.MarshalIndent(merchant, "", "  ")
	for name, content := range map[string]string{
		"apiclient_key.pem":  merchant.PrivateKeyPEM,
		"apiclient_cert.pem": merchant.CertificatePEM,
		"merchant.json":      string(merchantJSON) + "\n",
	} {
		if err := sim.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			return err
		}
	}

	if _, statErr := os.Stat(*configPath); statErr == nil && !*force {
		fmt.Printf("配置文件 %s 已存在，未覆盖（加 -force 可覆盖）\n", *configPath)
	} else {
		blob, _ := json.MarshalIndent(configFile{
			Addr:     defaultAddr,
			DataDir:  filepath.Clean(*dataDir),
			Settings: map[string]any{"platform_mode": sim.ModeCert, "strict_sign": false},
		}, "", "  ")
		if err := os.WriteFile(*configPath, append(blob, '\n'), 0o644); err != nil {
			return err
		}
		fmt.Printf("已生成配置文件 %s\n", *configPath)
	}

	p := st.Platform()
	fmt.Printf(`
测试商户已生成，密钥文件保存在 %s

  商户号 mchid           %s
  商户 API 证书序列号    %s
  APIv3 密钥             %s
  appid                  %s
  商户私钥               %s
  商户证书               %s

  平台证书序列号         %s
  微信支付公钥 ID        %s

下一步：
  1. 把上面的商户信息配置到你的项目，API 地址指向 http://%s
  2. 启动模拟器: wxpay-sim serve -config %s
  3. 打开控制台: http://%s/mock/
`, dir, merchant.MchID, merchant.SerialNo, merchant.APIv3Key, strings.Join(merchant.AppIDs, ","),
		filepath.Join(dir, "apiclient_key.pem"), filepath.Join(dir, "apiclient_cert.pem"),
		p.CertSerial, p.PublicKeyID, defaultAddr, *configPath, defaultAddr)
	return nil
}

// ---------- serve ----------

// configFile 是 config.json 的结构，未写的项保持默认值。
// settings 节点的字段与控制台「设置」页一致。omitempty 只影响 init 生成配置时的写法，读取时两者等价。
type configFile struct {
	Addr      string           `json:"addr"`
	DataDir   string           `json:"data_dir"`
	NoPersist bool             `json:"no_persist,omitempty"`
	TLSCert   string           `json:"tls_cert,omitempty"`
	TLSKey    string           `json:"tls_key,omitempty"`
	Settings  map[string]any   `json:"settings,omitempty"`
	Merchants []configMerchant `json:"merchants,omitempty"`
}

// configMerchant 是配置文件里登记的已有商户：填入项目正在使用的商户号、APIv3 密钥与商户 API 证书，
// 模拟器就会严格校验该商户的请求签名。
type configMerchant struct {
	MchID           string   `json:"mchid"`
	SerialNo        string   `json:"serial_no,omitempty"`
	CertificatePath string   `json:"certificate_path,omitempty"` // 商户 API 证书 apiclient_cert.pem
	PublicKeyPath   string   `json:"public_key_path,omitempty"`
	APIv3Key        string   `json:"apiv3_key"`
	AppIDs          []string `json:"appids,omitempty"`
	RefundNotifyURL string   `json:"refund_notify_url,omitempty"` // 商户平台上配置的退款回调地址
}

type serveFlags struct {
	addr, config, dataDir, platformMode, publicBaseURL, tlsCert, tlsKey string
	strictSign, autoPay, noPersist                                      bool
	autoPayDelay                                                        int
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	var fl serveFlags
	fs.StringVar(&fl.config, "config", "", "配置文件路径")
	fs.StringVar(&fl.addr, "addr", "", "监听地址")
	fs.StringVar(&fl.dataDir, "data", "", "数据目录")
	fs.StringVar(&fl.platformMode, "platform-mode", "", "应答签名方式: cert 或 public_key")
	fs.BoolVar(&fl.strictSign, "strict-sign", false, "严格验签")
	fs.BoolVar(&fl.autoPay, "auto-pay", false, "下单后自动模拟支付成功")
	fs.IntVar(&fl.autoPayDelay, "auto-pay-delay", 0, "自动支付延迟（毫秒）")
	fs.StringVar(&fl.publicBaseURL, "public-base-url", "", "对外基础地址")
	fs.BoolVar(&fl.noPersist, "no-persist", false, "不落盘")
	fs.StringVar(&fl.tlsCert, "tls-cert", "", "HTTPS 证书文件")
	fs.StringVar(&fl.tlsKey, "tls-key", "", "HTTPS 私钥文件")
	fs.Parse(args)

	// 只把显式写在命令行上的参数当作覆盖项，其余取配置文件，再取默认值。
	explicit := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })

	cfg, err := loadConfig(fl.config)
	if err != nil {
		return err
	}
	settings := map[string]any{}
	for key, value := range cfg.Settings {
		settings[key] = value
	}
	if explicit["platform-mode"] {
		settings["platform_mode"] = fl.platformMode
	}
	if explicit["strict-sign"] {
		settings["strict_sign"] = fl.strictSign
	}
	if explicit["auto-pay"] {
		settings["auto_pay"] = fl.autoPay
	}
	if explicit["auto-pay-delay"] {
		settings["auto_pay_delay_ms"] = fl.autoPayDelay
	}
	if explicit["public-base-url"] {
		settings["public_base_url"] = fl.publicBaseURL
	}
	settingsJSON, err := json.Marshal(settings)
	if err != nil {
		return err
	}

	dataDir := cmp.Or(cfg.DataDir, "data")
	if explicit["data"] {
		dataDir = fl.dataDir
	}
	if explicit["no-persist"] || cfg.NoPersist {
		dataDir = ""
	}
	addr := cmp.Or(cfg.Addr, defaultAddr)
	if explicit["addr"] {
		addr = fl.addr
	}
	tlsCert, tlsKey := cfg.TLSCert, cfg.TLSKey
	if explicit["tls-cert"] {
		tlsCert = fl.tlsCert
	}
	if explicit["tls-key"] {
		tlsKey = fl.tlsKey
	}
	if (tlsCert == "") != (tlsKey == "") {
		return errors.New("tls-cert 与 tls-key 必须同时指定")
	}

	st, err := sim.New(sim.Options{DataDir: dataDir, SettingsJSON: settingsJSON})
	if err != nil {
		return err
	}
	if err := registerConfigMerchants(st, cfg.Merchants); err != nil {
		st.Close()
		return err
	}
	srv := server.New(st, Version)
	defer srv.Close()

	scheme, host := "http", addr
	if tlsCert != "" {
		scheme = "https"
	}
	if h, _, err := net.SplitHostPort(addr); err == nil && h == "" {
		host = "127.0.0.1:" + port(addr)
	}
	base := scheme + "://" + host
	stSettings := st.Settings()
	dataLabel := dataDir
	if dataLabel == "" {
		dataLabel = "（不落盘，仅内存）"
	}
	fmt.Printf("wxpay-sim %s 已启动\n\n", Version)
	fmt.Printf("  微信支付 API 地址   %s   （替代 https://api.mch.weixin.qq.com）\n", base)
	fmt.Printf("  控制台              %s/mock/\n", base)
	fmt.Printf("  应答签名方式        %s\n", modeLabel(stSettings.PlatformMode))
	fmt.Printf("  商户请求验签        %s\n", signLabel(stSettings.StrictSign))
	fmt.Printf("  数据目录            %s\n\n", dataLabel)
	if listensBeyondLocal(addr) {
		fmt.Printf("  警告：监听地址 %s 接受来自其它机器的连接，而控制 API 没有鉴权。\n", addr)
		fmt.Printf("        能访问这个端口的任何人都可以读取商户的 APIv3 密钥与测试商户私钥，模拟支付、修改设置。\n")
		fmt.Printf("        请只在可信的网络里这样运行，不要把它暴露到公网。\n\n")
	}

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	httpSrv := &http.Server{Addr: addr, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	serveErr := make(chan error, 1)
	go func() {
		if tlsCert != "" {
			httpSrv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
			serveErr <- httpSrv.ServeTLS(listener, tlsCert, tlsKey)
			return
		}
		serveErr <- httpSrv.Serve(listener)
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	select {
	case err := <-serveErr:
		return err
	case sig := <-stop:
		fmt.Printf("\n收到 %s，正在停止…\n", sig)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(ctx); err != nil {
		return err
	}
	return nil
}

// port 取出监听地址里的端口部分。
func port(addr string) string {
	_, p, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return p
}

// listensBeyondLocal 报告监听地址是否会接受本机以外的连接：主机名为空、0.0.0.0 或 :: 时监听全部网卡，
// 其余情况只有回环地址与 localhost 算本机。控制 API 没有鉴权，监听这些地址时要提醒使用者。
func listensBeyondLocal(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return !ip.IsLoopback()
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return host != "localhost" && !strings.HasSuffix(host, ".localhost")
}

// loadConfig 读取配置文件。没有指定路径时自动加载当前目录的 config.json。
func loadConfig(path string) (configFile, error) {
	var cfg configFile
	if path == "" {
		if _, err := os.Stat("config.json"); err != nil {
			return cfg, nil
		}
		path = "config.json"
	}
	blob, err := os.ReadFile(path)
	if err != nil {
		return cfg, fmt.Errorf("读取配置文件失败: %w", err)
	}
	if err := json.Unmarshal(blob, &cfg); err != nil {
		return cfg, fmt.Errorf("解析配置文件 %s 失败: %w", path, err)
	}
	return cfg, nil
}

// registerConfigMerchants 登记配置文件里的商户，证书内容在启动时读入。
func registerConfigMerchants(st *sim.Store, list []configMerchant) error {
	for _, cm := range list {
		var publicKey strings.Builder
		for _, path := range []string{cm.CertificatePath, cm.PublicKeyPath} {
			if path == "" {
				continue
			}
			blob, err := os.ReadFile(path)
			if err != nil {
				return fmt.Errorf("读取商户 %s 的证书 %s 失败: %w", cm.MchID, path, err)
			}
			publicKey.Write(blob)
		}
		if _, err := st.UpsertMerchant(sim.MerchantParams{
			MchID:           cm.MchID,
			SerialNo:        cm.SerialNo,
			APIv3Key:        cm.APIv3Key,
			AppIDs:          cm.AppIDs,
			PublicKey:       publicKey.String(),
			RefundNotifyURL: cm.RefundNotifyURL,
		}); err != nil {
			return fmt.Errorf("登记商户 %s 失败: %w", cm.MchID, err)
		}
	}
	return nil
}

func modeLabel(mode string) string {
	if mode == sim.ModePublicKey {
		return "微信支付公钥模式"
	}
	return "平台证书模式"
}

func signLabel(strict bool) string {
	if strict {
		return "严格验签"
	}
	return "宽松验签（未登记证书的商户跳过验签）"
}
