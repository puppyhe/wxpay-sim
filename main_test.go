package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/puppyhe/wxpay-sim/internal/sim"
)

// runInDir 切换到临时目录执行 f：init 会在这里生成 data/ 与 config.json。
func runInDir(t *testing.T, f func()) {
	t.Helper()
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(old) })
	f()
}

// 测试用的假数据。appid 故意不写成「wx + 16 位十六进制」：那是真实微信 appid 的格式，
// 放进公开仓库会被 GitHub 的密钥扫描当成泄露的密钥报警。
const (
	initMchID    = "1900000109"
	initAppID    = "wx-test-appid"
	initAPIv3Key = "0123456789abcdef0123456789abcdef"
)

func runInit(t *testing.T, args ...string) {
	t.Helper()
	if err := initProject(args); err != nil {
		t.Fatalf("init (%v) 不应失败: %v", args, err)
	}
}

// init 成功时必须返回 nil。这里曾经把 *sim.Error 的 nil 赋给 error 接口变量，
// 接口不再是 nil，init 明明成功了却以退出码 1 结束。
func TestInitProject(t *testing.T) {
	runInDir(t, func() {
		runInit(t, "-mchid", initMchID, "-appid", initAppID, "-apiv3-key", initAPIv3Key)

		dir := filepath.Join("data", "merchants", initMchID)
		keyPEM, err := os.ReadFile(filepath.Join(dir, "apiclient_key.pem"))
		if err != nil {
			t.Fatalf("没有导出商户私钥: %v", err)
		}
		if _, err := sim.ParsePrivateKeyPEM(keyPEM); err != nil {
			t.Fatalf("导出的商户私钥无法解析: %v", err)
		}
		certPEM, err := os.ReadFile(filepath.Join(dir, "apiclient_cert.pem"))
		if err != nil || !strings.Contains(string(certPEM), "BEGIN CERTIFICATE") {
			t.Fatalf("没有导出商户证书: %v %q", err, certPEM)
		}
		blob, err := os.ReadFile(filepath.Join(dir, "merchant.json"))
		if err != nil {
			t.Fatalf("没有导出 merchant.json: %v", err)
		}
		var exported sim.Merchant
		if err := json.Unmarshal(blob, &exported); err != nil {
			t.Fatalf("merchant.json 无法解析: %v", err)
		}
		if exported.MchID != initMchID || len(exported.AppIDs) != 1 || exported.AppIDs[0] != initAppID ||
			exported.APIv3Key != initAPIv3Key || exported.SerialNo == "" || !exported.Generated {
			t.Fatalf("导出的商户信息不正确: %+v", exported)
		}
		for _, name := range []string{"platform.json", "state.json"} {
			if _, err := os.Stat(filepath.Join("data", name)); err != nil {
				t.Errorf("init 应生成 data/%s: %v", name, err)
			}
		}
		configBefore := string(mustRead(t, "config.json"))
		var cfg configFile
		if err := json.Unmarshal([]byte(configBefore), &cfg); err != nil || cfg.Addr != defaultAddr || cfg.DataDir != "data" {
			t.Fatalf("config.json 不正确: %v %s", err, configBefore)
		}

		// 同一个商户号不能重复生成；config.json 已存在时不覆盖。
		if err := initProject([]string{"-mchid", initMchID}); err == nil {
			t.Fatal("重复生成同一商户应失败")
		}
		runInit(t) // 不指定商户号时随机生成一个新的
		if configAfter := string(mustRead(t, "config.json")); configAfter != configBefore {
			t.Fatalf("再次 init 不应改写 config.json:\n%s\n%s", configBefore, configAfter)
		}

		// serve 启动时从同一个数据目录读回这两个商户。
		st, err := sim.New(sim.Options{DataDir: "data"})
		if err != nil {
			t.Fatalf("加载数据目录失败: %v", err)
		}
		defer st.Close()
		if m, merr := st.GetMerchant(initMchID); merr != nil || !m.CanVerify() || m.APIv3Key != initAPIv3Key {
			t.Fatalf("重启后应能读回测试商户: %v %+v", merr, m)
		}
		if list := st.ListMerchants(); len(list) != 2 {
			t.Fatalf("再次 init 后应有 2 个商户: %+v", list)
		}
	})
}

