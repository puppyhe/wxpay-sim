package server

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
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

// readmeEndpointRe 匹配 README 里用反引号标出的接口写法，例如 `GET /v3/certificates`；
// 查询串不参与匹配。不是以请求方法或 /v3/ 开头的片段（例如应答示例）不算接口写法。
var readmeEndpointRe = regexp.MustCompile("^(?:(GET|POST|PUT|DELETE|PATCH)\\s+)?(/v3/[^?\\s`]+)")

// readmeCodeRe 匹配 README 里用反引号标出的代码片段。
var readmeCodeRe = regexp.MustCompile("`([^`\n]+)`")

// expandEndpointPattern 把路径里的占位符换成具体取值：场景占位符展开成四种支付场景，其余占位符换成样例值。
func expandEndpointPattern(pattern string) []string {
	i := strings.Index(pattern, "{")
	if i < 0 {
		return []string{pattern}
	}
	j := strings.Index(pattern[i:], "}")
	if j < 0 {
		return []string{pattern}
	}
	name, rest := pattern[i+1:i+j], pattern[i+j+1:]
	values := []string{"x"}
	if strings.Contains(name, "｜") {
		values = strings.Split(name, "｜")
	}
	var out []string
	for _, value := range values {
		out = append(out, expandEndpointPattern(pattern[:i]+value+rest)...)
	}
	return out
}

// readmeSection 返回 README 里从 startHeading 到 endHeading 之间的字节范围，找不到标题时让测试失败。
func readmeSection(t *testing.T, readme, startHeading, endHeading string) (int, int) {
	t.Helper()
	start, end := strings.Index(readme, startHeading), strings.Index(readme, endHeading)
	if start < 0 || end < start {
		t.Fatalf("README 里找不到「%s」到「%s」之间的内容", startHeading, endHeading)
	}
	return start, end
}

// README 里出现的每个 /v3 接口都必须被模拟器实现、请求方法一致；反过来，已实现的接口也要写进
// README 的「接口与官方文档对照」一节。微信支付的接口有变动时，只改代码或只改文档都会在这里被拦下来。
// 新增接口时在下面的列表里加一行。
func TestReadmeEndpoints(t *testing.T) {
	blob, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatalf("读取 README.md 失败: %v", err)
	}
	readme := string(blob)
	tableStart, tableEnd := readmeSection(t, readme, "### 接口与官方文档对照", "### 微信支付接口变了怎么改")
	s := &Server{}
	inTable := map[string]bool{}
	for _, m := range readmeCodeRe.FindAllStringSubmatchIndex(readme, -1) {
		em := readmeEndpointRe.FindStringSubmatch(readme[m[2]:m[3]])
		if em == nil {
			continue
		}
		method, pattern := em[1], em[2]
		if tableStart <= m[2] && m[3] <= tableEnd {
			inTable[method+" "+pattern] = true
		}
		for _, path := range expandEndpointPattern(pattern) {
			// resolve 接收的是去掉 /v3/ 前缀之后的路径段。
			_, _, got, ok := s.resolve(strings.Split(strings.Trim(strings.TrimPrefix(path, "/v3"), "/"), "/"))
			if !ok {
				t.Errorf("README 里的接口 %s %s 没有被模拟器实现", method, path)
			} else if got != method {
				t.Errorf("README 里 %s %s 的请求方法与实现不一致，实现是 %s", method, path, got)
			}
		}
	}
	for _, want := range []string{
		"POST /v3/pay/transactions/{jsapi｜app｜h5｜native}",
		"GET /v3/pay/transactions/out-trade-no/{out_trade_no}",
		"GET /v3/pay/transactions/id/{transaction_id}",
		"POST /v3/pay/transactions/out-trade-no/{out_trade_no}/close",
		"POST /v3/refund/domestic/refunds",
		"GET /v3/refund/domestic/refunds/{out_refund_no}",
		"GET /v3/certificates",
		"GET /v3/bill/tradebill",
		"GET /v3/billdownload/file",
	} {
		if !inTable[want] {
			t.Errorf("README「接口与官方文档对照」一节缺少 %s", want)
		}
	}
}

// readmeControlRe 匹配控制 API 的接口写法，例如 `GET /mock/api/orders/{mchid}/{out_trade_no}`；
// 查询串不参与匹配。
var readmeControlRe = regexp.MustCompile(`^(GET|POST|PUT|DELETE|PATCH)\s+(/mock/api/[^?\s]+)`)

// muxRoutes 解析 mockapi.go，取出注册在 mux 上的全部路由，请求方法与路径写在一起，如 "GET /mock/api/logs"。
// ServeMux 不能列出已注册的路由，所以从源码里读；每条路由的模式都必须是字符串字面量，否则这里会报错。
func muxRoutes(t *testing.T) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "mockapi.go", nil, 0)
	if err != nil {
		t.Fatalf("解析 mockapi.go 失败: %v", err)
	}
	var routes []string
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || (sel.Sel.Name != "HandleFunc" && sel.Sel.Name != "Handle") {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			t.Errorf("mockapi.go:%d: 注册路由的模式要写成字符串字面量，否则无法与 README 核对", fset.Position(call.Pos()).Line)
			return true
		}
		pattern, err := strconv.Unquote(lit.Value)
		if err != nil {
			t.Fatalf("mockapi.go:%d: 路由模式不是合法的字符串字面量: %v", fset.Position(lit.Pos()).Line, err)
		}
		routes = append(routes, pattern)
		return true
	})
	return routes
}

// README「控制台与控制 API」一节列出的控制 API 必须与实际注册的路由一致，每个接口都写成「请求方法 + 完整路径」。
// TestReadmeEndpoints 只核对 /v3 接口，控制 API 由这里把关：新增路由后忘了补文档，或者文档里的接口已被删掉，都会失败。
func TestReadmeControlAPI(t *testing.T) {
	blob, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatalf("读取 README.md 失败: %v", err)
	}
	start, end := readmeSection(t, string(blob), "## 控制台与控制 API", "### 设置项")
	documented := map[string]bool{}
	for _, m := range readmeCodeRe.FindAllStringSubmatch(string(blob)[start:end], -1) {
		if e := readmeControlRe.FindStringSubmatch(m[1]); e != nil {
			documented[e[1]+" "+e[2]] = true
		}
	}
	registered := 0
	for _, route := range muxRoutes(t) {
		if !strings.Contains(route, " /mock/api/") {
			continue
		}
		registered++
		if !documented[route] {
			t.Errorf("控制 API %s 没有写进 README「控制台与控制 API」一节", route)
		}
		delete(documented, route)
	}
	for route := range documented {
		t.Errorf("README 里的控制 API %s 没有被模拟器实现", route)
	}
	if registered == 0 {
		t.Fatal("没有在 mockapi.go 里找到控制 API 的路由，注册方式是不是改了？")
	}
}
