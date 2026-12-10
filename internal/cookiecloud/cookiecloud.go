// Package cookiecloud 从自建 CookieCloud 服务取回浏览器同步的加密 Cookie，在本机
// 解密后按浏览器规则选出发往指定主机的 Cookie。
//
// 与 cookie-cloud skill 的 cookiecloud.py 行为一致：同一份配置文件
// （默认 ~/.config/cookie-cloud/config.json，字段 host / uuid / password / timeout），
// 环境变量 COOKIE_CLOUD_HOST / COOKIE_CLOUD_UUID / COOKIE_CLOUD_PASSWORD 优先；
// 支持 legacy（CryptoJS 口令模式）与 aes-128-cbc-fixed 两种加密方式。
//
// 解密结果只留在内存里：不写盘，错误信息也不包含任何 Cookie 值。
package cookiecloud

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Settings 是 CookieCloud 连接参数。
type Settings struct {
	Host     string
	UUID     string
	Password string
	Timeout  time.Duration
}

// DefaultConfigPath 返回默认配置路径 ~/.config/cookie-cloud/config.json。
func DefaultConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = os.Getenv("HOME")
	}
	return filepath.Join(home, ".config", "cookie-cloud", "config.json")
}

// envNames 是可覆盖配置文件的环境变量（与 cookiecloud.py 一致）。
var envNames = map[string]string{
	"host":     "COOKIE_CLOUD_HOST",
	"uuid":     "COOKIE_CLOUD_UUID",
	"password": "COOKIE_CLOUD_PASSWORD",
}

var localSuffixes = []string{".local", ".lan", ".internal", ".home.arpa"}

// LoadSettings 读取配置文件（不存在时只用环境变量），环境变量优先。
// 配置文件含密码，权限必须是 0600（与 cookiecloud.py 一致）。
func LoadSettings(path string) (*Settings, error) {
	raw := map[string]any{}
	fi, err := os.Stat(path)
	switch {
	case err == nil:
		if fi.Mode().Perm()&0o077 != 0 {
			return nil, fmt.Errorf("CookieCloud 配置文件含密码，权限必须是 0600：chmod 600 %s", path)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("读取 CookieCloud 配置失败：%w", err)
		}
		if err := json.Unmarshal(data, &raw); err != nil {
			return nil, fmt.Errorf("CookieCloud 配置不是有效的 JSON 对象：%s", path)
		}
	case !os.IsNotExist(err):
		return nil, fmt.Errorf("读取 CookieCloud 配置失败：%w", err)
	}

	get := func(key string) string {
		if v := os.Getenv(envNames[key]); v != "" {
			return v
		}
		s, _ := raw[key].(string)
		return s
	}
	s := &Settings{
		Host:     strings.TrimRight(strings.TrimSpace(get("host")), "/"),
		UUID:     get("uuid"),
		Password: get("password"),
		Timeout:  10 * time.Second,
	}
	var missing []string
	for _, kv := range [][2]string{{"host", s.Host}, {"uuid", s.UUID}, {"password", s.Password}} {
		if strings.TrimSpace(kv[1]) == "" {
			missing = append(missing, kv[0])
		}
	}
	if len(missing) == 0 && strings.Contains(s.Password, "REPLACE") {
		missing = append(missing, "password")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("缺少 CookieCloud 配置：%s；在 %s 填写，或设置 COOKIE_CLOUD_* 环境变量", strings.Join(missing, ", "), path)
	}
	if t, ok := raw["timeout"]; ok {
		f, ok := t.(float64)
		if !ok || f <= 0 {
			return nil, errors.New("CookieCloud 配置的 timeout 必须是正数")
		}
		s.Timeout = time.Duration(f * float64(time.Second))
	}
	u, err := url.Parse(s.Host)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("CookieCloud host 必须是完整的 http(s) 地址，例如 http://192.168.50.31:18088")
	}
	if u.Scheme == "http" && !isLocal(u.Hostname()) {
		return nil, errors.New("CookieCloud 非局域网地址必须使用 HTTPS")
	}
	if strings.Contains(s.UUID, "/") || s.UUID == "." || s.UUID == ".." {
		return nil, errors.New("CookieCloud uuid 格式不正确")
	}
	return s, nil
}

