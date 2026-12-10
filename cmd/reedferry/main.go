// Command reedferry 是本地终端经 JumpServer koko Web 通道连接资产的工具。
//
//	reedferry [--config 路径] [--account 账号]     进入交互式 REPL
//
// 设计文档 docs/design/2026-08-13-reedferry-design.md 第 13 章。
package main

import (
	"flag"
	"fmt"
	"os"

	"reedferry/internal/repl"
)

const usage = `用法：
  reedferry [--config 路径] [--account 账号]    进入交互式 REPL

配置文件：--config > $REEDFERRY_CONFIG > ~/.config/reedferry/config.json
`

func main() {
	fs := flag.NewFlagSet("reedferry", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	var opts repl.Options
	fs.StringVar(&opts.ConfigPath, "config", "", "配置文件路径")
	fs.StringVar(&opts.Account, "account", "", "账号 username，如 ubuntu")
	if err := fs.Parse(os.Args[1:]); err != nil {
		if err == flag.ErrHelp {
			return
		}
		os.Exit(2)
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "reedferry: 未知参数 %q\n", fs.Arg(0))
		fs.Usage()
		os.Exit(2)
	}
	if err := repl.Run(opts); err != nil {
		fmt.Fprintln(os.Stderr, "reedferry:", err)
		os.Exit(1)
	}
}
