package crypto

import (
	"crypto/aes"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"fmt"
)

// 加密相关的密钥常量
const (
	AppTokenSecret2 = "18comicAPPContent" // 用于特殊接口
	AppDataSecret   = "185Hcomic3PAPP7R"
)

// MD5Hex 计算字符串的 MD5 哈希值并返回十六进制字符串
func MD5Hex(s string) string {
	h := md5.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

// 业务接口：ts 用毫秒，token = md5(ts + version)
func TokenAndTokenParam(ts int64, version string) (string, string) {
	return TokenAndTokenParamWithSeed(ts, version, version)
}

// /setting 这类接口不一样：ts 用秒，token = md5(ts + AppDataSecret)
func TokenAndTokenParamWithSeed(ts int64, version, seed string) (string, string) {
	tokenparam := fmt.Sprintf("%d,%s", ts, version)
	token := MD5Hex(fmt.Sprintf("%d%s", ts, seed))

	return token, tokenparam
}

func DecodeBase64ECBPKCS7(data, key string) (string, error) {
	ciphertext, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return "", fmt.Errorf("base64 decode failed: %w", err)
	}

	plaintext, err := aesECBDecrypt(ciphertext, []byte(key))
	if err != nil {
		return "", fmt.Errorf("aes decrypt failed: %w", err)
	}

	plaintext, err = removePKCS7Padding(plaintext)
	if err != nil {
		return "", fmt.Errorf("pkcs7 unpad failed: %w", err)
	}

	return string(plaintext), nil
}

// DecodeRespDataWithSeeds 解密 API 响应数据，依次尝试 seeds，不传时用 AppDataSecret
// data 是 Base64 编码的密文，ts 必须与请求时使用的时间戳一致
//
// 上游使用 AES-ECB + PKCS7 padding，没有随机 IV，也不提供完整性校验，这里只为兼容上游协议
// 除非上游改用别的协议，否则不要换成 AES-GCM 或追加完整性校验，否则无法与真实 API 互通
func DecodeRespDataWithSeeds(data string, ts int64, seeds ...string) (string, error) {
	if len(seeds) == 0 {
		seeds = []string{AppDataSecret}
	}

	var lastErr error
	for _, seed := range seeds {
		key := MD5Hex(fmt.Sprintf("%d%s", ts, seed))
		plaintext, err := DecodeBase64ECBPKCS7(data, key)
		if err == nil {
			return plaintext, nil
		}
		lastErr = err
	}

	return "", fmt.Errorf("all response decrypt seeds failed: %w", lastErr)
}

// aesECBDecrypt AES-ECB 模式解密。
// 仅用于兼容上游 JM API 既定响应协议；ECB 不应作为新协议设计选择。
// Go 标准库不直接支持 ECB 模式，需要手动实现。
func aesECBDecrypt(ciphertext, key []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}

	if len(ciphertext)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("ciphertext is not a multiple of the block size")
	}

	plaintext := make([]byte, len(ciphertext))

	// ECB 模式：每个块独立解密
	for i := 0; i < len(ciphertext); i += aes.BlockSize {
		block.Decrypt(plaintext[i:i+aes.BlockSize], ciphertext[i:i+aes.BlockSize])
	}

	return plaintext, nil
}

// removePKCS7Padding 移除 PKCS7 填充
func removePKCS7Padding(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("pkcs7 padding: empty plaintext")
	}

	// 最后一个字节表示填充的长度
	padding := int(data[len(data)-1])

	// 验证填充是否有效
	if padding == 0 || padding > len(data) || padding > aes.BlockSize {
		return nil, fmt.Errorf("pkcs7 padding: invalid padding length %d", padding)
	}

	// 检查填充字节是否都相同
	for i := len(data) - padding; i < len(data); i++ {
		if data[i] != byte(padding) {
			return nil, fmt.Errorf("pkcs7 padding: invalid padding byte")
		}
	}

	return data[:len(data)-padding], nil
}