// isLocal 判断主机是否在局域网内（允许用 http 访问）。
func isLocal(host string) bool {
	if host == "localhost" {
		return true
	}
	for _, suf := range localSuffixes {
		if strings.HasSuffix(host, suf) {
			return true
		}
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return addr.IsPrivate() || addr.IsLoopback()
}

// Cookie 是浏览器扩展同步上来的一条 Cookie（只解析用得到的字段）。
type Cookie struct {
	Name           string   `json:"name"`
	Value          string   `json:"value"`
	Domain         string   `json:"domain"`
	Path           string   `json:"path"`
	HostOnly       *bool    `json:"hostOnly"`
	Session        bool     `json:"session"`
	ExpirationDate *float64 `json:"expirationDate"`
}

// Payload 是解密后的同步数据。
type Payload struct {
	CookieData map[string]json.RawMessage `json:"cookie_data"`
}

// Fetch 从服务端取回加密数据并在本机解密。
func Fetch(ctx context.Context, s *Settings) (*Payload, error) {
	ctx, cancel := context.WithTimeout(ctx, s.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.Host+"/get/"+url.PathEscape(s.UUID), nil)
	if err != nil {
		return nil, fmt.Errorf("构造 CookieCloud 请求失败：%w", err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("无法连接 CookieCloud 服务 %s", s.Host)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, fmt.Errorf("读取 CookieCloud 响应失败：%w", err)
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, errors.New("CookieCloud 服务端没有该 UUID 的数据；先在浏览器扩展里手动同步一次")
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("CookieCloud 服务返回 HTTP %d", resp.StatusCode)
	}
	var data struct {
		Encrypted  *string `json:"encrypted"`
		CryptoType string  `json:"crypto_type"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, errors.New("CookieCloud 响应不是有效 JSON")
	}
	if data.Encrypted == nil {
		return nil, errors.New("CookieCloud 响应缺少 encrypted 字段")
	}
	return Decrypt(*data.Encrypted, data.CryptoType, s.UUID, s.Password)
}

// deriveKey 与浏览器扩展一致：md5(uuid + "-" + password) 的十六进制前 16 位。
func deriveKey(uuid, password string) []byte {
	sum := md5.Sum([]byte(uuid + "-" + password))
	return []byte(hex.EncodeToString(sum[:])[:16])
}

var errDecrypt = errors.New("CookieCloud 解密失败：密码或 UUID 不正确，或数据已损坏")

// Decrypt 解密同步数据。legacy 为 CryptoJS 口令模式（OpenSSL Salted__ +
// EVP_BytesToKey/MD5，AES-256-CBC）；aes-128-cbc-fixed 为 AES-128-CBC、全零 IV。
func Decrypt(encrypted, cryptoType, uuid, password string) (*Payload, error) {
	key := deriveKey(uuid, password)
	raw, err := base64.StdEncoding.DecodeString(encrypted)
	if err != nil {
		return nil, errDecrypt
	}
	var plain []byte
	switch cryptoType {
	case "aes-128-cbc-fixed":
		plain, err = cbcDecrypt(key, make([]byte, aes.BlockSize), raw)
	case "", "legacy":
		if len(raw) < 32 || string(raw[:8]) != "Salted__" {
			return nil, errDecrypt
		}
		k, iv := evpBytesToKey(key, raw[8:16])
		plain, err = cbcDecrypt(k, iv, raw[16:])
	default:
		return nil, fmt.Errorf("不支持的 CookieCloud 加密方式：%s", cryptoType)
	}
	if err != nil {
		return nil, errDecrypt
	}
	var p Payload
	if err := json.Unmarshal(plain, &p); err != nil {
		return nil, errDecrypt
	}
	if p.CookieData == nil {
		return nil, errors.New("CookieCloud 解密后的数据缺少 cookie_data")
	}
	return &p, nil
}

// evpBytesToKey 是 OpenSSL EVP_BytesToKey（MD5、1 轮），派生 32 字节 key + 16 字节 IV。
func evpBytesToKey(pass, salt []byte) (key, iv []byte) {
	var derived, block []byte
	for len(derived) < 48 {
		h := md5.New()
		h.Write(block)
		h.Write(pass)
		h.Write(salt)
		block = h.Sum(nil)
		derived = append(derived, block...)
	}
	return derived[:32], derived[32:48]
}

func cbcDecrypt(key, iv, data []byte) ([]byte, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data)%aes.BlockSize != 0 {
		return nil, errDecrypt
	}
	out := make([]byte, len(data))
	cipher.NewCBCDecrypter(b, iv).CryptBlocks(out, data)
	n := int(out[len(out)-1])
	if n == 0 || n > aes.BlockSize || !bytes.Equal(out[len(out)-n:], bytes.Repeat([]byte{byte(n)}, n)) {
		return nil, errDecrypt
	}
	return out[:len(out)-n], nil
}

// cookies 展开所有分组中的有效 Cookie（容错：跳过格式异常的分组/条目）。
func (p *Payload) cookies() []Cookie {
	var out []Cookie
	for _, raw := range p.CookieData {
		var group []json.RawMessage
		if json.Unmarshal(raw, &group) != nil {
			continue
		}
		for _, item := range group {
			var c Cookie
			if json.Unmarshal(item, &c) == nil && c.Name != "" {
				out = append(out, c)
			}
		}
	}
	return out
}

func expired(c Cookie, now float64) bool {
	return c.ExpirationDate != nil && !c.Session && *c.ExpirationDate <= now
}

func domainMatches(c Cookie, host string) bool {
	domain := strings.ToLower(c.Domain)
	bare := strings.TrimLeft(domain, ".")
	if bare == "" {
		return false
	}
	// Chrome 导出的 hostOnly 优先；缺失时按前导点判断
	hostOnly := !strings.HasPrefix(domain, ".")
	if c.HostOnly != nil {
		hostOnly = *c.HostOnly
	}
	return host == bare || (!hostOnly && strings.HasSuffix(host, "."+bare))
}

func pathMatches(c Cookie, path string) bool {
	cp := c.Path
	if cp == "" {
		cp = "/"
	}
	return path == cp || strings.HasPrefix(path, strings.TrimRight(cp, "/")+"/")
}

// MissingError 表示指定名称的 Cookie 不存在或已过期。
type MissingError struct {
	Host    string
	Missing []string
}

func (e *MissingError) Error() string {
	return fmt.Sprintf("CookieCloud 里没有 %s 的 Cookie %s（或已过期）：请在浏览器登录该站，再在 CookieCloud 扩展里同步",
		e.Host, strings.Join(e.Missing, ", "))
}

// Header 按浏览器规则选出发往 host/path 的 Cookie，拼成 Cookie 请求头
// （"k=v; k2=v2"）。names 非空时只取这些名称、按给定顺序输出，缺任一个即报错；
// 同名时取域名、路径更具体的那个。
func (p *Payload) Header(host, path string, names ...string) (string, error) {
	host = strings.TrimRight(strings.ToLower(strings.TrimSpace(host)), ".")
	if path == "" {
		path = "/"
	}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	now := float64(time.Now().Unix())
	type ranked struct {
		c          Cookie
		dlen, plen int
	}
	chosen := map[string]ranked{}
	for _, c := range p.cookies() {
		if expired(c, now) || !domainMatches(c, host) || !pathMatches(c, path) {
			continue
		}
		if len(want) > 0 && !want[c.Name] {
			continue
		}
		r := ranked{c, len(strings.TrimLeft(c.Domain, ".")), len(c.Path)}
		if old, ok := chosen[c.Name]; !ok || r.dlen > old.dlen || (r.dlen == old.dlen && r.plen > old.plen) {
			chosen[c.Name] = r
		}
	}
	order := names
	if len(order) == 0 {
		for n := range chosen {
			order = append(order, n)
		}
		sort.Strings(order)
	}
	var missing []string
	parts := make([]string, 0, len(order))
	for _, n := range order {
		r, ok := chosen[n]
		if !ok {
			missing = append(missing, n)
			continue
		}
		parts = append(parts, n+"="+r.c.Value)
	}
	if len(missing) > 0 {
		return "", &MissingError{Host: host, Missing: missing}
	}
	if len(parts) == 0 {
		return "", fmt.Errorf("CookieCloud 里没有 %s 可用的 Cookie：检查扩展的同步域名设置并重新同步", host)
	}
	return strings.Join(parts, "; "), nil
}
