package sim

import (
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"time"
)

// 与微信支付保持一致的算法常量。
const (
	// SignatureType 请求/应答/回调使用的签名算法标识。
	SignatureType = "WECHATPAY2-SHA256-RSA2048"
	// AEADAesGcm 回调报文与平台证书使用的加密算法标识。
	AEADAesGcm = "AEAD_AES_256_GCM"
	// APIv3KeyLen APIv3 密钥固定长度（AES-256 要求 32 字节）。
	APIv3KeyLen = 32
)

const (
	hexAlphabet   = "0123456789abcdef"
	digitAlphabet = "0123456789"
	// nonceAlphabet 签名随机串字符集，与官方 SDK 一致。
	nonceAlphabet = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
)

func randomFrom(alphabet string, n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand 失败属于不可恢复的系统故障。
		panic(fmt.Sprintf("crypto/rand: %v", err))
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

func randomHex(n int) string    { return randomFrom(hexAlphabet, n) }
func randomDigits(n int) string { return randomFrom(digitAlphabet, n) }
func randomNonce(n int) string  { return randomFrom(nonceAlphabet, n) }

// NewNonce 生成签名用的随机串，与官方 SDK 一样只包含大小写字母与数字。
func NewNonce(n int) string { return randomNonce(n) }

// SignSHA256WithRSA 用私钥对 message 做 SHA256withRSA 签名，返回 base64 结果。
func SignSHA256WithRSA(key *rsa.PrivateKey, message string) (string, error) {
	hashed := sha256.Sum256([]byte(message))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, hashed[:])
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(sig), nil
}

// VerifySHA256WithRSA 校验 base64 编码的 SHA256withRSA 签名。
func VerifySHA256WithRSA(key *rsa.PublicKey, message, signature string) error {
	sig, err := base64.StdEncoding.DecodeString(signature)
	if err != nil {
		return fmt.Errorf("签名不是合法的 base64: %w", err)
	}
	hashed := sha256.Sum256([]byte(message))
	return rsa.VerifyPKCS1v15(key, crypto.SHA256, hashed[:], sig)
}

func newGCM(apiV3Key string) (cipher.AEAD, error) {
	if len(apiV3Key) != APIv3KeyLen {
		return nil, fmt.Errorf("APIv3 密钥长度必须为 %d 字节，当前为 %d", APIv3KeyLen, len(apiV3Key))
	}
	block, err := aes.NewCipher([]byte(apiV3Key))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// EncryptAES256GCM 使用 APIv3 密钥做 AES-256-GCM 加密，返回 12 字节随机串与 base64 密文。
func EncryptAES256GCM(apiV3Key, associatedData, plaintext string) (nonce, ciphertext string, err error) {
	gcm, err := newGCM(apiV3Key)
	if err != nil {
		return "", "", err
	}
	// 真实报文的 nonce 是 12 个字符的十六进制串，SDK 直接取其字节作为 GCM nonce。
	nonce = randomHex(gcm.NonceSize())
	sealed := gcm.Seal(nil, []byte(nonce), []byte(plaintext), []byte(associatedData))
	return nonce, base64.StdEncoding.EncodeToString(sealed), nil
}

// DecryptAES256GCM 使用 APIv3 密钥解密 AES-256-GCM 密文。
func DecryptAES256GCM(apiV3Key, associatedData, nonce, ciphertext string) (string, error) {
	gcm, err := newGCM(apiV3Key)
	if err != nil {
		return "", err
	}
	sealed, err := base64.StdEncoding.DecodeString(ciphertext)
	if err != nil {
		return "", err
	}
	plain, err := gcm.Open(nil, []byte(nonce), sealed, []byte(associatedData))
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func EncodePrivateKeyPEM(key *rsa.PrivateKey) string {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		panic(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func EncodePublicKeyPEM(key *rsa.PublicKey) string {
	der, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		panic(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func EncodeCertificatePEM(certDER []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}))
}

// ParsePrivateKeyPEM 解析 PKCS#1 / PKCS#8 格式的 RSA 私钥（商户私钥 apiclient_key.pem）。
func ParsePrivateKeyPEM(pemData []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemData)
	if block == nil {
		return nil, errors.New("PEM 内容无法解码")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	rsaKey, ok := key.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("不是 RSA 私钥")
	}
	return rsaKey, nil
}

// ParsePublicKeyPEM 解析公钥，支持 X.509 证书、PKIX 公钥、PKCS#1 公钥三种 PEM。
func ParsePublicKeyPEM(pemData []byte) (*rsa.PublicKey, string, error) {
	block, _ := pem.Decode(pemData)
	if block == nil {
		return nil, "", errors.New("PEM 内容无法解码")
	}
	if cert, err := x509.ParseCertificate(block.Bytes); err == nil {
		key, ok := cert.PublicKey.(*rsa.PublicKey)
		if !ok {
			return nil, "", errors.New("证书公钥不是 RSA")
		}
		return key, CertificateSerial(cert), nil
	}
	if key, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
		if rsaKey, ok := key.(*rsa.PublicKey); ok {
			return rsaKey, "", nil
		}
		return nil, "", errors.New("公钥不是 RSA")
	}
	if key, err := x509.ParsePKCS1PublicKey(block.Bytes); err == nil {
		return key, "", nil
	}
	return nil, "", errors.New("无法解析公钥")
}

// CertificateSerial 返回证书序列号（十六进制大写），与官方 SDK 的取法一致。
func CertificateSerial(cert *x509.Certificate) string {
	return fmt.Sprintf("%X", cert.SerialNumber.Bytes())
}

// issueCertificate 用 key 自签名一张 X.509 证书，序列号固定 20 字节，保证恰好是 40 位十六进制。
func issueCertificate(key *rsa.PrivateKey, subject pkix.Name, now time.Time, validity time.Duration) (certPEM, serial string, err error) {
	serialBytes := make([]byte, 20)
	if _, err := rand.Read(serialBytes); err != nil {
		return "", "", err
	}
	serialBytes[0] = serialBytes[0]&0x7f | 0x40
	tmpl := &x509.Certificate{
		SerialNumber:          new(big.Int).SetBytes(serialBytes),
		Subject:               subject,
		NotBefore:             now.Add(-10 * time.Minute),
		NotAfter:              now.Add(validity),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageContentCommitment | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return "", "", err
	}
	return EncodeCertificatePEM(der), fmt.Sprintf("%X", serialBytes), nil
}

// GenerateRSAKey 生成模拟器各角色统一使用的 RSA-2048 密钥。
func GenerateRSAKey() (*rsa.PrivateKey, error) {
	return rsa.GenerateKey(rand.Reader, 2048)
}