// config.json 里登记的已有商户：启动时读入证书文件，登记后可以校验请求签名。
func TestConfigMerchants(t *testing.T) {
	runInDir(t, func() {
		runInit(t, "-mchid", initMchID, "-appid", initAppID, "-apiv3-key", initAPIv3Key)
		// 项目沿用自己的商户号时，证书用文件路径指定，其余信息直接写在配置里。
		blob, _ := json.Marshal(configFile{
			Addr:     "127.0.0.1:19291",
			DataDir:  "data",
			Settings: map[string]any{"strict_sign": true, "auto_pay": true, "platform_mode": "public_key"},
			Merchants: []configMerchant{{
				MchID:           initMchID,
				CertificatePath: filepath.Join("data", "merchants", initMchID, "apiclient_cert.pem"),
				APIv3Key:        initAPIv3Key,
				AppIDs:          []string{"wx-other"},
				RefundNotifyURL: "https://example.com/refund",
			}},
		})
		if err := os.WriteFile("config.json", blob, 0o600); err != nil {
			t.Fatal(err)
		}
		// 与 serve 的加载顺序一致：没指定路径时自动读取当前目录的 config.json。
		cfg, err := loadConfig("")
		if err != nil || cfg.Addr != "127.0.0.1:19291" || len(cfg.Merchants) != 1 {
			t.Fatalf("读取 config.json 失败: %v %+v", err, cfg)
		}
		settingsJSON, _ := json.Marshal(cfg.Settings)
		st, err := sim.New(sim.Options{DataDir: cfg.DataDir, SettingsJSON: settingsJSON})
		if err != nil {
			t.Fatalf("应用配置失败: %v", err)
		}
		defer st.Close()
		if err := registerConfigMerchants(st, cfg.Merchants); err != nil {
			t.Fatalf("登记配置里的商户失败: %v", err)
		}
		m, merr := st.GetMerchant(initMchID)
		if merr != nil || !m.CanVerify() || m.APIv3Key != initAPIv3Key || m.RefundNotifyURL != "https://example.com/refund" ||
			len(m.AppIDs) != 1 || m.AppIDs[0] != "wx-other" || m.SerialNo == "" {
			t.Fatalf("登记的商户不正确: %v %+v", merr, m)
		}
		if got := st.Settings(); !got.StrictSign || !got.AutoPay || got.PlatformMode != sim.ModePublicKey {
			t.Fatalf("配置里的设置没有生效: %+v", got)
		}

		// 证书文件读不到、APIv3 密钥长度不对时启动失败，而不是悄悄跳过验签。
		cfg.Merchants[0].CertificatePath = "missing.pem"
		if err := registerConfigMerchants(st, cfg.Merchants); err == nil || !strings.Contains(err.Error(), "missing.pem") {
			t.Fatalf("证书不存在时应报错: %v", err)
		}
		cfg.Merchants[0].CertificatePath = ""
		cfg.Merchants[0].APIv3Key = "short"
		if err := registerConfigMerchants(st, cfg.Merchants); err == nil {
			t.Fatal("APIv3 密钥长度不对时应报错")
		}
		if _, err := loadConfig("missing.json"); err == nil {
			t.Fatal("指定的配置文件不存在时应报错")
		}
	})
}

// 只有监听全部网卡或非回环地址时才提醒：默认地址、localhost 与 IPv6 回环都不该误报。
func TestListensBeyondLocal(t *testing.T) {
	cases := map[string]bool{
		defaultAddr:            false,
		"localhost:9101":       false,
		"LOCALHOST.:9101":      false,
		"[::1]:9101":           false,
		"127.0.0.1:0":          false,
		":9101":                true, // 没写主机名等于监听全部网卡
		"0.0.0.0:9101":         true,
		"[::]:9101":            true,
		"192.168.1.10:9101":    true,
		"sim.example.com:9101": true,
	}
	for addr, want := range cases {
		if got := listensBeyondLocal(addr); got != want {
			t.Errorf("listensBeyondLocal(%q) = %v，应为 %v", addr, got, want)
		}
	}
}

func mustRead(t *testing.T, name string) []byte {
	t.Helper()
	blob, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return blob
}
