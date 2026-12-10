package cookiecloud

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testUUID = "test-uuid"
	testPass = "test-pass"
)

func pkcs7(b []byte) []byte {
	n := aes.BlockSize - len(b)%aes.BlockSize
	return append(b, bytes.Repeat([]byte{byte(n)}, n)...)
}

func cbcEncrypt(t *testing.T, key, iv, plain []byte) []byte {
	t.Helper()
	b, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	data := pkcs7(plain)
	out := make([]byte, len(data))
	cipher.NewCBCEncrypter(b, iv).CryptBlocks(out, data)
	return out
}

// encryptLegacy 模拟浏览器扩展的 CryptoJS 口令模式加密。
func encryptLegacy(t *testing.T, plain []byte) string {
	t.Helper()
	salt := []byte("12345678")
	key, iv := evpBytesToKey(deriveKey(testUUID, testPass), salt)
	ct := cbcEncrypt(t, key, iv, plain)
	return base64.StdEncoding.EncodeToString(append(append([]byte("Salted__"), salt...), ct...))
}

func encryptFixed(t *testing.T, plain []byte) string {
	t.Helper()
	ct := cbcEncrypt(t, deriveKey(testUUID, testPass), make([]byte, aes.BlockSize), plain)
	return base64.StdEncoding.EncodeToString(ct)
}

const samplePayload = `{"cookie_data":{
  "18.139.14.203":[
    {"name":"jms_sessionid","value":"sess","domain":"18.139.14.203","path":"/","hostOnly":true,"session":true},
    {"name":"jms_csrftoken","value":"csrf","domain":"18.139.14.203","path":"/","hostOnly":true,"expirationDate":4102444800},
    {"name":"old","value":"x","domain":"18.139.14.203","path":"/","expirationDate":1000},
    {"name":"deep","value":"d","domain":"18.139.14.203","path":"/api"}
  ],
  "example.com":[
    {"name":"wide","value":"w","domain":".example.com","path":"/"},
    {"name":"wide","value":"narrow","domain":"a.example.com","path":"/"},
    {"name":"only","value":"o","domain":"example.com","path":"/","hostOnly":true}
  ],
  "broken":"not-a-list"
}}`

func TestDecryptLegacyAndFixed(t *testing.T) {
	for name, enc := range map[string]struct{ data, typ string }{
		"legacy":       {encryptLegacy(t, []byte(samplePayload)), ""},
		"legacy-named": {encryptLegacy(t, []byte(samplePayload)), "legacy"},
		"fixed":        {encryptFixed(t, []byte(samplePayload)), "aes-128-cbc-fixed"},
	} {
		p, err := Decrypt(enc.data, enc.typ, testUUID, testPass)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(p.CookieData) != 3 {
			t.Errorf("%s: cookie_data groups = %d", name, len(p.CookieData))
		}
	}
}

func TestDecryptWrongPassword(t *testing.T) {
	enc := encryptLegacy(t, []byte(samplePayload))
	_, err := Decrypt(enc, "", testUUID, "wrong")
	if !errors.Is(err, errDecrypt) {
		t.Fatalf("want errDecrypt, got %v", err)
	}
	if _, err := Decrypt(enc, "aes-256-gcm", testUUID, testPass); err == nil || !strings.Contains(err.Error(), "不支持") {
		t.Errorf("unknown crypto type: %v", err)
	}
}

func mustPayload(t *testing.T) *Payload {
	t.Helper()
	var p Payload
	if err := json.Unmarshal([]byte(samplePayload), &p); err != nil {
		t.Fatal(err)
	}
	return &p
}

func TestHeaderNamedOrderAndMissing(t *testing.T) {
	p := mustPayload(t)
	got, err := p.Header("18.139.14.203", "/", "jms_sessionid", "jms_csrftoken")
	if err != nil {
		t.Fatal(err)
	}
	if got != "jms_sessionid=sess; jms_csrftoken=csrf" {
		t.Errorf("header = %q", got)
	}
	// 过期的 Cookie 视为缺失；错误信息不含任何值
	_, err = p.Header("18.139.14.203", "/", "jms_sessionid", "old")
	var me *MissingError
	if !errors.As(err, &me) || len(me.Missing) != 1 || me.Missing[0] != "old" {
		t.Fatalf("want missing old, got %v", err)
	}
	if strings.Contains(err.Error(), "sess") {
		t.Error("error message leaks cookie value")
	}
}

