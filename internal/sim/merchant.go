package sim

import (
	"crypto/x509/pkix"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// MerchantParams 是登记商户时可指定的字段，零值表示不设置。
type MerchantParams struct {
	MchID           string
	Label           string
	SerialNo        string
	APIv3Key        string
	AppIDs          []string
	PublicKey       string // PEM：商户 API 证书、PKIX 公钥或 PKCS#1 公钥
	RefundNotifyURL string // 商户平台上配置的退款回调地址
}

// UpsertMerchant 登记或整体替换一个商户。传入 PublicKey 时会校验该商户的请求签名。
func (s *Store) UpsertMerchant(p MerchantParams) (*Merchant, *Error) {
	se := s.begin()
	defer se.end()

	p.MchID = strings.TrimSpace(p.MchID)
	if p.MchID == "" {
		return nil, ErrParam("必须填写商户号 mchid")
	}
	m := &Merchant{
		MchID:           p.MchID,
		Label:           strings.TrimSpace(p.Label),
		SerialNo:        strings.ToUpper(strings.TrimSpace(p.SerialNo)),
		APIv3Key:        strings.TrimSpace(p.APIv3Key),
		AppIDs:          p.AppIDs,
		PublicKeyPEM:    strings.TrimSpace(p.PublicKey),
		RefundNotifyURL: strings.TrimSpace(p.RefundNotifyURL),
		CreatedAt:       time.Now(),
	}
	if m.APIv3Key == "" {
		m.APIv3Key = s.settings.DefaultAPIv3Key
	}
	if m.Label == "" {
		m.Label = m.MchID
	}
	if err := m.finish(); err != nil {
		return nil, ErrParam(err.Error())
	}
	s.merchants[m.MchID] = m
	se.dirty = true
	return redactMerchant(m), nil
}

// UpdateMerchant 用一段 JSON 补丁更新商户，只改动补丁中出现的字段。
// 可用字段与 Merchant 的 JSON 标签一致，例如 apiv3_key、appids、public_key、certificate、serial_no、label、refund_notify_url。
func (s *Store) UpdateMerchant(mchid string, patch []byte) (*Merchant, *Error) {
	se := s.begin()
	defer se.end()

	cur := s.merchants[mchid]
	if cur == nil {
		return nil, ErrNotExists("商户不存在")
	}
	// 浅拷贝后 appids 仍与旧对象共用底层数组，解析补丁前先复制一份，免得改动此前返回出去的商户。
	next := *cur
	next.AppIDs = append([]string(nil), cur.AppIDs...)
	if err := json.Unmarshal(appIDsAsArray(patch), &next); err != nil {
		return nil, ErrParam("商户信息解析失败: " + err.Error())
	}
	next.MchID = cur.MchID
	next.CreatedAt = cur.CreatedAt
	if next.APIv3Key == "" {
		next.APIv3Key = s.settings.DefaultAPIv3Key
	}
	if next.AppIDs == nil {
		next.AppIDs = cur.AppIDs
	}
	if err := next.finish(); err != nil {
		return nil, ErrParam(err.Error())
	}
	s.merchants[mchid] = &next
	se.dirty = true
	return redactMerchant(&next), nil
}

// ParseAppIDs 解析商户的 appid 列表：JSON 里可以写成数组，也可以写成逗号分隔的字符串。
func ParseAppIDs(raw json.RawMessage) ([]string, *Error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		return list, nil
	}
	var one string
	if err := json.Unmarshal(raw, &one); err != nil {
		return nil, ErrParam("appids 必须是字符串数组")
	}
	var appids []string
	for _, item := range strings.FieldsFunc(one, func(r rune) bool { return r == ',' || r == ' ' }) {
		appids = append(appids, item)
	}
	return appids, nil
}

// appIDsAsArray 把补丁里的 appids 从逗号分隔的字符串改成数组，其余字段原样保留。
// 已经是数组或无法识别的值不作处理，留给 Merchant 的解析给出结果或错误。
func appIDsAsArray(patch []byte) []byte {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(patch, &fields); err != nil {
		return patch
	}
	raw, ok := fields["appids"]
	if !ok {
		return patch
	}
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return patch
	}
	appids, perr := ParseAppIDs(raw)
	if perr != nil {
		return patch
	}
	if appids == nil {
		appids = []string{} // 空字符串表示清空，不能当成「没传」而沿用原值
	}
	blob, err := json.Marshal(appids)
	if err != nil {
		return patch
	}
	fields["appids"] = blob
	normalized, err := json.Marshal(fields)
	if err != nil {
		return patch
	}
	return normalized
}

// GetMerchant 返回商户信息（不含私钥）。
func (s *Store) GetMerchant(mchid string) (*Merchant, *Error) {
	se := s.begin()
	defer se.end()
	m := s.merchants[mchid]
	if m == nil {
		return nil, ErrNotExists("商户不存在")
	}
	return redactMerchant(m), nil
}

