package session

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// shellKoko 是用本地 /bin/sh 模拟远端 shell 的 fake koko：上行 Binary 帧写入 sh 的
// stdin，sh 的 stdout/stderr 以 Binary 帧下发，sh 退出后发 CLOSE 控制消息。
type shellKoko struct {
	prompt    string // 连接后先下发的提示符（空则不发）
	dropFirst bool   // 丢弃第一块上行输入（模拟 shell 还没开始读输入）

	mu     sync.Mutex
	inputs []string // 收到的上行输入
}

func (k *shellKoko) handler(t *testing.T) func(conn *websocket.Conn) {
	return func(conn *websocket.Conn) {
		sendConnect(t, conn, "exec-1")
		if m := readWS(t, conn); m.Type != "TERMINAL_INIT" || m.Data != `{"cols":512,"rows":50}` {
			t.Errorf("TERMINAL_INIT: %+v", m)
		}
		var wmu sync.Mutex
		write := func(typ int, b []byte) {
			wmu.Lock()
			defer wmu.Unlock()
			_ = conn.WriteMessage(typ, b)
		}
		if k.prompt != "" {
			write(websocket.BinaryMessage, []byte("Welcome\r\n"+k.prompt))
		}
		cmd := exec.Command("/bin/sh")
		stdin, _ := cmd.StdinPipe()
		pr, pw := io.Pipe()
		cmd.Stdout, cmd.Stderr = pw, pw
		if err := cmd.Start(); err != nil {
			t.Errorf("start sh: %v", err)
			return
		}
		exited := make(chan struct{})
		defer func() { _ = cmd.Process.Kill(); <-exited }()
		go func() {
			buf := make([]byte, 4096)
			for {
				n, err := pr.Read(buf)
				if n > 0 {
					write(websocket.BinaryMessage, append([]byte(nil), buf[:n]...))
				}
				if err != nil {
					return
				}
			}
		}()
		go func() {
			_ = cmd.Wait()
			close(exited)
			_ = pw.Close()
			write(websocket.TextMessage, []byte(`{"type":"CLOSE","id":"exec-1","data":""}`))
		}()
		dropped := false
		for {
			typ, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if typ != websocket.BinaryMessage {
				continue // PING 等控制消息
			}
			k.mu.Lock()
			k.inputs = append(k.inputs, string(raw))
			k.mu.Unlock()
			if k.dropFirst && !dropped {
				dropped = true
				continue
			}
			_, _ = stdin.Write(raw)
		}
	}
}

func (k *shellKoko) sent() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return strings.Join(k.inputs, "")
}

func fastExecOpts() ExecOptions {
	return ExecOptions{
		Timeout:    10 * time.Second,
		Notice:     io.Discard,
		PromptWait: 300 * time.Millisecond,
		ReadyRetry: 500 * time.Millisecond,
	}
}

// 输出取 START/END 标记之间的内容，退出码透传；命令里的 exit 只结束子 shell
func TestExecOutputAndExitCode(t *testing.T) {
	k := &shellKoko{prompt: "ubuntu@host:~$ "}
	srv := newFakeKoko(t, fakeAssets, fakeUsers, k.handler(t))
	defer srv.Close()

	res, err := Exec(context.Background(), testCfg(srv.URL), "t1", "echo hello; echo oops >&2; exit 3", fastExecOpts())
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.ExitCode != 3 {
		t.Errorf("exit code = %d, want 3", res.ExitCode)
	}
	if string(res.Output) != "hello\noops\n" {
		t.Errorf("output = %q", res.Output)
	}
	if res.Target == nil || res.Target.Hostname != "t1" || res.Target.Account.Username != "root" {
		t.Errorf("target = %+v", res.Target)
	}
	// 命令跑完后发 exit 结束会话
	if !strings.HasSuffix(k.sent(), "exit\n") {
		t.Errorf("last input should be exit, got %q", k.sent())
	}
}