func TestHeaderDomainAndPathRules(t *testing.T) {
	p := mustPayload(t)
	// 路径：/api 的 Cookie 只发往 /api 下
	if got, _ := p.Header("18.139.14.203", "/"); strings.Contains(got, "deep=") {
		t.Errorf("path / should not include /api cookie: %q", got)
	}
	if got, _ := p.Header("18.139.14.203", "/api/v1"); !strings.Contains(got, "deep=d") {
		t.Errorf("path /api/v1 should include deep: %q", got)
	}
	// 子域：.example.com 发往 a.example.com，同名取更具体的域名；hostOnly 不发往子域
	got, err := p.Header("a.example.com", "/")
	if err != nil {
		t.Fatal(err)
	}
	if got != "wide=narrow" {
		t.Errorf("a.example.com header = %q", got)
	}
	if got, _ := p.Header("example.com", "/"); got != "only=o; wide=w" {
		t.Errorf("example.com header = %q", got)
	}
	if _, err := p.Header("other.test", "/"); err == nil {
		t.Error("unknown host should error")
	}
}

func writeConfig(t *testing.T, body string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func clearEnv(t *testing.T) {
	for _, k := range envNames {
		t.Setenv(k, "")
	}
}

func TestLoadSettings(t *testing.T) {
	clearEnv(t)
	path := writeConfig(t, `{"host":"http://192.168.50.31:18088/","uuid":"u","password":"p","timeout":3}`, 0o600)
	s, err := LoadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.Host != "http://192.168.50.31:18088" || s.UUID != "u" || s.Password != "p" || s.Timeout.Seconds() != 3 {
		t.Errorf("settings = %+v", s)
	}
	// 环境变量优先
	t.Setenv("COOKIE_CLOUD_UUID", "env-uuid")
	if s, _ := LoadSettings(path); s.UUID != "env-uuid" {
		t.Errorf("env override: %q", s.UUID)
	}
}

func TestLoadSettingsRejects(t *testing.T) {
	clearEnv(t)
	cases := map[string]struct {
		body string
		mode os.FileMode
		want string
	}{
		"loose perm":  {`{"host":"http://localhost","uuid":"u","password":"p"}`, 0o644, "0600"},
		"missing":     {`{"host":"http://localhost"}`, 0o600, "uuid, password"},
		"placeholder": {`{"host":"http://localhost","uuid":"u","password":"REPLACE_ME"}`, 0o600, "password"},
		"public http": {`{"host":"http://cookie.example.com","uuid":"u","password":"p"}`, 0o600, "HTTPS"},
		"bad uuid":    {`{"host":"https://cookie.example.com","uuid":"a/b","password":"p"}`, 0o600, "uuid"},
		"bad timeout": {`{"host":"http://localhost","uuid":"u","password":"p","timeout":0}`, 0o600, "timeout"},
	}
	for name, c := range cases {
		_, err := LoadSettings(writeConfig(t, c.body, c.mode))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want error containing %q, got %v", name, c.want, err)
		}
	}
}

func TestFetch(t *testing.T) {
	enc := encryptLegacy(t, []byte(samplePayload))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/get/" + testUUID:
			_ = json.NewEncoder(w).Encode(map[string]string{"encrypted": enc})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	s := &Settings{Host: srv.URL, UUID: testUUID, Password: testPass, Timeout: 5e9}
	p, err := Fetch(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := p.Header("18.139.14.203", "/", "jms_sessionid"); got != "jms_sessionid=sess" {
		t.Errorf("header = %q", got)
	}
	s.UUID = "unknown"
	if _, err := Fetch(context.Background(), s); err == nil || !strings.Contains(err.Error(), "同步") {
		t.Errorf("404: %v", err)
	}
}
