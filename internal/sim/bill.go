package sim

import (
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	maxBillTokens = 200
	billTokenTTL  = 5 * time.Minute // download_url 的有效时间
	billMonths    = 3               // 只能申请三个月内的账单
)

// 账单类型。
const (
	BillTypeAll     = "ALL"
	BillTypeSuccess = "SUCCESS"
	BillTypeRefund  = "REFUND"
)

// billFile 是一张已生成的账单，凭 token 在有效期内下载。
type billFile struct {
	BillDate  string
	MchID     string
	Content   string
	GZIP      bool
	ExpiresAt time.Time
}

// BillInfo 是申请账单后的应答。
type BillInfo struct {
	HashType    string `json:"hash_type"`
	HashValue   string `json:"hash_value"`
	DownloadURL string `json:"download_url"`
}

// BillStatus 是下载账单的结果。
type BillStatus string

// 下载账单的结果。与官方文档一致：地址无效或过期返回 INVALID_REQUEST，
// 下载的商户与申请账单的商户不一致返回 NO_AUTH。
const (
	BillStatusOK      BillStatus = "ok"
	BillStatusInvalid BillStatus = "invalid"
	BillStatusNoAuth  BillStatus = "noauth"
)

// 账单表头取自官方文档《交易账单详细说明》。三种账单类型的明细表头略有差异：
// ALL 同时列出支付与退款记录，SUCCESS 只有支付记录，REFUND 只有退款记录并多出两个退款时间列。
var (
	billCommonCols = []string{"交易时间", "公众账号ID", "商户号", "特约商户号", "设备号", "微信订单号", "商户订单号", "用户标识",
		"交易类型", "交易状态", "付款银行", "货币种类", "应结订单金额", "代金券金额"}
	billRefundTimeCols = []string{"退款申请时间", "退款成功时间"}
	billRefundCols     = []string{"微信退款单号", "商户退款单号", "退款金额", "充值券退款金额", "退款类型", "退款状态"}
	billGoodsCols      = []string{"商品名称", "商户数据包", "手续费", "费率", "订单金额"}
)

func billDetailHeader(billType string) []string {
	cols := append([]string{}, billCommonCols...)
	switch billType {
	case BillTypeSuccess:
		cols = append(cols, billGoodsCols...)
		return append(cols, "费率备注")
	case BillTypeRefund:
		cols = append(cols, billRefundTimeCols...)
	}
	cols = append(cols, billRefundCols...)
	cols = append(cols, billGoodsCols...)
	return append(cols, "申请退款金额", "费率备注")
}

func billSummaryHeader(billType string) []string {
	cols := []string{"总交易单数", "应结订单总金额"}
	if billType != BillTypeSuccess {
		cols = append(cols, "退款总金额", "充值券退款总金额")
	}
	cols = append(cols, "手续费总金额", "订单总金额")
	if billType != BillTypeSuccess {
		cols = append(cols, "申请退款总金额")
	}
	return cols
}

// TradeBill 生成指定商户、指定日期的交易账单并返回下载地址。
// billType 为 ALL、SUCCESS（只含支付记录）或 REFUND（只含退款记录），tarType 为 GZIP 时下载到的是 gzip 压缩包。
// 当天没有交易或退款时返回 NO_STATEMENT_EXIST。
func (s *Store) TradeBill(billDate, billType, tarType, mchid, baseURL string, now time.Time) (*BillInfo, *Error) {
	day, err := time.ParseInLocation("2006-01-02", billDate, cstZone)
	if err != nil {
		return nil, ErrQueryParam("bill_date", billDate, "账单日期bill_date格式不正确，应为YYYY-MM-DD")
	}
	today := now.In(cstZone)
	earliest := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, cstZone).AddDate(0, -billMonths, 0)
	if day.Before(earliest) {
		return nil, ErrQueryParam("bill_date", billDate, "仅支持申请三个月内的账单")
	}
	switch billType {
	case BillTypeAll, BillTypeSuccess, BillTypeRefund:
	default:
		return nil, ErrQueryParam("bill_type", billType, "账单类型bill_type只能为ALL、SUCCESS或REFUND")
	}
	switch tarType {
	case "", "GZIP":
	default:
		return nil, ErrQueryParam("tar_type", tarType, "不支持的压缩类型tar_type，仅支持GZIP")
	}

	s.mu.Lock()
	content, rows := s.buildTradeBillLocked(day, day.AddDate(0, 0, 1), billType, mchid)
	s.mu.Unlock()
	if rows == 0 {
		return nil, NewError(400, "NO_STATEMENT_EXIST", "账单文件不存在")
	}

	sum := sha1.Sum([]byte(content))
	token := randomHex(64)
	s.mu.Lock()
	if len(s.billTokens) >= maxBillTokens {
		s.billTokens = map[string]billFile{}
	}
	s.billTokens[token] = billFile{BillDate: billDate, MchID: mchid, Content: content,
		GZIP: tarType == "GZIP", ExpiresAt: now.Add(billTokenTTL)}
	s.mu.Unlock()

	return &BillInfo{
		HashType:    "SHA1",
		HashValue:   hex.EncodeToString(sum[:]),
		DownloadURL: baseURL + "/v3/billdownload/file?token=" + token,
	}, nil
}

