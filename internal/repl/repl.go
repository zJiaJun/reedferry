// Package repl 实现 reedferry 交互式 REPL：资产列表分页、关键字过滤、
// 编号直连、直接输入主机名/IP 连接与连接编排（调用 session.Run）。
//
// 启动流程：读取配置 → 解析登录态（配置 cookie 或 CookieCloud）→ 提示符循环
// （首次 list 惰性拉取资产）。登录态失效时只提示，不自动登录。
// REPL 使用正常行输入模式（非 raw mode）；只有连接进入会话时才由 session 切 raw mode。
package repl

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"

	"reedferry/internal/config"
	"reedferry/internal/jumpserver"
	"reedferry/internal/session"
)

// pageSize 资产列表每页条数（v2 交互版）。
const pageSize = 10

// errQuit 是 REPL 内部退出信号（exit/quit 命令触发）。
var errQuit = errors.New("quit")

// Options 是 REPL 启动选项。
type Options struct {
	ConfigPath string // --config；为空按 $REEDFERRY_CONFIG / 默认路径
	Account    string // --account；为空用配置里的 account，再为空取资产首个授权账号
}

// REPL 保存交互会话状态：配置、资产列表、过滤关键字与分页位置。
type REPL struct {
	opts     Options
	cfg      *config.Config
	assets   []jumpserver.Asset
	filter   string // 当前过滤关键字（空 = 不过滤）
	page     int    // 当前页（0 起）
	pageSize int

	// 输入通道：唯一 stdin 读取 goroutine 按模式分发（见 dispatch），避免会话
	// 结束后泄漏的上行 goroutine 与 REPL 竞争抢读。
	cmdCh  chan []byte
	inMu   sync.Mutex
	inMode inputMode
	sessCh chan []byte // inMode == modeSession 时的会话输入通道

	// connect 连接指定资产；默认调用 session.Run，测试可注入 mock。
	connect func(a jumpserver.Asset) error
}

// Run 启动交互式 REPL：读取配置并解析登录态 → 显示欢迎与 help → 命令循环。
// 资产列表不做自动拉取：首次 list 时惰性拉取（KISS）。
func Run(opts Options) error {
	r := &REPL{opts: opts, pageSize: pageSize}
	if err := r.loadConfig(); err != nil {
		return err
	}
	r.startInput(os.Stdin)
	r.printBanner()
	return r.loop()
}

// authHint 在 401/302/403（登录态失效）时返回处理提示；其他错误返回空串。
// 不自动登录：登录态只来自浏览器，由用户在浏览器重新登录后 reload。
func (r *REPL) authHint(err error) string {
	status, ok := jumpserver.AuthExpired(err)
	if !ok {
		return ""
	}
	return fmt.Sprintf("登录态失效（HTTP %d）：%s，然后输入 reload", status, r.cfg.ReloginHint())
}

// printBanner 输出简短欢迎与命令帮助。
func (r *REPL) printBanner() {
	if r.cfg.Host != "" {
		fmt.Printf("Reedferry — 借道 JumpServer Web 终端连接资产（%s）\n\n", r.cfg.Host)
	} else {
		fmt.Println("Reedferry — 借道 JumpServer Web 终端连接资产")
	}
	r.cmdHelp()
}

// loadConfig 读取配置（缺失或格式错误直接返回错误）并解析登录态；
// 登录态取不到时只提示，仍进入 REPL，用户处理后可 reload。
func (r *REPL) loadConfig() error {
	cfg, err := config.Load(config.Path(r.opts.ConfigPath))
	if err != nil {
		return err
	}
	r.cfg = cfg
	if err := cfg.ResolveCookie(context.Background()); err != nil {
		fmt.Fprintf(os.Stderr, "获取登录态失败：%v\n处理后输入 reload 重试。\n", err)
	}
	return nil
}

