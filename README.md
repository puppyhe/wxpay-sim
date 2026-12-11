# wxpay-sim：微信支付 APIv3 本地模拟器

> 非官方项目，与微信支付、腾讯公司没有任何关系。它只在你自己的机器上模拟微信支付的接口，用来联调商户系统：不涉及真实资金，也不会向微信支付发送任何请求。

一个用 Go 写的单文件程序，在本机模拟微信支付 APIv3（直连商户模式）的网关：下单、查单、关单、支付回调、退款、平台证书、交易账单。

它要解决的问题是：**手头没有能正常收款的商户号**（例如付款时提示「此商家的收款功能已被限制，暂无法支付」），项目的支付模块没法联调。把项目的微信支付 API 地址指向模拟器，就能在本机走通「下单 → 支付 → 回调 → 退款 → 对账」的完整流程，还能构造真实环境里很难复现的异常：用户取消支付、回调地址不通、回调验签失败、退款异常、接口报错。

它不是简单的桩：请求验签、应答签名、回调加密都按官方规范实现。官方 Go SDK `wechatpay-go` 与 `gopay` 只需要改一处初始化配置就能对接，仓库里有这两个 SDK 的端到端测试。

协议细节按 **2026 年 12 月** 的微信支付官方文档逐项核对，已知的不一致见[「与真实微信支付的差异」](#与真实微信支付的差异)。

## 支持范围

| 模块 | 接口 | 说明 |
|---|---|---|
| 下单 | `POST /v3/pay/transactions/jsapi` `app` `h5` `native` | 四种支付场景，参数校验对照官方文档 |
| 查单 | `GET /v3/pay/transactions/out-trade-no/{out_trade_no}`、`GET /v3/pay/transactions/id/{transaction_id}` | |
| 关单 | `POST /v3/pay/transactions/out-trade-no/{out_trade_no}/close` | |
| 支付通知 | 回调商户的 `notify_url`，`TRANSACTION.SUCCESS` | APIv3 密钥加密并签名，未收到成功应答时按官方节奏重试 |
| 退款 | `POST /v3/refund/domestic/refunds`、`GET /v3/refund/domestic/refunds/{out_refund_no}` | 含退款通知 `REFUND.SUCCESS` / `REFUND.CLOSED` / `REFUND.ABNORMAL` |
| 平台证书 | `GET /v3/certificates` | 用商户的 APIv3 密钥加密下发 |
| 交易账单 | `GET /v3/bill/tradebill`、`GET /v3/billdownload/file` | ALL / SUCCESS / REFUND 三种账单，支持 GZIP |

没有实现的接口（合单支付、服务商模式、APIv2、分账、商家转账、资金账单等）返回 `404 NOT_FOUND`。

## 快速开始

需要 Go 1.24 或更高版本。

**方式一：直接安装**，不用克隆源码。

```bash
go install github.com/puppyhe/wxpay-sim@latest
wxpay-sim init     # 只需运行一次：生成 data/（平台密钥 + 一套测试商户）和 config.json，并打印商户信息
wxpay-sim          # 启动，默认监听 127.0.0.1:9101，按 Ctrl+C 停止
```

**方式二：克隆源码**，用 `go run`。

```bash
git clone https://github.com/puppyhe/wxpay-sim.git
cd wxpay-sim
go run . init      # 只需运行一次：生成 data/（平台密钥 + 一套测试商户）和 config.json，并打印商户信息
go run .           # 启动，默认监听 127.0.0.1:9101，按 Ctrl+C 停止
```

下文都写 `go run .`。已安装的可执行文件用法完全一样，把 `go run .` 换成 `wxpay-sim` 即可。

不带子命令时默认执行 `serve`，所以启动参数直接跟在后面：

```bash
go run . -strict-sign              # 严格验签
go run . -addr 127.0.0.1:9200      # 换端口
go run . -no-persist               # 数据只放在内存里，重启后清空
go run . help                      # 查看全部参数
```

- `config.json` 与 `data/` 都相对于当前目录读写。用安装的可执行文件时，建议新建一个空目录再运行。
- `init` 会把商户号、证书序列号、APIv3 密钥打印在终端，记得保存；忘了可以在控制台「商户与密钥」页查看。
- 再次运行 `init` 会新生成一个随机商户号的测试商户，已有的 `config.json` 不会被覆盖。

`init` 会打印一套测试商户的信息，以及两个入口：

- 微信支付 API 地址：<http://127.0.0.1:9101>（代替 `https://api.mch.weixin.qq.com`）
- 控制台：<http://127.0.0.1:9101/mock/>

接下来：

1. 把打印出来的商户号、证书序列号、APIv3 密钥、appid 配置到你的项目，商户私钥用 `data/merchants/<商户号>/apiclient_key.pem`。
2. 把项目里的微信支付 API 地址改成模拟器地址（见下一节）。
3. 项目的 `notify_url` 要能被模拟器访问到。本机联调时就是 `http://127.0.0.1:<你的端口>/...`。

## 把项目接到模拟器

### 改 API 地址

| | 地址 |
|---|---|
| 微信支付 APIv3（真实环境） | 主域名 `https://api.mch.weixin.qq.com`，备域名 `https://api2.mch.weixin.qq.com` |
| 模拟器 | `http://127.0.0.1:9101`（用 `-addr` 修改） |

两者的接口路径完全相同，把项目里的域名换掉即可。模拟器自己不访问微信支付，所以真实域名不需要在模拟器里配置。

> 如果项目按官方的[跨城冗灾指引](https://pay.weixin.qq.com/doc/v3/merchant/4012075113)实现了「主域名异常时自动切换到备域名」，请把备域名也指向模拟器。否则在模拟超时、变慢时，请求可能被切到真实的微信支付。

微信支付的各个 SDK 都允许替换 API 域名，下面是两个 Go SDK 的写法（与仓库端到端测试里的写法一致）。

**`github.com/wechatpay-apiv3/wechatpay-go`**：给它一个自定义的 `http.Client`，把发往 `api.mch.weixin.qq.com` 的请求改发到模拟器。

```go
// simTransport 把 SDK 发往 api.mch.weixin.qq.com 的请求改发到模拟器，接入代码不需要改动。
type simTransport struct{ target *url.URL }

func (t *simTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	u := *req.URL
	u.Scheme, u.Host = t.target.Scheme, t.target.Host
	clone.URL, clone.Host = &u, t.target.Host
	return http.DefaultTransport.RoundTrip(clone)
}

func sdkHTTPClient(base string) (*http.Client, error) {
	target, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	return &http.Client{Timeout: 10 * time.Second, Transport: &simTransport{target: target}}, nil
}
```

```go
httpClient, _ := sdkHTTPClient("http://127.0.0.1:9101")

// 平台证书模式：SDK 自己从模拟器下载平台证书。
bootstrap, _ := core.NewClient(ctx,
	option.WithMerchantCredential(mchid, serialNo, privateKey),
	option.WithoutValidator(),
	option.WithHTTPClient(httpClient),
)
mgr := downloader.NewCertificateDownloaderMgr(ctx)
_ = mgr.RegisterDownloaderWithClient(ctx, bootstrap, mchid, apiv3Key)
client, _ := core.NewClient(ctx,
	option.WithWechatPayAutoAuthCipherUsingDownloaderMgr(mchid, serialNo, privateKey, mgr),
	option.WithHTTPClient(httpClient),
)

// 微信支付公钥模式：publicKeyID 与 publicKeyPEM 在控制台「商户与密钥」页可以复制。
pub, _ := utils.LoadPublicKey(publicKeyPEM)
client, _ = core.NewClient(ctx,
	option.WithWechatPayPublicKeyAuthCipher(mchid, serialNo, privateKey, publicKeyID, pub),
	option.WithHTTPClient(httpClient),
)
```

**`github.com/go-pay/gopay`**：直接设置代理地址。

```go
client, _ := wechat.NewClientV3(mchid, serialNo, apiv3Key, privateKeyPEM)
client.SetProxyHost("http://127.0.0.1:9101")
_ = client.AutoVerifySign(false)                                          // 平台证书模式
// 或：_ = client.AutoVerifySignByPublicKey([]byte(publicKeyPEM), publicKeyID)   // 微信支付公钥模式
```

其它语言的 SDK 同理：有 baseURL 配置的就改配置；域名写死的，用 SDK 提供的 HTTP 客户端或本地代理把 `api.mch.weixin.qq.com` 转发到模拟器。

### 选一种商户接入方式

| 方式 | 适用场景 | 做法 |
|---|---|---|
| 生成测试商户（推荐） | 可以改项目的商户配置 | 用 `init` 生成的商户，或控制台「生成测试商户」。模拟器持有对应的证书，会**严格校验**项目的请求签名 |
| 登记已有商户 | 想沿用项目里现用的商户号与密钥 | 控制台「登记已有商户」，或在 `config.json` 的 `merchants` 里填写（见下例）。填了证书或公钥就会校验请求签名 |
| 什么都不填（宽松模式） | 只想尽快跑通 | 未登记的商户号会自动登记并**跳过请求验签**；回调与平台证书用设置项 `default_apiv3_key`（默认 `12345678901234567890123456789012`）加密，所以项目的 APIv3 密钥要与它一致，或者把它改成项目正在用的密钥 |

`config.json` 里登记已有商户的例子（路径相对于运行目录）：

```json
{
  "addr": "127.0.0.1:9101",
  "data_dir": "data",
  "settings": { "platform_mode": "cert", "strict_sign": false },
  "merchants": [
    {
      "mchid": "1900000109",
      "serial_no": "5157F09EFDC096DE15EBE81A47057A7232F97EA",
      "certificate_path": "certs/apiclient_cert.pem",
      "apiv3_key": "0123456789abcdef0123456789abcdef",
      "appids": ["wxd678efh567hg6787"],
      "refund_notify_url": "https://example.com/refund/notify"
    }
  ]
}
```

- `certificate_path` 是商户 API 证书 `apiclient_cert.pem`，也可以改用 `public_key_path` 指定商户公钥（只给公钥时 `serial_no` 必填）。
- `appids` 填了之后，用没绑定的 appid 下单会被拒绝（`APPID_MCHID_NOT_MATCH`）。
- `refund_notify_url` 相当于商户平台「退款配置」里的回调地址：申请退款时没传 `notify_url`，退款通知就发到这里。

设置在每次启动时决定：默认值 ← `config.json` 的 `settings` ← 命令行参数，写在后面的优先。设置不会被保存，控制台「设置」页的修改也只对本次运行有效；要长期使用的设置写进 `config.json`。所有参数见 `go run . help`。

### 严格模式

默认是宽松模式：未登记的商户号自动放行。打开「严格验签」（`go run . -strict-sign`，或在控制台「设置」里打开）后更接近真实网关：

- 未登记的商户号一律返回 `401 SIGN_ERROR`；
- 缺少 `User-Agent` 的请求返回 `400 INVALID_REQUEST`；
- `notify_url` 的两条官方约束（必须是 https、不能带查询串）要另外打开 `strict_notify_url` 才检查，因为本机联调常用 http。

无论哪种模式，请求里的时间戳与模拟器所在机器的时间相差超过 5 分钟都会返回 `401 SIGN_ERROR`。在容器里运行模拟器时注意时钟是否同步。

## 模拟「用户付了钱」

模拟器不接真实的微信客户端，付款由你来触发：

| 场景 | 怎么模拟支付 |
|---|---|
| JSAPI / APP | 控制台「订单」页点「模拟支付成功」或「支付失败」。调起支付用的参数（JSAPI 的 paysign、APP 的 sign）由你的项目自己生成，模拟器不参与 |
| Native | `code_url` 对应一个收银台页面，订单行的「收银台」链接可以直接在浏览器打开，点「立即支付」或「取消支付」 |
| H5 | `h5_url` 打开的就是收银台页面；按官方约定，跳回商户页面的 `redirect_url` 由你的项目自己拼在 `h5_url` 后面 |
| 任意订单 | 直接打开 `http://127.0.0.1:9101/mock/cashier.html?prepay_id=<prepay_id>` |
| 自动支付 | 设置里打开 `auto_pay`，下单后延迟 `auto_pay_delay_ms`（默认 3 秒）自动支付成功 |

支付成功后，模拟器立刻向订单的 `notify_url` 推送 `TRANSACTION.SUCCESS`。

## 模拟「用户没付成」

**用户取消支付、余额不足、收款功能受限**这类情况下，真实的微信支付**不会**通知商户：订单停在「未支付」，没有任何回调，项目只能靠查单发现。「此商家的收款功能已被限制」就属于这一类：付款人在微信里付不了款并看到提示，后台看到的现象只是「下单成功，订单一直停在未支付」。

模拟器的「支付失败」按同样的方式工作：

1. 项目正常下单（任意场景）。
2. 在控制台对该订单点「支付失败」，选一个原因（内置了「此商家的收款功能已被限制…」这条），或调 `POST /mock/api/orders/{mchid}/{out_trade_no}/pay-error`。
3. 订单保持 `NOTPAY`，查单接口也返回 `NOTPAY`，不推送回调；控制台记录失败的次数与最近一次原因。

用这三步就能验证项目是否处理得当：查单得到 `NOTPAY`、没有收到回调、超时后会关单，并允许用户用**新的订单号**重新下单（已关闭订单的商户订单号不能再使用）。

订单的支付结束时间默认是下单后 7 天，可以用 `time_expire` 指定（限制在下单后 1 分钟到 15 天之间）。过了支付结束时间的订单不能再支付，需要项目调用关单接口。

线上遇到这个提示，需要商户在微信商户平台、微信支付商家助手小程序或经营账户页面查看原因并处理；模拟器只负责复现它对项目的影响。

## 回调通知

- 回调请求带 `Wechatpay-Signature`、`Wechatpay-Timestamp`、`Wechatpay-Nonce`、`Wechatpay-Serial` 四个签名头，`resource` 用商户的 APIv3 密钥加密，与真实通知结构一致。
- 收不到成功应答（非 2xx、超时）时按官方节奏重试：15s / 15s / 30s / 3m / 10m / 20m / 30m / 30m / 30m / 60m / 3h / 3h / 3h / 6h / 6h。联调时可以调大「重试加速倍数」，或调小「最大重试次数」。
- 控制台「回调通知」页能看到每次投递的应答，可以「立即重发」。

### 签名探测

真实的微信支付会不定期用错误的签名访问商户，检验商户是否真的在验签。模拟器提供同样的探测：

- **探测回调**：回调通知页点「签名探测」，用 `WECHATPAY/SIGNTEST/` 开头的错误签名重发通知。项目应当验签失败并应答 4xx / 5xx；如果项目返回 2xx，控制台会标记「错误地接收了探测」。
- **探测应答**：「设置」页的故障注入里打开「签名探测」，或调 `POST /mock/api/faults` 传 `{"probe_signature": true}`。之后匹配的接口应答会带错误签名，项目的 SDK 应当拒绝这个应答。

## 模拟异常

「设置」页的故障注入可以按「HTTP 方法 + 路径前缀」给 `/v3` 接口注入固定状态码、错误码、延迟或签名探测，并可限定触发次数（`remaining` 为 0 表示一直生效）。等价的接口：

```bash
curl -X POST http://127.0.0.1:9101/mock/api/faults \
  -d '{"path_prefix":"/v3/pay/transactions/jsapi","http_status":429,"remaining":2}'
```

故障规则只保存在内存里，重启模拟器后清空，需要重新添加。

其它常用的异常场景：

| 场景 | 做法 |
|---|---|
| 回调地址不通 | 把 `notify_url` 指向一个不监听的端口，观察重试 |
| 退款处理中 / 异常 / 关闭 | 设置项 `refund_result` 决定新退款的默认结果；单个退款单可以在控制台或用 `POST /mock/api/refunds/{mchid}/{out_refund_no}/succeed`、`/close` 改状态 |
| 接口变慢 | 设置项 `latency_ms`，或故障规则里的 `latency_ms` |
| 参数校验失败 | 直接发不合法的请求，应答里的 `detail` 会指出具体字段 |

## 平台证书模式与微信支付公钥模式

微信支付现在有两种验签方式，模拟器都支持，由设置项 `platform_mode` 决定（控制台可以随时切换）：

| 模式 | 应答与回调的签名者 | 项目侧的初始化 |
|---|---|---|
| `cert`（默认） | 平台证书，`Wechatpay-Serial` 是证书序列号 | SDK 通过 `GET /v3/certificates` 自动下载平台证书 |
| `public_key` | 微信支付公钥，`Wechatpay-Serial` 是 `PUB_KEY_ID_...` 形式的公钥 ID | 在项目里配置公钥 ID 与公钥内容，可从控制台「商户与密钥」页复制 |

平台密钥保存在 `data/platform.json`，删除后下次启动会重新生成。两种模式各有一把密钥，互不通用。

## 交易账单

用项目的 SDK 申请账单即可，两个接口与官方一致：

1. `GET /v3/bill/tradebill?bill_date=YYYY-MM-DD&bill_type=ALL`，应答形如 `{"hash_type":"SHA1","hash_value":"…","download_url":"http://127.0.0.1:9101/v3/billdownload/file?token=…"}`；
2. 请求 `download_url` 下载账单内容。这个应答不带签名头。

说明：

- `bill_type` 可取 `ALL`、`SUCCESS`、`REFUND`，三种账单的表头不同；`tar_type=GZIP` 时下载到的是压缩后的账单。
- 账单格式按官方文档生成：每列以反引号开头（不是标准 CSV），特殊字符的转义方式与真实账单一致，末尾有汇总行。
- 账单日期不能早于 3 个月前；`download_url` 5 分钟内有效，换一个商户号下载会返回 `403 NO_AUTH`。
- 手续费按设置项 `fee_rate`（默认 0.6%）估算，没有优惠、代金券等明细。

## 控制台与控制 API

控制台（`/mock/`）包含订单、回调通知、退款单、商户与密钥、请求日志、设置六个页面。页面上的操作都有一一对应的 HTTP 接口，可以写进自动化测试：

| 接口 | 作用 |
|---|---|
| `GET /mock/api/overview` | 概览：订单数、待投递回调数、商户数、接入地址、平台证书序列号 |
| `GET /mock/api/settings`、`PUT /mock/api/settings`、`PATCH /mock/api/settings` | 读取或修改设置（JSON，只改传入的字段） |
| `GET /mock/api/platform` | 当前模式下的平台证书或微信支付公钥 |
| `GET /mock/api/orders?mchid=&state=&q=&limit=&offset=` | 订单列表，`q` 匹配商户订单号、微信订单号、prepay_id |
| `GET /mock/api/orders/{mchid}/{out_trade_no}` | 订单详情，含退款单与回调事件 |
| `POST /mock/api/orders/{mchid}/{out_trade_no}/pay` | 模拟支付成功 |
| `POST /mock/api/orders/{mchid}/{out_trade_no}/pay-error` | 模拟支付失败，请求体 `{"reason": "..."}` 可省略 |
| `GET /mock/api/cashier?prepay_id=`、`GET /mock/api/cashier?pr=` | 收银台读取订单：按 prepay_id 或 Native 二维码里的 pr 找到订单，返回金额、状态与是否已过支付结束时间；找不到时 `found` 为 `false` |
| `POST /mock/api/cashier/pay` | 收银台付款：请求体 `{"prepay_id": "..."}` 或 `{"pr": "..."}`，等同于模拟支付成功 |
| `GET /mock/api/refunds`、`GET /mock/api/refunds/{mchid}/{out_refund_no}` | 退款单 |
| `POST /mock/api/refunds/{mchid}/{out_refund_no}/succeed`、`POST /mock/api/refunds/{mchid}/{out_refund_no}/close` | 把退款单置为成功或关闭 |
| `GET /mock/api/events?mchid=&status=&event_type=&out_trade_no=` | 回调事件及每次投递的记录 |
| `GET /mock/api/events/{id}` | 单条通知，含解密后的通知明文与每次投递的记录 |
| `POST /mock/api/events/{id}/resend` | 立即重发；请求体 `{"probe": true}` 表示用错误签名重发 |
| `GET /mock/api/logs` | `/v3` 请求日志（含验签结果、请求与应答体） |
| `GET /mock/api/faults`、`POST /mock/api/faults`、`DELETE /mock/api/faults/{id}` | 故障注入规则 |
| `GET /mock/api/merchants`、`POST /mock/api/merchants` | 商户列表；登记已有商户 |
| `POST /mock/api/merchants/generate` | 生成测试商户，响应里带私钥（只返回这一次） |
| `GET /mock/api/merchants/{mchid}`、`GET /mock/api/merchants/{mchid}/secret` | 商户信息；`secret` 额外返回私钥与证书 |
| `PUT /mock/api/merchants/{mchid}` | 用 JSON 补丁更新商户，只改传入的字段；`appids` 可以是数组，也可以是逗号分隔的字符串 |
| `DELETE /mock/api/merchants/{mchid}` | 删除商户，历史订单保留 |
| `POST /mock/api/reset` | 清空订单、退款单、回调、日志与故障规则，保留商户与设置 |

控制 API 没有鉴权：`GET /mock/api/merchants` 会返回各商户的 APIv3 密钥（登记的是已有商户时，就是真实商户的密钥），`/mock/api/merchants/{mchid}/secret` 还会返回测试商户的私钥。所以模拟器默认只监听 `127.0.0.1`，**不要把它暴露到公网**。用 `-addr` 监听其它地址（例如 `0.0.0.0:9101`）后，能连到这个端口的任何机器都能调用控制 API，启动时会为此打印一条警告。

### 设置项

| 设置项 | 默认值 | 说明 |
|---|---|---|
| `platform_mode` | `cert` | 应答签名方式：`cert` 平台证书，`public_key` 微信支付公钥 |
| `strict_sign` | `false` | 严格验签 |
| `default_apiv3_key` | `12345678901234567890123456789012` | 自动登记的商户使用的 APIv3 密钥 |
| `auto_pay` | `false` | 下单后自动支付 |
| `auto_pay_delay_ms` | `3000` | 自动支付的延迟 |
| `refund_result` | `SUCCESS` | 新退款的默认结果：`SUCCESS` / `PROCESSING` / `ABNORMAL` / `CLOSED` |
| `callback_retry_speedup` | `1` | 回调重试间隔的加速倍数 |
| `callback_max_retries` | `15` | 回调最大重试次数，0–15 |
| `callback_timeout_ms` | `5000` | 回调请求的超时 |
| `latency_ms` | `0` | `/v3` 接口的固定延迟 |
| `mock_openid` | `o6_bmjrPTlm6_2sgVt7hMZOPfL2M` | JSAPI 以外的场景支付时使用的付款人 openid |
| `strict_notify_url` | `false` | 要求 `notify_url` 必须是 https 且不能带查询串 |
| `public_base_url` | 空 | 对外可见的基础地址，用来拼接 `h5_url`、收银台地址与账单下载地址；为空时取请求的 `Host` |
| `fee_rate` | `0.6` | 账单里的手续费费率（百分数） |

## 数据与持久化

默认把数据保存在 `./data/`：

- `platform.json`：平台私钥与证书，以及微信支付公钥；
- `state.json`：商户、订单、退款单、回调事件；
- `merchants/<商户号>/`：`init` 导出的测试商户私钥、证书与信息。

这些文件里有私钥和 APIv3 密钥，不要提交到代码仓库。加 `-no-persist` 可以让所有数据只保存在内存里，适合放进自动化测试。

设置、故障注入规则、请求日志与账单下载地址只保存在内存里，重启后清空。重启后，待投递和等待重试的通知会继续投递，已放弃的不会。

## 与真实微信支付的差异

- 没有真实的资金、用户与微信客户端。付款人 openid 不校验真实性，金额不校验余额。
- 重复的商户订单号返回 `400 INVALID_REQUEST`，错误说明是「201 商户订单号重复」（官方 FAQ 的口径）。官方各下单接口文档的错误码表里写的是 `403 OUT_TRADE_NO_USED`，项目两种都应该能处理。
- 订单过了支付结束时间后状态仍是 `NOTPAY`，不会自动变成已关闭，需要项目主动关单。
- 平台证书不会轮换；「微信支付公钥」是模拟器自己生成的，不是微信支付官方的那一把。
- 账单只覆盖模拟器里发生过的交易，手续费是估算值。
- 应答默认按 `platform_mode` 选择签名密钥。如果请求带了 `Wechatpay-Serial` 请求头，且值等于模拟器的平台证书序列号或公钥 ID，应答会改用对应的那把密钥签名，方便一个项目同时支持两种模式。

## 开发

```
main.go                 命令行：init / serve / version
internal/sim/           领域模型与状态机：订单、退款、回调重试、账单、验签、持久化
internal/server/        HTTP 层：/v3 接口、控制 API、控制台页面（static/）
```

### 接口与官方文档对照

模拟器实现的每个接口都对应一篇官方文档，行为以文档为准。链接核对于 2026 年 12 月。

| 功能 | 请求 | 官方文档 | 代码位置 |
|---|---|---|---|
| 下单 | `POST /v3/pay/transactions/{jsapi｜app｜h5｜native}` | [JSAPI 下单](https://pay.weixin.qq.com/doc/v3/merchant/4012791856) · [APP 下单](https://pay.weixin.qq.com/doc/v3/merchant/4013070347) · [H5 下单](https://pay.weixin.qq.com/doc/v3/merchant/4012791834) · [Native 下单](https://pay.weixin.qq.com/doc/v3/merchant/4012791877) | `internal/server/pay.go`：`prepay`、`validatePrepay` |
| 查单 | `GET /v3/pay/transactions/out-trade-no/{out_trade_no}`、`GET /v3/pay/transactions/id/{transaction_id}` | [商户订单号查询订单](https://pay.weixin.qq.com/doc/v3/merchant/4013070356) · [微信订单号查询订单](https://pay.weixin.qq.com/doc/v3/merchant/4013070354) | `internal/server/pay.go`：`queryOrder` |
| 关单 | `POST /v3/pay/transactions/out-trade-no/{out_trade_no}/close` | [关闭订单](https://pay.weixin.qq.com/doc/v3/merchant/4012791860) | `internal/server/pay.go`：`closeOrder` |
| 支付通知 | 回调下单时传入的 `notify_url` | [支付成功通知](https://pay.weixin.qq.com/doc/v3/merchant/4013070368) | `internal/sim/store.go`：`transactionEvent`；`internal/sim/events.go`：`PrepareDelivery` |
| 申请退款 | `POST /v3/refund/domestic/refunds` | [申请退款](https://pay.weixin.qq.com/doc/v3/merchant/4012791862) | `internal/server/refund.go`：`createRefund` |
| 查询退款 | `GET /v3/refund/domestic/refunds/{out_refund_no}` | [查询退款](https://pay.weixin.qq.com/doc/v3/merchant/4012791863) | `internal/server/refund.go`：`queryRefund` |
| 退款通知 | 回调申请退款时传入的 `notify_url`，没传则回调商户配置的退款地址；两者都没有时回调订单的 `notify_url` | [退款结果通知](https://pay.weixin.qq.com/doc/v3/merchant/4012791865) | `internal/sim/refund.go` |
| 平台证书 | `GET /v3/certificates` | [获取平台证书](https://pay.weixin.qq.com/doc/v3/merchant/4012551764) | `internal/server/certbill.go`：`certificates` |
| 交易账单 | `GET /v3/bill/tradebill`、`GET /v3/billdownload/file` | [申请交易账单](https://pay.weixin.qq.com/doc/v3/merchant/4012791866) · [下载账单](https://pay.weixin.qq.com/doc/v3/merchant/4012791868) | `internal/server/certbill.go`：`tradeBill`、`downloadBill`；`internal/sim/bill.go` |
| 请求的签名与验签 | 所有接口 | [签名生成](https://pay.weixin.qq.com/doc/v3/merchant/4012365342) · [接口规则](https://pay.weixin.qq.com/doc/v3/merchant/4012081709) | `internal/server/v3.go`：`parseAuthorization`、`writeSigned`；`internal/sim/store.go`：`Authenticate` |
| 回调与证书的解密 | — | [证书和回调报文解密](https://pay.weixin.qq.com/doc/v3/merchant/4012071382) | `internal/sim/crypto.go` |

查单应答与支付通知共用的交易对象在 `internal/sim/model.go` 的 `Transaction()`。

### 微信支付接口变了怎么改

1. **路径或请求方法变了**：接口路径集中在一处，改 `internal/server/v3.go` 的 `resolve()`。没有匹配的路径会返回 `404 NOT_FOUND`。
2. **请求参数或应答字段变了**：改上表「代码位置」里的处理函数，参数校验与应答结构体都在同一个文件里。
3. **订单、退款的状态流转或回调重试节奏变了**：改 `internal/sim/` 下的 `store.go`、`refund.go`、`events.go`、`dispatcher.go`。
4. **签名或加密方式变了**：改 `internal/sim/crypto.go` 和 `internal/server/v3.go` 的 `writeSigned()`。
5. **账单格式变了**：改 `internal/sim/bill.go`。
6. 改完对照官方文档补测试：`internal/server/*_test.go` 与 `internal/sim/sim_test.go`。其中 `sdk_official_test.go` 和 `sdk_gopay_test.go` 用官方 SDK 走完整流程，最容易发现协议层面的偏差。

README 里出现的每个 `/v3` 接口都有测试核对（`static_test.go` 的 `TestReadmeEndpoints`），改了 `resolve()` 之后它会提醒你同步修改 README。控制 API 的接口表由同文件的 `TestReadmeControlAPI` 核对，在 `mockapi.go` 里增删路由后同样要同步文档。

### 运行测试

运行时只依赖 Go 标准库。`wechatpay-go` 与 `gopay` 只在测试里使用。

```bash
git clone https://github.com/puppyhe/wxpay-sim.git
cd wxpay-sim
go test ./... -count=1
```

提交代码前确认 `gofmt -l .` 没有输出，并且 `go vet ./...`、`go test ./... -race -count=1` 通过。推送到 GitHub 后，CI（`.github/workflows/ci.yml`）会运行同样的三项检查。

## 许可证

[MIT](LICENSE)
