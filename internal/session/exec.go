package session

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"

	"reedferry/internal/config"
	"reedferry/internal/jumpserver"
)

// 非交互执行的错误，调用方可用 errors.Is 区分。
var (
	ErrTimeout      = errors.New("执行超时")
	ErrShellClosed  = errors.New("远端会话提前结束")
	ErrShellNoReady = errors.New("远端 shell 没有就绪")
	ErrStreamWrite  = errors.New("实时输出写出失败")
)

// exec 使用的固定终端尺寸：列数足够大，避免远端程序按 80 列截断或折行。
const (
	execCols = 512
	execRows = 50
)

// ExecOptions 是非交互执行选项。
type ExecOptions struct {
	Account string        // 账号 username；空则取首个授权账号
	Timeout time.Duration // 整体超时（连接 + 执行）；<=0 不限
	Raw     bool          // 保留 ANSI 转义序列和 \r（默认清除）
	Notice  io.Writer     // 连接提示；默认 os.Stderr

	// Stream 非空时为实时模式：远端输出一到就写入 Stream（已按 Raw 处理），
	// ExecResult.Output 为空，内存里不攒输出。写入失败（如下游管道已关闭）时
	// 向远端发 Ctrl-C 并返回 ErrStreamWrite。
	Stream io.Writer
	// OnStart 在远端开始执行命令时调用一次（已发出执行命令）。
	OnStart func(*Target)

	// 以下用于测试调短等待时间；<=0 用默认值。
	PromptWait        time.Duration // 等远端提示符的最长时间，超时后直接发初始化命令（默认 8s）
	ReadyRetry        time.Duration // 初始化命令没有回应时的重发间隔（默认 5s）
	HeartbeatInterval time.Duration // 应用层 PING 间隔（默认 30s）
}

// ExecResult 是非交互执行结果。
type ExecResult struct {
	Target   *Target
	ExitCode int    // 远端命令退出码；未拿到（超时/提前结束）时为 -1
	Output   []byte // 远端输出（stdout 与 stderr 经 PTY 合并）；超时时为已收到的部分；实时模式为空
	Duration time.Duration
}

// promptRe 粗略匹配 shell 提示符结尾（$ / # / % / >，末尾空白已去掉）。
var promptRe = regexp.MustCompile(`[$#%>]$`)