// fetchAssets 拉取资产列表（API 全量，本地过滤/分页）。
func (r *REPL) fetchAssets() error {
	assets, err := jumpserver.ListAssets(context.Background(), r.cfg.Host, r.cfg.Cookie)
	if err != nil {
		if hint := r.authHint(err); hint != "" {
			return errors.New(hint)
		}
		return err
	}
	r.assets = assets
	r.filter = ""
	r.page = 0
	return nil
}

// filtered 返回按 filter 过滤后的资产列表（主机名/IP 模糊匹配，大小写不敏感）。
func (r *REPL) filtered() []jumpserver.Asset {
	if r.filter == "" {
		return r.assets
	}
	kw := strings.ToLower(r.filter)
	var out []jumpserver.Asset
	for _, a := range r.assets {
		if strings.Contains(strings.ToLower(a.Hostname), kw) || strings.Contains(strings.ToLower(a.Address), kw) {
			out = append(out, a)
		}
	}
	return out
}

// chanReader 实现 io.Reader：从 channel 读取字节块（供 stdin 分发与会话输入使用）。
// 与 bufio.Reader 组合即可按行消费，channel 关闭时返回 io.EOF。
type chanReader struct {
	ch  <-chan []byte
	buf []byte
}

func (r *chanReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		b, ok := <-r.ch
		if !ok {
			return 0, io.EOF
		}
		r.buf = b
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

// inputMode 是 stdin 分发模式。
type inputMode int

const (
	// modeDiscard 丢弃输入：命令执行期间（含拉取资产、建立连接）敲的内容
	// 不会在之后被当成命令或资产名执行。零值即丢弃，默认安全。
	modeDiscard inputMode = iota
	// modeCmd REPL 正在等待命令输入：发 cmdCh。
	modeCmd
	// modeSession 终端会话已就绪：发 sessCh（session 上行消费）。
	modeSession
)

// setMode 切换分发模式；切到会话模式时同时设置会话通道。
func (r *REPL) setMode(m inputMode, sessCh chan []byte) {
	r.inMu.Lock()
	r.inMode, r.sessCh = m, sessCh
	r.inMu.Unlock()
}

// dispatch 按当前模式投递一块输入字节。
func (r *REPL) dispatch(data []byte) {
	r.inMu.Lock()
	mode, ch := r.inMode, r.sessCh
	r.inMu.Unlock()
	switch mode {
	case modeSession:
		ch <- data
	case modeCmd:
		r.cmdCh <- data
	default:
		// modeDiscard：丢弃
	}
}

// drain 丢弃命令通道里尚未消费的输入（含读缓冲中的残留），在每条命令执行后、
// 下一次提示符之前调用。
func (r *REPL) drain(reader *bufio.Reader, cr *chanReader) {
	cr.buf = nil
	for {
		select {
		case _, ok := <-r.cmdCh:
			if !ok { // stdin 已 EOF：通道已关闭，后续读取会返回 io.EOF
				reader.Reset(cr)
				return
			}
		default:
			reader.Reset(cr)
			return
		}
	}
}

// startInput 启动唯一的 stdin 读取 goroutine 与模式分发 goroutine。
//
// 输入模型：唯一 stdin 读取 goroutine 把字节投递到 rawCh；分发 goroutine 按
// 当前模式转发（见 inputMode）。只有 REPL 显示提示符等待输入时才接收命令；
// 命令执行和建立连接期间的输入一律丢弃，会话就绪后才转给远端。会话结束后
// 分发不再发 sessCh，泄漏的上行 goroutine 阻塞在 channel 接收而非 fd 读取，
// 不再与 REPL 竞争 stdin。
func (r *REPL) startInput(in io.Reader) {
	rawCh := make(chan []byte, 64)
	r.cmdCh = make(chan []byte, 64)

	go func() { // 唯一读取 stdin 的 goroutine
		buf := make([]byte, 4096)
		for {
			n, err := in.Read(buf)
			if n > 0 {
				cp := make([]byte, n)
				copy(cp, buf[:n])
				rawCh <- cp
			}
			if err != nil {
				close(rawCh)
				return
			}
		}
	}()
	go func() { // 模式分发
		for data := range rawCh {
			r.dispatch(data)
		}
		// stdin EOF（Ctrl-D）：关闭命令通道让命令循环按退出处理。
		// 会话通道由 session 自行收敛，不在此关闭。
		close(r.cmdCh)
	}()
}

// loop 命令主循环（正常行输入模式；Ctrl-D 行首 = EOF 退出）。
// stdin 读取与模式分发已由 startInput 启动，此处仅消费命令通道。
func (r *REPL) loop() error {
	cr := &chanReader{ch: r.cmdCh}
	reader := bufio.NewReader(cr)
	for {
		fmt.Print("reedferry> ")
		r.setMode(modeCmd, nil)
		line, err := reader.ReadString('\n')
		r.setMode(modeDiscard, nil)
		line = strings.TrimSpace(line)
		if err != nil {
			if err == io.EOF {
				// Ctrl-D 行首（EOF）→ 退出
				fmt.Println()
				return nil
			}
			if line == "" {
				return err
			}
		}
		if line == "" {
			continue
		}
		err = r.runCommand(line)
		r.drain(reader, cr)
		if err != nil {
			if errors.Is(err, errQuit) {
				return nil
			}
			fmt.Fprintln(os.Stderr, "reedferry:", err)
		}
	}
}

// runCommand 解析并执行一条命令；errQuit 表示退出 REPL。
// 非命令内容（非纯数字）视为目标名：先按主机名/IP 精确匹配，匹配到即连接，
// 否则报"未知命令或未找到资产"。
func (r *REPL) runCommand(line string) error {
	switch {
	case line == "list" || line == "l":
		r.cmdList()
		return nil
	case line == "next" || line == "n":
		r.page++
		r.cmdList()
		return nil
	case line == "prev" || line == "p":
		if r.page > 0 {
			r.page--
		}
		r.cmdList()
		return nil
	case strings.HasPrefix(line, "/"):
		r.filter = strings.TrimSpace(strings.TrimPrefix(line, "/"))
		r.page = 0
		r.cmdList()
		return nil
	case line == "reload" || line == "r":
		return r.cmdReload()
	case line == "help" || line == "?":
		r.cmdHelp()
		return nil
	case line == "exit" || line == "quit":
		return errQuit
	default:
		// 纯数字：编号直连；否则视为目标名（主机名/IP）
		if n, err := strconv.Atoi(line); err == nil {
			return r.cmdConnectByIndex(n)
		}
		return r.cmdConnectTarget(line)
	}
}

// cmdList 显示当前页资产（全局编号 + 主机名 + IP）。
// 未拉取过（assets 为空）时先惰性拉取；Cookie 为空时提示先编辑配置。
func (r *REPL) cmdList() {
	if len(r.assets) == 0 {
		if err := r.fetchAssets(); err != nil {
			if r.cfg != nil && r.cfg.Cookie == "" {
				fmt.Printf("登录态为空：%s，然后输入 reload\n", r.cfg.ReloginHint())
			} else {
				fmt.Printf("资产拉取失败：%v（可输入 reload 重试）\n", err)
			}
			return
		}
	}
	list := r.filtered()
	total := len(list)
	if total == 0 {
		if r.filter != "" {
			fmt.Printf("没有匹配 %q 的资产（输入 / 清除过滤）\n", r.filter)
		} else {
			fmt.Println("没有可用的资产（输入 reload 重新拉取）")
		}
		return
	}
	start := r.page * r.pageSize
	if start >= total {
		r.page = 0
		start = 0
	}
	end := start + r.pageSize
	if end > total {
		end = total
	}
	for i, a := range list[start:end] {
		fmt.Printf("%2d  %-24s %-16s\n", start+i+1, a.Hostname, a.Address)
	}
	pages := (total + r.pageSize - 1) / r.pageSize
	fmt.Printf("第 %d/%d 页，共 %d 条（输入编号或主机名/IP 连接；/关键字 过滤；n/p 翻页）\n", r.page+1, pages, total)
}

// cmdConnectByIndex 按列表编号连接（编号为过滤后列表的全局序号，从 1 起）。
func (r *REPL) cmdConnectByIndex(idx int) error {
	list := r.filtered()
	if idx < 1 || idx > len(list) {
		return fmt.Errorf("编号 %d 超出范围（当前 %d 条，输入 list 查看）", idx, len(list))
	}
	return r.connectAsset(list[idx-1])
}

// cmdConnectTarget 直接以主机名/IP 精确匹配连接（无 conn 前缀）；
// 未拉取过资产时先惰性拉取（与 list 一致）；匹配失败视为未知命令/未找到资产。
func (r *REPL) cmdConnectTarget(target string) error {
	if target == "" {
		return errors.New("输入为空（输入 help 查看命令）")
	}
	if len(r.assets) == 0 {
		// 惰性拉取后再匹配
		if err := r.fetchAssets(); err != nil {
			return fmt.Errorf("资产拉取失败：%v（可先输入 list 或 reload）", err)
		}
	}
	for _, a := range r.assets {
		if a.Hostname == target || a.Address == target {
			return r.connectAsset(a)
		}
	}
	return fmt.Errorf("未知命令或未找到资产 %q（输入 help 查看命令）", target)
}

// cmdReload 重新读取配置、重新解析登录态（CookieCloud 重新取数）并拉取资产。
func (r *REPL) cmdReload() error {
	r.assets = nil
	if err := r.loadConfig(); err != nil {
		return err
	}
	if r.cfg.Cookie == "" {
		return nil // loadConfig 已提示原因
	}
	if err := r.fetchAssets(); err != nil {
		return fmt.Errorf("资产拉取失败：%v", err)
	}
	r.cmdList()
	return nil
}

// connectAsset 建立终端会话；会话结束后回到 REPL。
func (r *REPL) connectAsset(a jumpserver.Asset) error {
	if r.connect != nil {
		return r.connect(a)
	}
	fmt.Printf("正在连接 %s（%s）...\n", a.Hostname, a.Address)

	// 建立连接期间保持丢弃模式；会话就绪（raw mode + TERMINAL_INIT 之后）
	// 才把输入转给远端，结束后回到丢弃模式（loop 再切回命令模式）。
	sessCh := make(chan []byte, 256)
	defer r.setMode(modeDiscard, nil)

	err := session.Run(context.Background(), r.cfg, a.ID, session.Options{
		Account: r.account(),
		Input:   &chanReader{ch: sessCh},
		OnReady: func() { r.setMode(modeSession, sessCh) },
	})
	if err != nil {
		if hint := r.authHint(err); hint != "" {
			err = errors.New(hint)
		}
		fmt.Printf("连接已断开：%v\n", err)
	} else {
		fmt.Printf("已断开 %s\n", a.Hostname)
	}
	return nil
}

// account 返回连接使用的账号 username：--account 优先，其次配置里的 account。
func (r *REPL) account() string {
	if r.opts.Account != "" {
		return r.opts.Account
	}
	return r.cfg.Account
}

// cmdHelp 打印全部命令帮助。
func (r *REPL) cmdHelp() {
	fmt.Print(`命令：
  list / l         显示资产列表（分页，每页 10 条）
  next / n         下一页
  prev / p         上一页
  /关键字           按主机名/IP 本地过滤（输入 / 清除过滤）
  <编号>           直接连接列表中的资产
  <主机名或IP>      直接输入名称连接
  reload / r       重新读取配置和登录态（CookieCloud 重新取数），再拉取资产
  help / ?         显示本帮助
  exit / quit      退出（Ctrl-D 同样可退出）
`)
}
