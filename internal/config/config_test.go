package config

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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain 把 HOME 指到临时目录并清掉相关环境变量：任何用例都碰不到真实的
// ~/.config/reedferry 与 ~/.config/cookie-cloud。
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "reedferry-config-test-")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	for _, k := range []string{EnvPath, "COOKIE_CLOUD_HOST", "COOKIE_CLOUD_UUID", "COOKIE_CLOUD_PASSWORD"} {
		os.Unsetenv(k)
	}
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

// 读取仓库内的 testdata/config.json：host / account / ~ 展开
func TestLoadTestdata(t *testing.T) {
	c, err := Load(filepath.Join("testdata", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Host != "https://jms.example.test" || c.Account != "ubuntu" || c.Cookie != "" {
		t.Errorf("config = %+v", c)
	}
	if c.HostName() != "jms.example.test" {
		t.Errorf("HostName = %q", c.HostName())
	}
	want := filepath.Join(os.Getenv("HOME"), "cookie-cloud.json")
	if c.CookieCloudPath() != want {
		t.Errorf("CookieCloudPath = %q, want %q", c.CookieCloudPath(), want)
	}
}

func TestPathPrecedence(t *testing.T) {
	home := os.Getenv("HOME")
	if got := Path(""); got != filepath.Join(home, ".config", "reedferry", "config.json") {
		t.Errorf("default: %q", got)
	}
	t.Setenv(EnvPath, "/tmp/env.json")
	if got := Path(""); got != "/tmp/env.json" {
		t.Errorf("env: %q", got)
	}
	if got := Path("~/flag.json"); got != filepath.Join(home, "flag.json") {
		t.Errorf("flag: %q", got)
	}
}

func writeFile(t *testing.T, body string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadErrors(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "none.json"))
	if !errors.Is(err, ErrNotConfigured) || !strings.Contains(err.Error(), `"host"`) {
		t.Errorf("missing file: %v", err)
	}
	cases := map[string]struct {
		body string
		mode os.FileMode
		want string
	}{
		"no host":      {`{}`, 0o600, "缺少 host"},
		"bad host":     {`{"host":"jms.example.test"}`, 0o600, "http(s)"},
		"bad json":     {`{`, 0o600, "解析配置"},
		"cookie perm":  {`{"host":"https://jms.example.test","cookie":"jms_sessionid=a"}`, 0o644, "0600"},
		"cookie 0600 ": {`{"host":"https://jms.example.test","cookie":"jms_sessionid=a"}`, 0o600, ""},
	}
	for name, c := range cases {
		_, err := Load(writeFile(t, c.body, c.mode))
		if c.want == "" {
			if err != nil {
				t.Errorf("%s: unexpected %v", name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want %q, got %v", name, c.want, err)
		}
	}
}

// 配置里有 cookie：直接使用，不访问 CookieCloud
func TestResolveCookieStatic(t *testing.T) {
	c, err := Load(writeFile(t, `{"host":"https://jms.example.test","cookie":"jms_sessionid=a; jms_csrftoken=b","cookiecloud_config":"/nonexistent"}`, 0o600))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ResolveCookie(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.CookieSource != SourceConfig || c.CSRF() != "b" {
		t.Errorf("source=%s csrf=%q", c.CookieSource, c.CSRF())
	}
	if !strings.Contains(c.ReloginHint(), c.Path) {
		t.Errorf("hint should point to config file: %q", c.ReloginHint())
	}
}

// encryptFixed 按 aes-128-cbc-fixed 加密（浏览器扩展的另一种模式），用于构造 fake CookieCloud。
func encryptFixed(t *testing.T, uuid, password string, plain []byte) string {
	t.Helper()
	sum := md5.Sum([]byte(uuid + "-" + password))
	b, err := aes.NewCipher([]byte(hex.EncodeToString(sum[:])[:16]))
	if err != nil {
		t.Fatal(err)
	}
	n := aes.BlockSize - len(plain)%aes.BlockSize
	data := append(plain, bytes.Repeat([]byte{byte(n)}, n)...)
	out := make([]byte, len(data))
	cipher.NewCBCEncrypter(b, make([]byte, aes.BlockSize)).CryptBlocks(out, data)
	return base64.StdEncoding.EncodeToString(out)
}

// cookie 为空：从 CookieCloud 取 jms_sessionid / jms_csrftoken，按 JumpServer 主机名匹配
func TestResolveCookieFromCookieCloud(t *testing.T) {
	payload := `{"cookie_data":{"127.0.0.1":[
	  {"name":"jms_csrftoken","value":"csrf","domain":"127.0.0.1","path":"/"},
	  {"name":"jms_sessionid","value":"sess","domain":"127.0.0.1","path":"/"},
	  {"name":"other","value":"x","domain":"127.0.0.1","path":"/"}]}}`
	enc := encryptFixed(t, "u", "p", []byte(payload))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"encrypted": enc, "crypto_type": "aes-128-cbc-fixed"})
	}))
	defer srv.Close()

	cc := writeFile(t, `{"host":"`+srv.URL+`","uuid":"u","password":"p"}`, 0o600)
	c, err := Load(writeFile(t, `{"host":"http://127.0.0.1:8080","cookiecloud_config":"`+cc+`"}`, 0o644))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ResolveCookie(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.Cookie != "jms_sessionid=sess; jms_csrftoken=csrf" || c.CookieSource != SourceCookieCloud {
		t.Errorf("cookie=%q source=%s", c.Cookie, c.CookieSource)
	}
	if !strings.Contains(c.ReloginHint(), "CookieCloud") {
		t.Errorf("hint: %q", c.ReloginHint())
	}

	// CookieCloud 配置缺失：报错且 Cookie 清空
	c.CookieCloudConfig = filepath.Join(t.TempDir(), "missing.json")
	if err := c.ResolveCookie(context.Background()); err == nil || c.Cookie != "" {
		t.Errorf("missing cookiecloud config: err=%v cookie=%q", err, c.Cookie)
	}
}

// ExtractCookie：从 Cookie 串提取指定键的值
func TestExtractCookie(t *testing.T) {
	raw := "sessionid=abc123; jms_csrftoken=CSRF-TOKEN; csrftoken=other"
	if got := ExtractCookie(raw, "jms_csrftoken"); got != "CSRF-TOKEN" {
		t.Errorf("jms_csrftoken: got %q", got)
	}
	if got := ExtractCookie(raw, "sessionid"); got != "abc123" {
		t.Errorf("sessionid: got %q", got)
	}
	if got := ExtractCookie(raw, "missing"); got != "" {
		t.Errorf("missing key: got %q, want empty", got)
	}
}

// CSRF：取 jms_csrftoken（JumpServer 自定义 cookie 名，非 Django 默认 csrftoken）
func TestConfigCSRF(t *testing.T) {
	c := &Config{Cookie: "sessionid=abc; jms_csrftoken=REAL-CSRF; csrftoken=dummy"}
	if got := c.CSRF(); got != "REAL-CSRF" {
		t.Errorf("CSRF: got %q, want REAL-CSRF", got)
	}
	if got := (&Config{Cookie: "sessionid=abc; csrftoken=dummy"}).CSRF(); got != "" {
		t.Errorf("CSRF without jms_csrftoken: got %q, want empty", got)
	}
}