// 读 stdin 的命令拿到 /dev/null，不会卡住也不会吃掉后续内容；多行命令和括号正常
func TestExecStdinAndMultiline(t *testing.T) {
	k := &shellKoko{prompt: "$ "}
	srv := newFakeKoko(t, fakeAssets, fakeUsers, k.handler(t))
	defer srv.Close()

	res, err := Exec(context.Background(), testCfg(srv.URL), "t1", "cat\nif true; then echo \"(a)\"; fi\nprintf 'no-newline'", fastExecOpts())
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.ExitCode != 0 || string(res.Output) != "(a)\nno-newline" {
		t.Errorf("rc=%d output=%q", res.ExitCode, res.Output)
	}
}

// 认不出提示符时 PromptWait 后直接发初始化命令；shell 没读到时按 ReadyRetry 重发
func TestExecNoPromptAndRetry(t *testing.T) {
	k := &shellKoko{dropFirst: true}
	srv := newFakeKoko(t, fakeAssets, fakeUsers, k.handler(t))
	defer srv.Close()

	res, err := Exec(context.Background(), testCfg(srv.URL), "t1", "echo ok", fastExecOpts())
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.ExitCode != 0 || string(res.Output) != "ok\n" {
		t.Errorf("rc=%d output=%q", res.ExitCode, res.Output)
	}
	if n := strings.Count(k.sent(), "stty -echo"); n < 2 {
		t.Errorf("setup should be resent, sent %d times", n)
	}
}

// 超时：返回 ErrTimeout 和已收到的部分输出，并发 Ctrl-C 打断远端命令
func TestExecTimeout(t *testing.T) {
	k := &shellKoko{prompt: "$ "}
	srv := newFakeKoko(t, fakeAssets, fakeUsers, k.handler(t))
	defer srv.Close()

	opts := fastExecOpts()
	opts.Timeout = 1500 * time.Millisecond
	res, err := Exec(context.Background(), testCfg(srv.URL), "t1", "echo started; sleep 5", opts)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("want ErrTimeout, got %v", err)
	}
	if res.ExitCode != -1 || string(res.Output) != "started\n" {
		t.Errorf("rc=%d partial output=%q", res.ExitCode, res.Output)
	}
	if !strings.Contains(k.sent(), "\x03") {
		t.Error("timeout should send Ctrl-C")
	}
}

