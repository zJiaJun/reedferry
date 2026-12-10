// Package config 读取 reedferry 配置并解析 JumpServer 登录态。
//
// 配置文件默认 ~/.config/reedferry/config.json，可用 --config 或环境变量
// REEDFERRY_CONFIG 指定。程序只读配置、从不写配置。
//
// 登录态来源：配置里 cookie 有值就直接用；为空时从 CookieCloud 取
// jms_sessionid / jms_csrftoken（CookieCloud 配置默认 ~/.config/cookie-cloud/config.json，
// 可用 cookiecloud_config 指定）。从 CookieCloud 取到的 Cookie 只留在内存里。
package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"reedferry/internal/cookiecloud"
)

// EnvPath 是指定配置文件路径的环境变量。
const EnvPath = "REEDFERRY_CONFIG"

// CookieNames 是 JumpServer 会话需要的 Cookie（API 用 jms_sessionid 鉴权，
// connection-token 接口需要 jms_csrftoken 作为 X-CSRFToken）。
var CookieNames = []string{"jms_sessionid", "jms_csrftoken"}

// 登录态来源（Config.CookieSource）。
const (
	SourceConfig      = "config"
	SourceCookieCloud = "cookiecloud"
)

// ErrNotConfigured 表示配置文件不存在。
var ErrNotConfigured = errors.New("未找到配置文件")

// Example 是配置文件示例，用于缺失配置时的提示。
const Example = `{
  "host": "https://your-jumpserver.example.com",
  "account": "ubuntu"
}`

// Config 是本地配置文件结构。
type Config struct {
	Host              string `json:"host"`                         // JumpServer 地址
	Account           string `json:"account,omitempty"`            // 默认账号（username），可被 --account 覆盖
	Cookie            string `json:"cookie,omitempty"`             // 静态 Cookie；为空时从 CookieCloud 取
	CookieCloudConfig string `json:"cookiecloud_config,omitempty"` // CookieCloud 配置路径；为空用默认路径

	Path         string `json:"-"` // 实际读取的配置文件路径
	CookieSource string `json:"-"` // 当前 Cookie 的来源：config / cookiecloud
	staticCookie string // 配置文件里的原始 cookie（ResolveCookie 重新解析时使用）
}

// DefaultPath 返回默认配置路径 $HOME/.config/reedferry/config.json。
func DefaultPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = os.Getenv("HOME")
	}
	return filepath.Join(home, ".config", "reedferry", "config.json")
}

// Path 按优先级返回配置路径：override（--config）> $REEDFERRY_CONFIG > 默认路径。
func Path(override string) string {
	if override != "" {
		return expandHome(override)
	}
	if p := os.Getenv(EnvPath); p != "" {
		return expandHome(p)
	}
	return DefaultPath()
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[1:])
		}
	}
	return p
}

// Load 读取并校验配置；文件不存在时返回包装了 ErrNotConfigured 的错误（含示例）。
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w：%s\n请创建该文件（权限 0600），示例：\n%s", ErrNotConfigured, path, Example)
		}
		return nil, fmt.Errorf("读取配置失败：%w", err)
	}
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("解析配置 %s 失败：%w", path, err)
	}
	c.Path = path
	c.Host = strings.TrimSpace(c.Host)
	if c.Host == "" {
		return nil, fmt.Errorf("配置 %s 缺少 host", path)
	}
	if u, err := url.Parse(c.Host); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("配置 %s 的 host 必须是完整的 http(s) 地址，例如 https://your-jumpserver.example.com", path)
	}
	c.Cookie = strings.TrimSpace(c.Cookie)
	if c.Cookie != "" {
		// 配置里存了 Cookie：等价于登录态，要求 0600
		if fi, err := os.Stat(path); err == nil && fi.Mode().Perm()&0o077 != 0 {
			return nil, fmt.Errorf("配置 %s 含 Cookie，权限必须是 0600：chmod 600 %s", path, path)
		}
	}
	c.staticCookie = c.Cookie
	if c.CookieCloudConfig != "" {
		c.CookieCloudConfig = expandHome(c.CookieCloudConfig)
	}
	return &c, nil
}

// HostName 返回 JumpServer 地址的主机名（用于匹配 Cookie 域名）。
func (c *Config) HostName() string {
	u, err := url.Parse(c.Host)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// CookieCloudPath 返回 CookieCloud 配置路径。
func (c *Config) CookieCloudPath() string {
	if c.CookieCloudConfig != "" {
		return c.CookieCloudConfig
	}
	return cookiecloud.DefaultConfigPath()
}

// ResolveCookie 解析登录态并写入 c.Cookie（仅内存）：配置里 cookie 有值就用它，
// 否则从 CookieCloud 取 jms_sessionid / jms_csrftoken。可重复调用（reload）。
func (c *Config) ResolveCookie(ctx context.Context) error {
	if c.staticCookie != "" {
		c.Cookie = c.staticCookie
		c.CookieSource = SourceConfig
		return nil
	}
	c.Cookie = ""
	c.CookieSource = SourceCookieCloud
	s, err := cookiecloud.LoadSettings(c.CookieCloudPath())
	if err != nil {
		return err
	}
	p, err := cookiecloud.Fetch(ctx, s)
	if err != nil {
		return err
	}
	cookie, err := p.Header(c.HostName(), "/", CookieNames...)
	if err != nil {
		return err
	}
	c.Cookie = cookie
	return nil
}

// ReloginHint 返回登录态失效时的处理提示（按 Cookie 来源区分）。
func (c *Config) ReloginHint() string {
	if c.CookieSource == SourceConfig {
		return fmt.Sprintf("请在浏览器重新登录 JumpServer，把新的 Cookie 填入 %s", c.Path)
	}
	return "请在 Chrome 重新登录 JumpServer，并在 CookieCloud 扩展里同步"
}

// CSRF 返回 Cookie 串中的 jms_csrftoken。
//
// JumpServer 自定义了 CSRF 的 cookie 名（jms_csrftoken），与 Django 默认的
// csrftoken 不同——connection-token 接口校验 X-CSRFToken 头，用 csrftoken 会报
// 'token from header incorrect'（实测结论，见设计文档附录 D V3）。
func (c *Config) CSRF() string {
	return ExtractCookie(c.Cookie, "jms_csrftoken")
}

// ExtractCookie 从 "k=v; k2=v2" 格式的 Cookie 串中提取指定键的值；
// 键不存在或格式异常返回空串。
func ExtractCookie(raw, name string) string {
	for _, part := range strings.Split(raw, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok && k == name {
			return v
		}
	}
	return ""
}
