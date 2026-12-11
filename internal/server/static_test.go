package server

import (
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/puppyhe/wxpay-sim/internal/sim"
)

var topLevelDeclRe = regexp.MustCompile(`(?m)^(?:const|let|var|function)\s+([A-Za-z_$][\w$]*)`)

// 控制台脚本里的顶层声明不能重复：重复声明会让整页脚本无法执行，页面停在「连接中…」。
// 页面没有别的自动化测试覆盖，这里做最基本的静态检查。
func TestConsoleScriptDeclarations(t *testing.T) {
	src := mustStatic(t, "console.js")
	seen := map[string]bool{}
	for _, m := range topLevelDeclRe.FindAllStringSubmatch(src, -1) {
		if seen[m[1]] {
			t.Fatalf("console.js 里顶层声明 %s 重复", m[1])
		}
		seen[m[1]] = true
	}
	// 括号配平粗查：模板字符串里的括号不计入的话应左右一致，明显失衡说明脚本被截断或拼接出错。
	if open, close := strings.Count(src, "{"), strings.Count(src, "}"); open != close {
		t.Fatalf("console.js 的花括号不配平：{ %d 个，} %d 个", open, close)
	}
}

// consoleSettingsPage 取出 renderSettings 的源码。设置页由它渲染，
// 每个 settingsField('<设置项>', …) 对应一个设置项；故障注入表单另算。
func consoleSettingsPage(t *testing.T, src string) string {
	t.Helper()
	start, end := strings.Index(src, "function renderSettings() {"), strings.Index(src, "function renderFaultForm() {")
	if start < 0 || end < start {
		t.Fatal("console.js 里找不到 renderSettings")
	}
	return src[start:end]
}

// 控制台「设置」页的每一项都必须是模拟器真实存在的设置项，反之每个设置项都应能在页面上修改。
func TestConsoleSettingsMatchSimSettings(t *testing.T) {
	src := mustStatic(t, "console.js")
	onPage := map[string]bool{}
	for _, m := range regexp.MustCompile(`settingsField\('([a-z0-9_]+)'`).FindAllStringSubmatch(consoleSettingsPage(t, src), -1) {
		onPage[m[1]] = true
	}
	typ := reflect.TypeOf(sim.Settings{})
	for i := 0; i < typ.NumField(); i++ {
		key := typ.Field(i).Tag.Get("json")
		if !onPage[key] {
			t.Errorf("设置项 %s 没有出现在控制台里", key)
		}
		delete(onPage, key)
	}
	for key := range onPage {
		t.Errorf("控制台里的 %q 不是模拟器的设置项", key)
	}
}

// 表单里的每个字段只能出现一次：重名字段会让页面显示两个输入框，提交时后一个还会覆盖前一个。
func TestConsoleFormFieldsNotDuplicated(t *testing.T) {
	src := mustStatic(t, "console.js")
	assertUnique := func(scope, helper string) {
		seen := map[string]bool{}
		for _, m := range regexp.MustCompile(helper+`\('([a-z0-9_]+)'`).FindAllStringSubmatch(scope, -1) {
			if seen[m[1]] {
				t.Errorf("console.js 里 %s 字段 %s 出现了多次", helper, m[1])
			}
			seen[m[1]] = true
		}
	}
	assertUnique(src, "fieldHTML")
	// 故障规则自己的 latency_ms 与同名设置项无关，所以只查设置页。
	assertUnique(consoleSettingsPage(t, src), "settingsField")
}

// 页面用到的字段名必须与后端一致，改了后端而忘了改页面时在这里暴露。
func TestStaticPagesUseCurrentAPI(t *testing.T) {
	console := mustStatic(t, "console.js")
	for _, want := range []string{
		"payFailModal", "pay-fail-confirm", "pay-fail-custom", "{ probe: true }", "probe_accepted", "probe_signature",
		"refund_notify_url", "data-act=\"probe\"", "last_pay_fail_reason", "time_expire",
		// 表单里的 appids 是逗号分隔的字符串，接口要的是数组。
		"body.appids = body.appids.split(",
	} {
		if !strings.Contains(console, want) {
			t.Errorf("console.js 里找不到 %q", want)
		}
	}
	if strings.Contains(console, "strict_notify_url_https") || strings.Contains(console, "TRANSACTION.FAIL") {
		t.Error("console.js 里还留着重命名之前的设置项或已不支持的事件类型")
	}

	cashier := mustStatic(t, "cashier.html")
	for _, want := range []string{"order.expired", "/pay-error", "用户取消支付"} {
		if !strings.Contains(cashier, want) {
			t.Errorf("cashier.html 里找不到 %q", want)
		}
	}
	if strings.Contains(cashier, "order.redirect_url") {
		t.Error("cashier.html 还在读已经移除的 order.redirect_url")
	}

	page := mustStatic(t, "console.html")
	for _, want := range []string{"不会为此推送回调", "签名探测", "只对本次运行有效"} {
		if !strings.Contains(page, want) {
			t.Errorf("console.html 的说明里找不到 %q", want)
		}
	}
	if strings.Contains(page, "TRANSACTION.FAIL") || strings.Contains(page, `value="PAYERROR"`) {
		t.Error("console.html 里还留着「支付失败会推送 TRANSACTION.FAIL」的旧说明")
	}
}

func mustStatic(t *testing.T, name string) string {
	t.Helper()
	data, err := staticFS.ReadFile("static/" + name)
	if err != nil {
		t.Fatalf("读取嵌入的静态文件 %s 失败: %v", name, err)
	}
	return string(data)
}