// BillDownload 是一份可以下载的账单。
type BillDownload struct {
	Content []byte
	GZIP    bool // 申请账单时 tar_type 为 GZIP，内容是 gzip 压缩后的文本
}

// BillDownload 凭 token 取回账单，只能被申请账单的商户在有效期内下载。
// hash_value 始终是压缩前文本的摘要。
func (s *Store) BillDownload(token, mchid string, now time.Time) (*BillDownload, BillStatus) {
	s.mu.Lock()
	f, ok := s.billTokens[token]
	s.mu.Unlock()
	switch {
	case !ok || now.After(f.ExpiresAt):
		return nil, BillStatusInvalid
	case f.MchID != mchid:
		return nil, BillStatusNoAuth
	}
	content := []byte(f.Content)
	if f.GZIP {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		if _, err := gz.Write(content); err != nil {
			return nil, BillStatusInvalid
		}
		if err := gz.Close(); err != nil {
			return nil, BillStatusInvalid
		}
		content = buf.Bytes()
	}
	return &BillDownload{Content: content, GZIP: f.GZIP}, BillStatusOK
}

// escapeBillField 按官方规则转义账单里商户自定义的字段（商品名称、商户数据包、设备号），
// 让其中的逗号、引号、换行等不会破坏账单的列结构。订单行与退款行的规则只有两处不同：单引号与反引号。
func escapeBillField(s string, refundRow bool) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '\'':
			if refundRow {
				b.WriteByte('\'')
			} else {
				b.WriteString(`\'`)
			}
		case '"':
			b.WriteString(`\"`)
		case '`':
			if refundRow {
				b.WriteString(`\140`)
			} else {
				b.WriteString("\\`")
			}
		case ',', 0xE000: // 逗号与不可见字符 U+E000 都转义成「反斜杠 + 空格」
			b.WriteString(`\ `)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// billRefundStatus 是账单里退款状态的写法：退款异常写作 CHANGE。
func billRefundStatus(status string) string {
	switch status {
	case RefundSuccess:
		return "SUCCESS"
	case RefundProcessing:
		return "PROCESSING"
	case RefundAbnormal:
		return "CHANGE"
	}
	return ""
}