// MerchantSecret 返回模拟器为测试商户生成的私钥等完整信息。
func (s *Store) MerchantSecret(mchid string) (*Merchant, *Error) {
	se := s.begin()
	defer se.end()
	m := s.merchants[mchid]
	if m == nil {
		return nil, ErrNotExists("商户不存在")
	}
	c := *m
	return &c, nil
}

// DeleteMerchant 删除商户，其历史订单与通知会保留。
func (s *Store) DeleteMerchant(mchid string) *Error {
	se := s.begin()
	defer se.end()
	if _, ok := s.merchants[mchid]; !ok {
		return ErrNotExists("商户不存在")
	}
	delete(s.merchants, mchid)
	se.dirty = true
	return nil
}

// ListMerchants 返回全部商户（不含私钥）。
func (s *Store) ListMerchants() []*Merchant {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := make([]*Merchant, 0, len(s.merchants))
	for _, m := range s.merchants {
		list = append(list, redactMerchant(m))
	}
	sort.Slice(list, func(i, j int) bool { return list[i].MchID < list[j].MchID })
	return list
}

// GenerateMerchantParams 是生成测试商户的参数，零值字段自动生成。
type GenerateMerchantParams struct {
	MchID    string
	APIv3Key string
	AppID    string
	Label    string
}

// GenerateMerchant 生成一套完整的测试商户：商户私钥、商户 API 证书、序列号、APIv3 密钥与 appid。
// 把这些信息填进你的项目，模拟器就能严格校验项目的请求签名。
func (s *Store) GenerateMerchant(p GenerateMerchantParams) (*Merchant, *Error) {
	se := s.begin()
	defer se.end()

	p.MchID = strings.TrimSpace(p.MchID)
	if p.MchID == "" {
		p.MchID = "1900" + randomDigits(6)
	}
	if p.APIv3Key = strings.TrimSpace(p.APIv3Key); p.APIv3Key == "" {
		p.APIv3Key = randomNonce(APIv3KeyLen)
	}
	if p.AppID = strings.TrimSpace(p.AppID); p.AppID == "" {
		p.AppID = "wx" + randomHex(16)
	}
	if p.Label = strings.TrimSpace(p.Label); p.Label == "" {
		p.Label = "测试商户 " + p.MchID
	}
	if err := s.checkMerchantParamsLocked(p.MchID, p.APIv3Key); err != nil {
		return nil, err
	}

	key, err := GenerateRSAKey()
	if err != nil {
		return nil, ErrParam("生成商户私钥失败: " + err.Error())
	}
	now := time.Now()
	certPEM, serial, err := issueCertificate(key, merchantSubject(p.MchID, p.Label), now, 5*365*24*time.Hour)
	if err != nil {
		return nil, ErrParam("生成商户证书失败: " + err.Error())
	}
	m := &Merchant{
		MchID:          p.MchID,
		Label:          p.Label,
		SerialNo:       serial,
		APIv3Key:       p.APIv3Key,
		AppIDs:         []string{p.AppID},
		PublicKeyPEM:   EncodePublicKeyPEM(&key.PublicKey),
		PrivateKeyPEM:  EncodePrivateKeyPEM(key),
		CertificatePEM: certPEM,
		Generated:      true,
		CreatedAt:      now,
	}
	if err := m.finish(); err != nil {
		return nil, ErrParam(err.Error())
	}
	s.merchants[m.MchID] = m
	se.dirty = true
	c := *m
	return &c, nil
}

func (s *Store) checkMerchantParamsLocked(mchid, apiv3Key string) *Error {
	if _, exists := s.merchants[mchid]; exists {
		return ErrParam("商户 " + mchid + " 已存在")
	}
	if len(apiv3Key) != APIv3KeyLen {
		return ErrParam(fmt.Sprintf("APIv3 密钥长度必须为 %d 字节", APIv3KeyLen))
	}
	return nil
}

// redactMerchant 返回去掉私钥的副本。
func redactMerchant(m *Merchant) *Merchant {
	c := *m
	c.PrivateKeyPEM = ""
	if c.AppIDs == nil {
		c.AppIDs = []string{}
	}
	return &c
}

// Reset 清空订单、退款单、通知、请求日志与故障规则，保留商户、平台密钥和设置。
func (s *Store) Reset() {
	se := s.begin()
	defer se.end()
	for key, t := range s.autoPay {
		t.Stop()
		delete(s.autoPay, key)
	}
	s.orders = map[string]*Order{}
	s.refunds = map[string]*Refund{}
	s.events = map[string]*Event{}
	s.eventOrder = nil
	s.logs = nil
	s.logSeq = 0
	s.faults = nil
	s.billTokens = map[string]billFile{}
	se.dirty = true
}

// merchantSubject 是测试商户 API 证书使用的证书主题。
func merchantSubject(mchid, label string) pkix.Name {
	return pkix.Name{
		Country:      []string{"CN"},
		Organization: []string{mchid},
		CommonName:   label,
	}
}
