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