// 远端在 shell 就绪前就关闭（如资产连不上）：返回 ErrShellClosed 并带上远端提示
func TestExecClosedBeforeReady(t *testing.T) {
	srv := newFakeKoko(t, fakeAssets, fakeUsers, func(conn *websocket.Conn) {
		sendConnect(t, conn, "exec-2")
		readWS(t, conn)
		_ = conn.WriteMessage(websocket.BinaryMessage, []byte("Connect host error: timeout\r\n"))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"CLOSE","id":"exec-2","data":""}`))
	})
	defer srv.Close()

	_, err := Exec(context.Background(), testCfg(srv.URL), "t1", "echo hi", fastExecOpts())
	if !errors.Is(err, ErrShellClosed) || !strings.Contains(err.Error(), "Connect host error") {
		t.Fatalf("want ErrShellClosed with remote message, got %v", err)
	}
}

func TestExecAccountNotFound(t *testing.T) {
	srv := newFakeKoko(t, fakeAssets, fakeUsers, func(conn *websocket.Conn) {})
	defer srv.Close()
	opts := fastExecOpts()
	opts.Account = "ubuntu"
	_, err := Exec(context.Background(), testCfg(srv.URL), "t1", "echo hi", opts)
	if !errors.Is(err, ErrAccountNotFound) {
		t.Fatalf("want ErrAccountNotFound, got %v", err)
	}
}

func TestStripANSI(t *testing.T) {
	in := []byte("\x1b[?2004h\x1b[01;32mgreen\x1b[0m\r\n\x1b]0;title\x07done\x1b(B\x1b=")
	if got := StripANSI(in); !bytes.Equal(got, []byte("green\ndone")) {
		t.Errorf("StripANSI = %q", got)
	}
}

// timedWriter 记录每次写入的内容和时间。
type timedWriter struct {
	chunks []string
	at     []time.Time
	failAt int // >0 时第 failAt 次写入返回错误
}

func (w *timedWriter) Write(p []byte) (int, error) {
	if w.failAt > 0 && len(w.chunks)+1 >= w.failAt {
		return 0, errors.New("broken pipe")
	}
	w.chunks = append(w.chunks, string(p))
	w.at = append(w.at, time.Now())
	return len(p), nil
}

// 实时模式：输出边到边写，不等命令结束；退出码照常透传，Output 为空
func TestExecStream(t *testing.T) {
	k := &shellKoko{prompt: "$ "}
	srv := newFakeKoko(t, fakeAssets, fakeUsers, k.handler(t))
	defer srv.Close()

	w := &timedWriter{}
	var started *Target
	opts := fastExecOpts()
	opts.Stream = w
	opts.OnStart = func(tg *Target) { started = tg }
	res, err := Exec(context.Background(), testCfg(srv.URL), "t1", "echo first; sleep 1; printf '\\033[31mred\\033[0m π中\\n'; exit 4", opts)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	end := time.Now()
	if res.ExitCode != 4 || len(res.Output) != 0 {
		t.Errorf("rc=%d output=%q", res.ExitCode, res.Output)
	}
	if got := strings.Join(w.chunks, ""); got != "first\nred π中\n" {
		t.Errorf("streamed = %q", got)
	}
	if len(w.at) < 2 || end.Sub(w.at[0]) < 700*time.Millisecond {
		t.Errorf("first chunk should arrive before the command ends: chunks=%q", w.chunks)
	}
	if started == nil || started.Hostname != "t1" {
		t.Errorf("OnStart target = %+v", started)
	}
}

// 实时模式超时：已到的输出都已写出，返回 ErrTimeout
func TestExecStreamTimeout(t *testing.T) {
	k := &shellKoko{prompt: "$ "}
	srv := newFakeKoko(t, fakeAssets, fakeUsers, k.handler(t))
	defer srv.Close()

	w := &timedWriter{}
	opts := fastExecOpts()
	opts.Stream = w
	opts.Timeout = 1500 * time.Millisecond
	_, err := Exec(context.Background(), testCfg(srv.URL), "t1", "while true; do echo tick; sleep 0.2; done", opts)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("want ErrTimeout, got %v", err)
	}
	if got := strings.Join(w.chunks, ""); !strings.HasPrefix(got, "tick\n") || strings.Trim(got, "tick\n") != "" {
		t.Errorf("streamed = %q", got)
	}
	if !strings.Contains(k.sent(), "\x03") {
		t.Error("timeout should send Ctrl-C")
	}
}

// 下游写失败（如管道被 head 关闭）：发 Ctrl-C 结束远端命令，返回 ErrStreamWrite
func TestExecStreamWriteError(t *testing.T) {
	k := &shellKoko{prompt: "$ "}
	srv := newFakeKoko(t, fakeAssets, fakeUsers, k.handler(t))
	defer srv.Close()

	opts := fastExecOpts()
	opts.Stream = &timedWriter{failAt: 2}
	begin := time.Now()
	_, err := Exec(context.Background(), testCfg(srv.URL), "t1", "while true; do echo tick; sleep 0.2; done", opts)
	if !errors.Is(err, ErrStreamWrite) {
		t.Fatalf("want ErrStreamWrite, got %v", err)
	}
	if time.Since(begin) > 5*time.Second {
		t.Error("should stop soon after the write error")
	}
	if !strings.Contains(k.sent(), "\x03") {
		t.Error("write error should send Ctrl-C")
	}
}

func TestSafeLen(t *testing.T) {
	end := []byte("__RF_END_abc__")
	cases := []struct {
		in   string
		raw  bool
		want int
	}{
		{"line\n", false, 5},
		{"line\n__RF_E", false, 5},              // 标记前缀被拆开
		{"line\n__RF_END_abc__ rc=1", false, 5}, // 标记到了，退出码没到齐
		{"line_", false, 4},                     // 结尾的 _ 可能是标记开头
		{"ok\x1b[3", false, 2},                  // 转义序列没到齐
		{"ok\x1b[31m", false, 7},                // 完整转义序列
		{"ok\x1b[3", true, 5},                   // raw 不处理转义序列
		{"ok\xe4\xb8", false, 2},                // UTF-8 字符没到齐
		{"ok\xe4\xb8\xad", false, 5},
	}
	for _, c := range cases {
		if got := safeLen([]byte(c.in), end, c.raw); got != c.want {
			t.Errorf("safeLen(%q, raw=%v) = %d, want %d", c.in, c.raw, got, c.want)
		}
	}
}
