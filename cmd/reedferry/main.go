// Command reedferry 是本地终端经 JumpServer koko Web 通道连接资产的工具。
//
//	reedferry [--config 路径] [--account 账号]                 交互式 REPL
//	reedferry list [--json] [关键字]                          列出资产
//	reedferry exec [选项] <资产> -- <命令>                     非交互执行一条命令
//
// 设计文档 docs/design/2026-08-13-reedferry-design.md 第 13 章。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"reedferry/internal/config"
	"reedferry/internal/jumpserver"
	"reedferry/internal/repl"
	"reedferry/internal/session"
)

const usage = `用法：
  reedferry [--config 路径] [--account 账号]
      进入交互式 REPL

  reedferry list [--config 路径] [--json] [关键字]
      列出有权限的资产（名称、IP、UUID），关键字按名称/IP 模糊过滤

  reedferry exec [--config 路径] [--account 账号] [--timeout 2m] [--json] [--raw] [--stream] <资产> -- <命令>
      连接资产（名称、IP 或 UUID）执行一条命令后退出：
      stdout 为远端输出（stdout 与 stderr 经 PTY 合并），进程退出码等于远端命令退出码；
      reedferry 自身出错时退出码为 255。--json 输出单个 JSON 对象。
      --stream 实时输出（适合 tail -f、持续产出数据的命令）：远端输出一到就写出；
      与 --json 同用时每行一个 JSON 事件（start / output / end）。

配置文件：--config > $REEDFERRY_CONFIG > ~/.config/reedferry/config.json
登录态：配置里的 cookie；为空时从 CookieCloud（~/.config/cookie-cloud/config.json）取
`

// exitInternal 是 reedferry 自身出错时 exec 的退出码（与 ssh 一致）。
const exitInternal = 255

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "exec":
			return runExec(args[1:], stdout, stderr)
		case "list", "ls":
			return runList(args[1:], stdout, stderr)
		case "help", "-h", "--help":
			fmt.Fprint(stdout, usage)
			return 0
		}
	}
	return runREPL(args, stderr)
}

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	return fs
}

func runREPL(args []string, stderr io.Writer) int {
	fs := newFlagSet("reedferry", stderr)
	var opts repl.Options
	fs.StringVar(&opts.ConfigPath, "config", "", "配置文件路径")
	fs.StringVar(&opts.Account, "account", "", "账号 username，如 ubuntu")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "reedferry: 未知参数 %q\n", fs.Arg(0))
		fs.Usage()
		return 2
	}
	if err := repl.Run(opts); err != nil {
		fmt.Fprintln(stderr, "reedferry:", err)
		return 1
	}
	return 0
}

// 错误类型（--json 的 error.type），供 agent 判断下一步。
const (
	errConfig            = "config_error"
	errCookieUnavailable = "cookie_unavailable"
	errAuthExpired       = "auth_expired"
	errAssetNotFound     = "asset_not_found"
	errAssetAmbiguous    = "asset_ambiguous"
	errAccountNotFound   = "account_not_found"
	errTimeout           = "timeout"
	errInterrupted       = "interrupted"
	errConnectFailed     = "connect_failed"
	errOutputClosed      = "output_closed"
	errUsage             = "usage"
)

// typedError 携带错误类型。
type typedError struct {
	typ string
	err error
}

func (e *typedError) Error() string { return e.err.Error() }
func (e *typedError) Unwrap() error { return e.err }

// classify 返回错误类型；登录态失效时在消息后附上处理提示。
func classify(err error, cfg *config.Config) (typ, msg string) {
	msg = err.Error()
	var te *typedError
	switch {
	case errors.As(err, &te):
		typ = te.typ
	case errors.Is(err, session.ErrTimeout):
		typ = errTimeout
	case errors.Is(err, context.Canceled):
		typ = errInterrupted
	case errors.Is(err, session.ErrStreamWrite):
		typ = errOutputClosed
	case errors.Is(err, session.ErrAssetNotFound):
		typ = errAssetNotFound
	case errors.Is(err, session.ErrAssetAmbiguous):
		typ = errAssetAmbiguous
	case errors.Is(err, session.ErrAccountNotFound):
		typ = errAccountNotFound
	default:
		if _, ok := jumpserver.AuthExpired(err); ok {
			typ = errAuthExpired
		} else {
			typ = errConnectFailed
		}
	}
	if typ == errAuthExpired && cfg != nil {
		msg = fmt.Sprintf("%s：%s", msg, cfg.ReloginHint())
	}
	return typ, msg
}

