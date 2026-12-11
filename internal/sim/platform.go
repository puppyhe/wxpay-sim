package sim

import (
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Platform 是模拟器扮演的「微信支付平台」持有的签名密钥。
// 平台证书模式与微信支付公钥模式各一把，首次启动时生成并落盘，保证序列号跨重启稳定。
type Platform struct {
	CertSerial          string `json:"cert_serial"`        // 平台证书序列号，应答头 Wechatpay-Serial 使用
	CertPEM             string `json:"cert_pem"`           // 平台证书（公开），由 GET /v3/certificates 下发
	CertPrivateKeyPEM   string `json:"cert_private_key"`   // 平台证书对应私钥（仅模拟器持有）
	PublicKeyID         string `json:"public_key_id"`      // 微信支付公钥 ID，形如 PUB_KEY_ID_0114...
	PublicKeyValuePEM   string `json:"public_key_pem"`     // 微信支付公钥（公开），交给商户项目用于验签
	PublicKeyPrivatePEM string `json:"public_key_private"` // 公钥对应的私钥（仅模拟器持有）

	certKey       *rsa.PrivateKey
	publicKey     *rsa.PrivateKey
	certNotBefore time.Time
	certExpireAt  time.Time
}

// SigningKey 是一次签名所用的平台密钥。
type SigningKey struct {
	Serial string
	Key    *rsa.PrivateKey
}

// NewPlatform 生成平台证书与微信支付公钥两套密钥。
func NewPlatform() (*Platform, error) {
	now := time.Now()
	certKey, err := GenerateRSAKey()
	if err != nil {
		return nil, err
	}
	pubKey, err := GenerateRSAKey()
	if err != nil {
		return nil, err
	}
	subject := pkix.Name{
		Country:            []string{"CN"},
		Province:           []string{"Guangdong"},
		Locality:           []string{"Shenzhen"},
		Organization:       []string{"Tenpay"},
		OrganizationalUnit: []string{"WeChatPay"},
		CommonName:         "WeChat Pay Simulator",
	}
	const validity = 10 * 365 * 24 * time.Hour
	certPEM, serial, err := issueCertificate(certKey, subject, now, validity)
	if err != nil {
		return nil, err
	}
	return &Platform{
		CertSerial:          serial,
		CertPEM:             certPEM,
		CertPrivateKeyPEM:   EncodePrivateKeyPEM(certKey),
		PublicKeyID:         "PUB_KEY_ID_0114" + randomDigits(27),
		PublicKeyValuePEM:   EncodePublicKeyPEM(&pubKey.PublicKey),
		PublicKeyPrivatePEM: EncodePrivateKeyPEM(pubKey),
		certKey:             certKey,
		publicKey:           pubKey,
		certNotBefore:       now.Add(-10 * time.Minute),
		certExpireAt:        now.Add(validity),
	}, nil
}

// finish 解析 PEM 字段，恢复内存中的密钥对象。
func (p *Platform) finish() error {
	certKey, err := ParsePrivateKeyPEM([]byte(p.CertPrivateKeyPEM))
	if err != nil {
		return fmt.Errorf("解析平台证书私钥失败: %w", err)
	}
	pubKey, err := ParsePrivateKeyPEM([]byte(p.PublicKeyPrivatePEM))
	if err != nil {
		return fmt.Errorf("解析微信支付公钥私钥失败: %w", err)
	}
	block, _ := pem.Decode([]byte(p.CertPEM))
	if block == nil {
		return errors.New("平台证书 PEM 无法解码")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return fmt.Errorf("解析平台证书失败: %w", err)
	}
	p.certKey, p.publicKey = certKey, pubKey
	p.certNotBefore, p.certExpireAt = cert.NotBefore, cert.NotAfter
	return nil
}

// CertValidity 返回平台证书的有效期，用于 GET /v3/certificates 的应答。
func (p *Platform) CertValidity() (from, to time.Time) {
	return p.certNotBefore, p.certExpireAt
}

// SigningKey 选择签名密钥：优先遵循请求头 Wechatpay-Serial 声明的序列号，
// 否则按当前模式（cert / public_key）选择。
func (p *Platform) SigningKey(serialHint, mode string) SigningKey {
	switch serialHint {
	case p.CertSerial:
		return SigningKey{Serial: p.CertSerial, Key: p.certKey}
	case p.PublicKeyID:
		return SigningKey{Serial: p.PublicKeyID, Key: p.publicKey}
	}
	if mode == ModePublicKey {
		return SigningKey{Serial: p.PublicKeyID, Key: p.publicKey}
	}
	return SigningKey{Serial: p.CertSerial, Key: p.certKey}
}

// PlatformInfo 是对外展示的平台密钥信息，只包含可公开的部分。
type PlatformInfo struct {
	Mode         string    `json:"mode"`
	CertSerial   string    `json:"cert_serial"`
	CertPEM      string    `json:"cert_pem"`
	CertExpireAt time.Time `json:"cert_expire_at"`
	PublicKeyID  string    `json:"public_key_id"`
	PublicKeyPEM string    `json:"public_key_pem"`
}

// Info 返回当前模式下可公开的平台密钥信息。
func (p *Platform) Info(mode string) PlatformInfo {
	return PlatformInfo{
		Mode:         mode,
		CertSerial:   p.CertSerial,
		CertPEM:      p.CertPEM,
		CertExpireAt: p.certExpireAt,
		PublicKeyID:  p.PublicKeyID,
		PublicKeyPEM: p.PublicValuePEM(),
	}
}

// CertPublicKeyPEM 返回平台证书的公钥。
func (p *Platform) CertPublicKeyPEM() string {
	return EncodePublicKeyPEM(&p.certKey.PublicKey)
}

// PublicValuePEM 返回「微信支付公钥」。
func (p *Platform) PublicValuePEM() string {
	return p.PublicKeyValuePEM
}

// LoadPlatform 从 dataDir/platform.json 读取平台密钥，不存在时生成新的。
func LoadPlatform(dataDir string) (*Platform, error) {
	path := filepath.Join(dataDir, "platform.json")
	data, err := os.ReadFile(path)
	if err == nil {
		var p Platform
		if err := json.Unmarshal(data, &p); err != nil {
			return nil, fmt.Errorf("平台密钥文件 %s 已损坏: %w", path, err)
		}
		if err := p.finish(); err != nil {
			return nil, err
		}
		return &p, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	p, err := NewPlatform()
	if err != nil {
		return nil, err
	}
	blob, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := WriteFile(path, blob, 0o600); err != nil {
		return nil, err
	}
	return p, nil
}