// buildTradeBillLocked 生成账单文本。账单包含当天支付成功的订单与当天发起的退款，
// 结构是：明细表头、明细数据、汇总表头、汇总数据；除表头外每个字段前面都有一个反引号。
// 真实的账单在次日生成，这里按「生成时刻」的退款状态出账。
func (s *Store) buildTradeBillLocked(start, end time.Time, billType, mchid string) (string, int) {
	inRange := func(t time.Time) bool { return !t.IsZero() && !t.Before(start) && t.Before(end) }
	yuan := func(fen int64) string { return fmt.Sprintf("%d.%02d", fen/100, fen%100) }
	billTime := func(t time.Time) string { return t.In(cstZone).Format("2006-01-02 15:04:05") }
	rateText := fmt.Sprintf("%.2f%%", s.settings.FeeRate)
	// 手续费 = 金额 × 费率，单位元，保留 5 位小数；feeUnits 以 0.00001 元为单位。
	feeUnits := func(fen int64) int64 { return int64(float64(fen)*s.settings.FeeRate*10 + 0.5) }
	feeText := func(units int64) string {
		sign := ""
		if units < 0 {
			sign, units = "-", -units
		}
		return fmt.Sprintf("%s%d.%05d", sign, units/100000, units%100000)
	}

	type line struct {
		at   time.Time
		cols []string
	}
	var lines []line
	var settlementTotal, refundTotal, feeTotal int64 // 分别以分、分、0.00001 元为单位

	if billType != BillTypeRefund {
		for _, o := range s.orders {
			if o.MchID != mchid || !inRange(o.SuccessTime) {
				continue
			}
			cols := []string{billTime(o.SuccessTime), o.AppID, o.MchID, "0", escapeBillField(o.DeviceID, false),
				o.TransactionID, o.OutTradeNo, o.PaidOpenid, o.TradeType, "SUCCESS", o.BankType, o.Currency,
				yuan(o.AmountTotal), "0.00"}
			if billType != BillTypeSuccess {
				cols = append(cols, "0", "0", "0.00", "0.00", "", "")
			}
			fee := feeUnits(o.AmountTotal)
			cols = append(cols, escapeBillField(o.Description, false), escapeBillField(o.Attach, false),
				feeText(fee), rateText, yuan(o.AmountTotal))
			if billType == BillTypeSuccess {
				cols = append(cols, "") // 费率备注
			} else {
				cols = append(cols, "0.00", "") // 申请退款金额、费率备注
			}
			lines = append(lines, line{o.SuccessTime, cols})
			settlementTotal += o.AmountTotal
			feeTotal += fee
		}
	}
	if billType != BillTypeSuccess {
		for _, r := range s.refunds {
			// 已关闭的退款单没有发生资金变动，不出账。
			if r.MchID != mchid || !inRange(r.CreateTime) || r.Status == RefundClosed {
				continue
			}
			appID, openid, tradeType, bank, device, description, attach := "", "", "", "", "", "", ""
			if o := s.orders[orderKey(r.MchID, r.OutTradeNo)]; o != nil {
				appID, openid, tradeType, bank = o.AppID, o.PaidOpenid, o.TradeType, o.BankType
				device, description, attach = o.DeviceID, o.Description, o.Attach
			}
			cols := []string{billTime(r.CreateTime), appID, r.MchID, "0", escapeBillField(device, true),
				r.TransactionID, r.OutTradeNo, openid, tradeType, "REFUND", bank, r.Amount.Currency, "0.00", "0.00"}
			if billType == BillTypeRefund {
				successTime := ""
				if !r.SuccessTime.IsZero() {
					successTime = billTime(r.SuccessTime)
				}
				cols = append(cols, billTime(r.CreateTime), successTime)
			}
			fee := feeUnits(r.Amount.Refund)
			cols = append(cols, r.RefundID, r.OutRefundNo, yuan(r.Amount.Refund), "0.00", "ORIGINAL", billRefundStatus(r.Status),
				escapeBillField(description, true), escapeBillField(attach, true), feeText(-fee), rateText, "0.00",
				yuan(r.Amount.Refund), "")
			lines = append(lines, line{r.CreateTime, cols})
			refundTotal += r.Amount.Refund
			feeTotal -= fee
		}
	}
	// 稳定排序：同一时刻的交易排在退款之前。
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].at.Before(lines[j].at) })

	var buf bytes.Buffer
	writeRow := func(values []string, quoted bool) {
		for i, v := range values {
			if i > 0 {
				buf.WriteString(",")
			}
			if quoted {
				buf.WriteString("`")
			}
			buf.WriteString(v)
		}
		buf.WriteString("\n")
	}
	writeRow(billDetailHeader(billType), false)
	for _, l := range lines {
		writeRow(l.cols, true)
	}

	summary := []string{fmt.Sprint(len(lines)), yuan(settlementTotal)}
	if billType != BillTypeSuccess {
		summary = append(summary, yuan(refundTotal), "0.00")
	}
	summary = append(summary, feeText(feeTotal), yuan(settlementTotal))
	if billType != BillTypeSuccess {
		summary = append(summary, yuan(refundTotal))
	}
	writeRow(billSummaryHeader(billType), false)
	writeRow(summary, true)
	return buf.String(), len(lines)
}
