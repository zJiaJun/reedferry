package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "reedferry-cmd-test-")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	for _, k := range []string{"REEDFERRY_CONFIG", "COOKIE_CLOUD_HOST", "COOKIE_CLOUD_UUID", "COOKIE_CLOUD_PASSWORD"} {
		os.Unsetenv(k)
	}
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

func TestParseExecArgs(t *testing.T) {
	cases := []struct {
		args            []string
		target, command string
		account         string
		json            bool
		timeout         time.Duration
	}{
		{[]string{"web-01", "--", "uptime"}, "web-01", "uptime", "", false, 2 * time.Minute},
		{[]string{"--account", "ubuntu", "--json", "web-01", "--", "ls", "-la", "/"}, "web-01", "ls -la /", "ubuntu", true, 2 * time.Minute},
		{[]string{"web-01", "--json", "--timeout", "30s", "--", "df -h"}, "web-01", "df -h", "", true, 30 * time.Second},
		{[]string{"--", "10.0.0.1", "hostname"}, "10.0.0.1", "hostname", "", false, 2 * time.Minute},
		{[]string{"web-01", "hostname"}, "web-01", "hostname", "", false, 2 * time.Minute},
		{[]string{"--stream", "--timeout", "0", "web-01", "--", "tail -f /var/log/syslog"}, "web-01", "tail -f /var/log/syslog", "", false, 0},
	}
	for _, c := range cases {
		a, err := parseExecArgs(c.args, io.Discard)
		if err != nil {
			t.Errorf("%v: %v", c.args, err)
			continue
		}
		if a.target != c.target || a.command != c.command || a.account != c.account || a.json != c.json || a.timeout != c.timeout {
			t.Errorf("%v: got %+v", c.args, a)
		}
	}
	for _, bad := range [][]string{{}, {"web-01"}, {"web-01", "--"}, {"--bogus", "web-01", "--", "x"}} {
		if _, err := parseExecArgs(bad, io.Discard); err == nil {
			t.Errorf("%v: want error", bad)
		}
	}
}

// 配置缺失：--json 输出 config_error，退出码 255，exit_code 为 null
func TestExecJSONConfigError(t *testing.T) {
	var out, errb bytes.Buffer
	code := run([]string{"exec", "--config", filepath.Join(t.TempDir(), "none.json"), "--json", "web-01", "--", "uptime"}, &out, &errb)
	if code != exitInternal {
		t.Errorf("exit code = %d", code)
	}
	var got map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("stdout is not JSON: %q", out.String())
	}
	e, _ := got["error"].(map[string]any)
	if e["type"] != errConfig || got["exit_code"] != nil || got["command"] != "uptime" {
		t.Errorf("json = %v", got)
	}
}

// CookieCloud 配置缺失：cookie_unavailable
func TestExecCookieUnavailable(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	body := `{"host":"https://jms.example.test","cookiecloud_config":"` + filepath.Join(dir, "missing.json") + `"}`
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	code := run([]string{"exec", "--config", cfg, "web-01", "--", "uptime"}, &out, &errb)
	if code != exitInternal || out.Len() != 0 || !strings.Contains(errb.String(), "获取登录态失败") {
		t.Errorf("code=%d stdout=%q stderr=%q", code, out.String(), errb.String())
	}
}

// --stream --json：出错时只有一行 end 事件，exit_code 为 null
func TestExecStreamJSONError(t *testing.T) {
	var out, errb bytes.Buffer
	code := run([]string{"exec", "--stream", "--json", "--config", filepath.Join(t.TempDir(), "none.json"), "web-01", "--", "tail -f x"}, &out, &errb)
	if code != exitInternal {
		t.Errorf("exit code = %d", code)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("want one event line, got %q", out.String())
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &got); err != nil {
		t.Fatalf("not JSON: %q", lines[0])
	}
	e, _ := got["error"].(map[string]any)
	if v, ok := got["exit_code"]; got["type"] != "end" || !ok || v != nil || e["type"] != errConfig {
		t.Errorf("event = %v", got)
	}
}

// eventWriter：每段输出一行 output 事件
func TestEventWriter(t *testing.T) {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	w := eventWriter{enc}
	for _, s := range []string{"a<b>\n", "中文\n"} {
		if n, err := w.Write([]byte(s)); err != nil || n != len(s) {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	want := `{"type":"output","data":"a<b>\n"}` + "\n" + `{"type":"output","data":"中文\n"}` + "\n"
	if out.String() != want {
		t.Errorf("got %q", out.String())
	}
}