// ansiRe 匹配 ANSI 转义序列（CSI / OSC / 字符集切换 / 键盘模式）。
var ansiRe = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[()][A-Za-z0-9]|\x1b[=>]`)

// StripANSI 清除 ANSI 转义序列和 \r。
func StripANSI(b []byte) []byte {
	b = ansiRe.ReplaceAll(b, nil)
	return bytes.ReplaceAll(b, []byte("\r"), nil)
}

// maxEscLen 是末尾未完成转义序列最多暂留的字节数；更长的视为普通内容直接写出。
const maxEscLen = 256

// safeLen 返回 b 中可以立即写出的前缀长度：END 标记、末尾不完整的转义序列
// 和 UTF-8 字符可能被拆在两个数据包里，这些尾巴先留着，等下一包到了再判断。
func safeLen(b, endMark []byte, raw bool) int {
	n := len(b)
	if i := bytes.Index(b, endMark); i >= 0 {
		n = i // 标记已到，退出码还没到齐
	} else {
		for k := min(len(endMark)-1, n); k > 0; k-- {
			if bytes.HasSuffix(b, endMark[:k]) {
				n -= k
				break
			}
		}
	}
	if !raw {
		if i := bytes.LastIndexByte(b[:n], 0x1b); i >= 0 && n-i <= maxEscLen {
			if loc := ansiRe.FindIndex(b[i:n]); loc == nil || loc[0] != 0 {
				n = i
			}
		}
	}
	for k := 1; k <= utf8.UTFMax-1 && k <= n; k++ {
		if utf8.RuneStart(b[n-k]) {
			if !utf8.FullRune(b[n-k : n]) {
				n -= k
			}
			break
		}
	}
	return n
}

// execScript 生成初始化命令与执行命令。标记都用 printf 的 %s 拼出来，
// 即使远端仍有回显，回显的命令行里也不会出现完整标记。
type execScript struct {
	nonce string
}

func (s execScript) marker(kind string) string { return "__RF_" + kind + "_" + s.nonce + "__" }

// setup 关掉回显和输出的 \n→\r\n 转换、关掉颜色与分页、清空提示符，最后打印 READY 标记。
// 行首空格：bash 默认 HISTCONTROL=ignoreboth 时不进历史。
func (s execScript) setup() string {
	return " stty -echo -onlcr 2>/dev/null; export TERM=dumb PAGER=cat SYSTEMD_PAGER=cat GIT_PAGER=cat SYSTEMD_COLORS=0 NO_COLOR=1; " +
		"PS1=''; PS2=''; PROMPT_COMMAND=''; bind 'set enable-bracketed-paste off' 2>/dev/null; " +
		"printf '__RF_%s_%s__\\n' READY " + s.nonce + "\n"
}

// command 在子 shell 中执行命令（命令里的 exit 不会结束会话），stdin 接 /dev/null
// （等输入的命令不会吃掉后续内容），前后打印 START / END 标记，END 带退出码。
func (s execScript) command(cmd string) string {
	return "printf '__RF_%s_%s__' START " + s.nonce + "; ( " + cmd + "\n) </dev/null; " +
		"printf '__RF_%s_%s__ rc=%d\\n' END " + s.nonce + " \"$?\"\n"
}

func newNonce() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// Exec 连接资产，执行一条命令，取回输出和退出码后退出会话。
//
// 流程：Dial → TERMINAL_INIT（固定尺寸）→ 等远端提示符（或 PromptWait 超时）→
// 发初始化命令并等 READY 标记（无回应时按 ReadyRetry 重发）→ 发执行命令 →
// 取 START 与 END 标记之间的输出和退出码 → 发 exit。
//
// 远端走 PTY，stdout 与 stderr 无法区分；需要交互或全屏界面的命令不支持，
// 会一直等到超时。返回错误时 ExecResult 仍可能带部分输出。
func Exec(ctx context.Context, cfg *config.Config, target, command string, opts ExecOptions) (*ExecResult, error) {
	start := time.Now()
	res := &ExecResult{ExitCode: -1}
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}
	promptWait := durOr(opts.PromptWait, 8*time.Second)
	readyRetry := durOr(opts.ReadyRetry, 5*time.Second)
	heartbeat := durOr(opts.HeartbeatInterval, defaultHeartbeatInterval)

	nonce, err := newNonce()
	if err != nil {
		return res, err
	}
	sc := execScript{nonce: nonce}

	d, err := Dial(ctx, cfg, target, opts.Account, opts.Notice)
	if err != nil {
		return res, ctxErr(ctx, err)
	}
	res.Target = d.Target
	conn := d.Conn
	defer conn.Close()

	if err := conn.WriteControl(jumpserver.NewMessage(jumpserver.MsgTerminalInit, d.ID, jumpserver.SizeData(execCols, execRows))); err != nil {
		return res, fmt.Errorf("发送 TERMINAL_INIT 失败：%w", err)
	}

	// 下行读取 goroutine：数据字节 / CLOSE / 读错误经 channel 交给主循环。
	type wsRead struct {
		data   []byte
		closed bool
		err    error
	}
	readCh := make(chan wsRead, 16)
	readCtx, stopRead := context.WithCancel(context.Background())
	defer stopRead()
	go func() {
		defer close(readCh)
		for {
			ev, err := conn.ReadEvent(readCtx)
			var r wsRead
			switch {
			case errors.Is(err, jumpserver.ErrMalformed):
				continue
			case err != nil:
				r.err = err
			case ev.Kind == jumpserver.EventData:
				r.data = ev.Data
			case ev.Kind == jumpserver.EventControl && ev.Msg.Type == jumpserver.MsgClose:
				r.closed = true
			default:
				continue
			}
			select {
			case readCh <- r:
			case <-readCtx.Done():
				return
			}
			if r.err != nil || r.closed {
				return
			}
		}
	}()

	send := func(s string) error {
		if err := conn.WriteData([]byte(s)); err != nil {
			return fmt.Errorf("上行发送失败：%w", err)
		}
		return nil
	}

	const (
		phasePrompt = iota // 等远端提示符
		phaseReady         // 已发初始化命令，等 READY
		phaseRun           // 已发执行命令，等 END
	)
	var (
		buf       []byte // 下行字节：START 之前是连接以来的全部内容，之后只留还没写出的部分
		phase     = phasePrompt
		connected = time.Now()
		lastSetup time.Time
		started   bool // 已收到 START 标记
		readyMark = []byte(sc.marker("READY"))
		startMark = []byte(sc.marker("START"))
		endMark   = []byte(sc.marker("END"))
		endRe     = regexp.MustCompile(regexp.QuoteMeta(sc.marker("END")) + ` rc=(\d+)\r?\n`)
		ticker    = time.NewTicker(100 * time.Millisecond)
		hbTicker  = time.NewTicker(heartbeat)
		streamErr error
	)
	defer ticker.Stop()
	defer hbTicker.Stop()

	// emit 把一段输出交给 Stream 或攒进 res.Output。
	emit := func(b []byte) {
		if len(b) == 0 || streamErr != nil {
			return
		}
		b = append([]byte(nil), b...)
		if !opts.Raw {
			b = StripANSI(b)
		}
		if opts.Stream == nil {
			res.Output = append(res.Output, b...)
			return
		}
		if len(b) == 0 {
			return
		}
		if _, err := opts.Stream.Write(b); err != nil {
			streamErr = fmt.Errorf("%w：%w", ErrStreamWrite, err)
		}
	}
	// flushRest 写出暂留的尾巴（超时/提前结束时使用）。
	flushRest := func() {
		if started {
			emit(buf)
			buf = nil
		}
	}

	sendSetup := func() error {
		lastSetup = time.Now()
		phase = phaseReady
		return send(sc.setup())
	}

	// advance 按当前阶段检查缓冲区；完成时返回 true。
	advance := func() (bool, error) {
		switch phase {
		case phasePrompt:
			tail := buf
			if len(tail) > 256 {
				tail = tail[len(tail)-256:]
			}
			if promptRe.Match(bytes.TrimRight(StripANSI(tail), " \t")) {
				if err := sendSetup(); err != nil {
					return false, err
				}
			}
		case phaseReady:
			if bytes.Contains(buf, readyMark) {
				phase = phaseRun
				if err := send(sc.command(command)); err != nil {
					return false, err
				}
				if opts.OnStart != nil {
					opts.OnStart(res.Target)
				}
			}
		case phaseRun:
			if !started {
				i := bytes.Index(buf, startMark)
				if i < 0 {
					return false, nil
				}
				buf = buf[i+len(startMark):]
				started = true
			}
			if m := endRe.FindSubmatchIndex(buf); m != nil {
				rc, _ := strconv.Atoi(string(buf[m[2]:m[3]]))
				res.ExitCode = rc
				emit(buf[:m[0]])
				buf = nil
				return true, streamErr
			}
			n := safeLen(buf, endMark, opts.Raw)
			emit(buf[:n])
			buf = buf[n:]
			return false, streamErr
		}
		return false, nil
	}

	finish := func(err error) (*ExecResult, error) {
		res.Duration = time.Since(start)
		return res, err
	}

	for {
		select {
		case r, ok := <-readCh:
			if !ok || r.err != nil || r.closed {
				flushRest()
				if streamErr != nil {
					return finish(streamErr)
				}
				if phase == phasePrompt || phase == phaseReady {
					msg := bytes.TrimSpace(StripANSI(buf))
					if len(msg) > 500 {
						msg = msg[len(msg)-500:]
					}
					return finish(fmt.Errorf("%w（远端 shell 就绪前）：%s", ErrShellClosed, msg))
				}
				return finish(fmt.Errorf("%w（命令执行中）", ErrShellClosed))
			}
			buf = append(buf, r.data...)
			done, err := advance()
			if streamErr != nil {
				// 下游不再接收（如管道被 head 关掉）：打断远端命令并退出会话
				_ = send("\x03")
				_ = send("exit\n")
				return finish(streamErr)
			}
			if err != nil {
				return finish(err)
			}
			if done {
				// 退出会话：发 exit 后等 CLOSE，最多 5 秒
				_ = send("exit\n")
				wait := time.NewTimer(5 * time.Second)
				defer wait.Stop()
				for {
					select {
					case r, ok := <-readCh:
						if ok && r.err == nil && !r.closed {
							continue
						}
					case <-wait.C:
					}
					return finish(nil)
				}
			}
		case <-ticker.C:
			switch {
			case phase == phasePrompt && time.Since(connected) >= promptWait:
				// 没认出提示符（如自定义 PS1）：直接发初始化命令
				if err := sendSetup(); err != nil {
					return finish(err)
				}
			case phase == phaseReady && time.Since(lastSetup) >= readyRetry:
				// shell 可能还没开始读输入：重发（幂等）
				if err := sendSetup(); err != nil {
					return finish(err)
				}
			}
		case <-hbTicker.C:
			_ = conn.WriteControl(jumpserver.NewMessage(jumpserver.MsgPing, d.ID, ""))
		case <-ctx.Done():
			// 超时或被中断：先 Ctrl-C 打断远端命令，再退出会话
			_ = send("\x03")
			_ = send("exit\n")
			flushRest()
			if phase != phaseRun {
				return finish(fmt.Errorf("%w：%w", ErrShellNoReady, ctxErr(ctx, ctx.Err())))
			}
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return finish(fmt.Errorf("%w：已向远端发送 Ctrl-C，输出为超时前收到的部分", ErrTimeout))
			}
			return finish(fmt.Errorf("已中断，已向远端发送 Ctrl-C（%w）", ctx.Err()))
		}
	}
}

// ctxErr 把 context 超时统一成 ErrTimeout，其他错误原样返回。
func ctxErr(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ErrTimeout
	}
	return err
}

func durOr(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}
