package server

import (
	"net/http"
	"time"

	"github.com/puppyhe/wxpay-sim/internal/sim"
)

// encryptCertificate 是用 APIv3 密钥加密后的平台证书，与真实应答结构一致。
type encryptCertificate struct {
	Algorithm      string `json:"algorithm"`
	Nonce          string `json:"nonce"`
	AssociatedData string `json:"associated_data"`
	Ciphertext     string `json:"ciphertext"`
}

type certificateEntry struct {
	EffectiveTime      string             `json:"effective_time"`
	ExpireTime         string             `json:"expire_time"`
	SerialNo           string             `json:"serial_no"`
	EncryptCertificate encryptCertificate `json:"encrypt_certificate"`
}

type certificatesResponse struct {
	Data []certificateEntry `json:"data"`
}

// certificates 处理 GET /v3/certificates：用调用方商户的 APIv3 密钥加密平台证书后下发。
func (s *Server) certificates(r *http.Request, _ string, _ []byte, m *sim.Merchant) (int, any) {
	p := s.store.Platform()
	nonce, ciphertext, err := sim.EncryptAES256GCM(m.APIv3Key, "certificate", p.CertPEM)
	if err != nil {
		return 500, sim.NewError(500, "SYSTEM_ERROR", "平台证书加密失败: %s", err)
	}
	effective, expire := p.CertValidity()
	return 200, certificatesResponse{Data: []certificateEntry{{
		EffectiveTime: sim.FormatWxTime(effective),
		ExpireTime:    sim.FormatWxTime(expire),
		SerialNo:      p.CertSerial,
		EncryptCertificate: encryptCertificate{
			Algorithm:      sim.AEADAesGcm,
			Nonce:          nonce,
			AssociatedData: "certificate",
			Ciphertext:     ciphertext,
		},
	}}}
}

// tradeBill 处理 GET /v3/bill/tradebill，返回账单的摘要与下载地址。
// bill_type 不传时按 ALL 处理；tar_type=GZIP 时下载到的是压缩后的账单。
func (s *Server) tradeBill(r *http.Request, _ string, _ []byte, m *sim.Merchant) (int, any) {
	q := r.URL.Query()
	billDate, billType := q.Get("bill_date"), q.Get("bill_type")
	if billDate == "" {
		return 400, sim.ErrQueryParam("bill_date", "", "必须填写账单日期bill_date")
	}
	if billType == "" {
		billType = sim.BillTypeAll
	}
	info, err := s.store.TradeBill(billDate, billType, q.Get("tar_type"), m.MchID, s.baseURL(r), time.Now())
	if err != nil {
		return err.Status, err
	}
	return 200, info
}

// downloadBill 处理 GET /v3/billdownload/file?token=...。
// 这个应答没有签名头；地址无效或过期返回 INVALID_REQUEST，换了商户下载返回 NO_AUTH。
func (s *Server) downloadBill(r *http.Request, _ string, _ []byte, m *sim.Merchant) (int, any) {
	download, status := s.store.BillDownload(r.URL.Query().Get("token"), m.MchID, time.Now())
	switch status {
	case sim.BillStatusInvalid:
		return 400, sim.ErrInvalidRequest("参数错误，请按第一步申请账单的API指引，重新获取账单地址后再请求")
	case sim.BillStatusNoAuth:
		return 403, sim.NewError(403, "NO_AUTH", "权限异常，请检查本次请求的商户是否与第一步申请账单API的请求商户一致")
	}
	contentType := textContentType
	if download.GZIP {
		contentType = "application/x-gzip"
	}
	return 200, rawResponse{Body: download.Content, ContentType: contentType}
}