// loadConfig 读取配置并解析登录态。
func loadConfig(ctx context.Context, path string) (*config.Config, error) {
	cfg, err := config.Load(config.Path(path))
	if err != nil {
		return nil, &typedError{errConfig, err}
	}
	if err := cfg.ResolveCookie(ctx); err != nil {
		return cfg, &typedError{errCookieUnavailable, fmt.Errorf("获取登录态失败：%w", err)}
	}
	return cfg, nil
}

// execArgs 是 exec 子命令的参数。
type execArgs struct {
	configPath string
	account    string
	timeout    time.Duration
	json       bool
	raw        bool
	stream     bool
	target     string
	command    string
}

// parseExecArgs 解析 exec 参数：选项可以写在资产前后，"--" 之后全部是远端命令
// （多个参数用空格拼接，与 ssh 一致）。
func parseExecArgs(args []string, stderr io.Writer) (*execArgs, error) {
	a := &execArgs{}
	fs := newFlagSet("reedferry exec", stderr)
	fs.StringVar(&a.configPath, "config", "", "配置文件路径")
	fs.StringVar(&a.account, "account", "", "账号 username，如 ubuntu；默认用配置里的 account")
	fs.DurationVar(&a.timeout, "timeout", 2*time.Minute, "整体超时（连接 + 执行），0 表示不限")
	fs.BoolVar(&a.json, "json", false, "输出单个 JSON 对象")
	fs.BoolVar(&a.raw, "raw", false, "保留 ANSI 转义序列和 \\r")
	fs.BoolVar(&a.stream, "stream", false, "实时输出；与 --json 同用时输出 JSON 事件流")

	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	rest := fs.Args()
	sawDash := containsDashDash(args, rest)
	if len(rest) == 0 {
		return nil, errors.New("缺少资产")
	}
	if !sawDash {
		a.target = rest[0]
		if err := fs.Parse(rest[1:]); err != nil {
			return nil, err
		}
		rest = fs.Args()
	} else {
		// "--" 出现在资产之前：reedferry exec [选项] -- 资产 命令...
		a.target, rest = rest[0], rest[1:]
	}
	if len(rest) > 0 && rest[0] == "--" {
		rest = rest[1:]
	}
	a.command = strings.TrimSpace(strings.Join(rest, " "))
	if a.command == "" {
		return nil, errors.New("缺少要执行的命令（写在 -- 之后）")
	}
	return a, nil
}

// containsDashDash 判断 flag 解析是否因 "--" 停下（即 rest 之前紧挨着 "--"）。
func containsDashDash(args, rest []string) bool {
	i := len(args) - len(rest) - 1
	return i >= 0 && args[i] == "--"
}

type assetJSON struct {
	Name    string `json:"name,omitempty"`
	Address string `json:"address,omitempty"`
	ID      string `json:"id"`
}

type errorJSON struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

type execJSON struct {
	Asset      *assetJSON `json:"asset,omitempty"`
	Account    string     `json:"account,omitempty"`
	Command    string     `json:"command"`
	ExitCode   *int       `json:"exit_code"`
	Output     string     `json:"output"`
	DurationMs int64      `json:"duration_ms"`
	Error      *errorJSON `json:"error,omitempty"`
}

// streamEvent 是 --stream --json 的一行事件：
//
//	start  远端开始执行：asset / account / command
//	output 一段输出：data
//	end    结束：exit_code（出错时为 null）/ duration_ms / error（见 endEvent）
type streamEvent struct {
	Type    string     `json:"type"`
	Asset   *assetJSON `json:"asset,omitempty"`
	Account string     `json:"account,omitempty"`
	Command string     `json:"command,omitempty"`
	Data    string     `json:"data,omitempty"`
}

// endEvent 是 --stream --json 的最后一行。
type endEvent struct {
	Type       string     `json:"type"`
	ExitCode   *int       `json:"exit_code"`
	DurationMs int64      `json:"duration_ms"`
	Error      *errorJSON `json:"error,omitempty"`
}

// eventWriter 把每段输出编码成一行 output 事件。
type eventWriter struct{ enc *json.Encoder }

func (w eventWriter) Write(p []byte) (int, error) {
	if err := w.enc.Encode(streamEvent{Type: "output", Data: string(p)}); err != nil {
		return 0, err
	}
	return len(p), nil
}

func targetJSON(t *session.Target) (*assetJSON, string) {
	if t == nil {
		return nil, ""
	}
	return &assetJSON{Name: t.Hostname, Address: t.Address, ID: t.AssetID}, t.Account.Username
}

func runExec(args []string, stdout, stderr io.Writer) int {
	a, err := parseExecArgs(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintln(stderr, "reedferry exec:", err)
		fmt.Fprintln(stderr, "用法：reedferry exec [选项] <资产> -- <命令>（reedferry help 查看全部选项）")
		return exitInternal
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	opts := session.ExecOptions{Timeout: a.timeout, Raw: a.raw, Notice: stderr}
	if a.json {
		opts.Notice = io.Discard
	}
	if a.stream {
		// 下游管道关闭（如 | head）时让写出返回错误，由 Exec 打断远端命令后退出，
		// 而不是被 SIGPIPE 直接杀掉
		signal.Ignore(syscall.SIGPIPE)
		if a.json {
			opts.Stream = eventWriter{enc}
			opts.OnStart = func(t *session.Target) {
				asset, account := targetJSON(t)
				_ = enc.Encode(streamEvent{Type: "start", Asset: asset, Account: account, Command: a.command})
			}
		} else {
			opts.Stream = stdout
		}
	}

	start := time.Now()
	out := execJSON{Command: a.command}
	var res *session.ExecResult
	cfg, err := loadConfig(ctx, a.configPath)
	if err == nil {
		opts.Account = a.account
		if opts.Account == "" {
			opts.Account = cfg.Account
		}
		res, err = session.Exec(ctx, cfg, a.target, a.command, opts)
	}

	if res != nil {
		out.Asset, out.Account = targetJSON(res.Target)
		out.Output = string(res.Output)
		if err == nil {
			rc := res.ExitCode
			out.ExitCode = &rc
		}
	}
	out.DurationMs = time.Since(start).Milliseconds()

	code := exitInternal
	if err != nil {
		typ, msg := classify(err, cfg)
		out.Error = &errorJSON{Type: typ, Message: msg}
	} else {
		code = *out.ExitCode
	}

	switch {
	case a.json && a.stream:
		_ = enc.Encode(endEvent{Type: "end", ExitCode: out.ExitCode, DurationMs: out.DurationMs, Error: out.Error})
	case a.json:
		_ = enc.Encode(out)
	default:
		_, _ = io.WriteString(stdout, out.Output)
		if out.Error != nil {
			fmt.Fprintf(stderr, "reedferry: %s\n", out.Error.Message)
		}
	}
	return code
}

type listJSON struct {
	Name     string `json:"name"`
	Address  string `json:"address"`
	ID       string `json:"id"`
	Platform string `json:"platform,omitempty"`
	Org      string `json:"org,omitempty"`
}

func runList(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("reedferry list", stderr)
	configPath := fs.String("config", "", "配置文件路径")
	asJSON := fs.Bool("json", false, "输出 JSON 数组")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	keyword := strings.ToLower(strings.Join(fs.Args(), " "))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := loadConfig(ctx, *configPath)
	var assets []jumpserver.Asset
	if err == nil {
		assets, err = jumpserver.ListAssets(ctx, cfg.Host, cfg.Cookie)
	}
	if err != nil {
		_, msg := classify(err, cfg)
		fmt.Fprintln(stderr, "reedferry:", msg)
		return 1
	}

	items := []listJSON{}
	for _, a := range assets {
		if keyword != "" && !strings.Contains(strings.ToLower(a.Hostname), keyword) && !strings.Contains(strings.ToLower(a.Address), keyword) {
			continue
		}
		items = append(items, listJSON{Name: a.Hostname, Address: a.Address, ID: a.ID, Platform: a.PlatformType, Org: a.OrgName})
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(items)
		return 0
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tADDRESS\tID")
	for _, it := range items {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", it.Name, it.Address, it.ID)
	}
	_ = tw.Flush()
	return 0
}
