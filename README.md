# Reedferry

> 谁谓河广？一苇杭之。——《诗经·卫风·河广》

在本地终端中连接 JumpServer 资产的轻量工具——不依赖 SSH 直连端口，借道 JumpServer 的 Web 终端通道（WebSocket），找回 `ssh` 手感的本地终端体验；也可以作为非交互命令行，供 Claude Code、Codex 等 agent 在资产上执行命令、读取结果。

## 为什么需要它

许多 JumpServer 部署只开放浏览器 Web 终端通道（443 WebSocket），不提供 SSH 直连端口，导致本地 `ssh` 无法连接资产。浏览器终端虽然可用，但缺少本地终端的手感，也无法被脚本或 agent 调用。

Reedferry 让本地终端借道 Web 通道连接 JumpServer 资产，全程仍走 JumpServer 审计。

## 特性

- 交互式 REPL：资产列表分页、关键字过滤、编号/主机名/IP 直连
- 非交互 `exec`：执行一条命令，输出写 stdout，进程退出码等于远端命令退出码；`--json` 输出结构化结果；`--stream` 实时输出，适合 `tail -f` 等长时间命令
- `list`：列出有权限的资产（名称、IP、UUID），可输出 JSON
- 登录态来自浏览器：配置里填 Cookie，或自动从自建 [CookieCloud](https://github.com/easychen/CookieCloud) 取浏览器同步的 Cookie（本机解密，只留在内存）
- `--account` 按 username 选择资产上的授权账号
- 纯透传：本地终端字节流与 koko WebSocket 双向透传（v3 协议，Text JSON 控制帧 + Binary 裸字节数据帧）
- 本地终端手感：raw mode、尺寸同步、30s 心跳保活、优雅退出
- 单二进制交付，无外部依赖

## 安装

需要 Go 1.26+：

```bash
go build -trimpath -o reedferry ./cmd/reedferry
```

## 配置

配置文件按以下顺序查找：`--config 路径` > 环境变量 `REEDFERRY_CONFIG` > `~/.config/reedferry/config.json`。程序只读配置，不会写入或自动生成配置文件。

```json
{
  "host": "https://your-jumpserver.example.com",
  "account": "ubuntu"
}
```

| 字段 | 说明 |
| --- | --- |
| `host` | JumpServer 地址（必填） |
| `account` | 默认账号 username；命令行 `--account` 优先；都不填时取资产的第一个授权账号 |
| `cookie` | 可选。浏览器 Cookie 请求头，至少含 `jms_sessionid` 和 `jms_csrftoken`。填了就直接使用；填了 Cookie 的配置文件权限必须是 0600 |
| `cookiecloud_config` | 可选。CookieCloud 配置路径，默认 `~/.config/cookie-cloud/config.json` |

### 登录态

- `cookie` 有值：直接使用。
- `cookie` 为空：从 CookieCloud 取发往 `host` 的 `jms_sessionid`、`jms_csrftoken`。CookieCloud 配置文件（权限 0600）：

  ```json
  {
    "host": "http://192.168.50.31:18088",
    "uuid": "浏览器扩展里的 UUID",
    "password": "浏览器扩展里的密码",
    "timeout": 10
  }
  ```

  也可以用环境变量 `COOKIE_CLOUD_HOST`、`COOKIE_CLOUD_UUID`、`COOKIE_CLOUD_PASSWORD` 覆盖。非局域网地址必须使用 HTTPS；支持扩展的 `legacy` 与 `aes-128-cbc-fixed` 两种加密方式。

Reedferry 不做任何登录。登录态失效（HTTP 401/302/403）时只报错：请在浏览器重新登录 JumpServer，再更新 Cookie 或在 CookieCloud 扩展里同步。

## 使用

### 交互式 REPL

```bash
reedferry [--config 路径] [--account ubuntu]
```

```
list / l         显示资产列表（分页，每页 10 条）
next / n         下一页
prev / p         上一页
/关键字           按主机名/IP 本地过滤（输入 / 清除过滤）
<编号>           直接连接列表中的资产
<主机名或IP>      直接输入名称连接
reload / r       重新读取配置和登录态（CookieCloud 重新取数），再拉取资产
help / ?         显示本帮助
exit / quit      退出（Ctrl-D 同样可退出）
```

只有显示 `reedferry>` 提示符时才接收命令；拉取资产、建立连接期间敲的内容会被丢弃，不会在会话结束后被当成命令执行，也不会发到远端。

### 列出资产

```bash
reedferry list [--json] [关键字]
```

文本输出为 `NAME / ADDRESS / ID` 三列；`--json` 输出数组，元素含 `name`、`address`、`id`、`platform`、`org`。

### 非交互执行（供 agent 调用）

```bash
reedferry exec [--account ubuntu] [--timeout 2m] [--json] [--raw] [--stream] <资产> -- <命令>
```

- `<资产>` 可以是名称、IP 或 UUID。名称/IP 需要展开整棵资产树（约数秒），UUID 直接连接更快；名称/IP 匹配到多个资产时报错，要求改用 UUID。
- `--` 之后的参数用空格拼接成一条命令，在远端登录 shell 的子 shell 中执行，stdin 为 `/dev/null`。
- 输出：stdout 为远端输出。远端是 PTY，命令的 stdout 和 stderr 会合并，无法区分。默认清除 ANSI 转义序列和 `\r`，`--raw` 保留。
- 退出码：远端命令的退出码原样返回；reedferry 自身出错（配置、登录态、连接、超时等）返回 255。
- 超时：`--timeout` 覆盖连接加执行的总时间（默认 2 分钟，`0` 表示不限）。超时后向远端发送 Ctrl-C 并退出会话，返回已收到的部分输出。
- 不支持需要交互或全屏界面的命令（vim、top、less 等），它们会一直等到超时。`tail -f` 这类不会结束的命令请用下面的 `--stream`。

`--json` 输出单个 JSON 对象：

```json
{
  "asset": {"name": "web-01", "address": "10.0.0.1", "id": "7ea3c36f-..."},
  "account": "ubuntu",
  "command": "uptime",
  "exit_code": 0,
  "output": " 15:08:11 up 45 days, ...\n",
  "duration_ms": 2438
}
```

出错时 `exit_code` 为 `null`，并带 `error`：

| `error.type` | 含义 |
| --- | --- |
| `config_error` | 配置文件缺失或格式错误 |
| `cookie_unavailable` | 取不到登录态（CookieCloud 配置缺失、连不上、没有该站 Cookie） |
| `auth_expired` | 登录态失效（HTTP 401/302/403），需要在浏览器重新登录 |
| `asset_not_found` / `asset_ambiguous` | 资产不存在 / 名称或 IP 匹配到多个资产 |
| `account_not_found` | 资产上没有指定账号（消息里列出可用账号） |
| `timeout` | 超时（`output` 为超时前收到的部分） |
| `interrupted` | 被 Ctrl-C / SIGTERM 中断 |
| `connect_failed` | 其他连接错误，或远端会话提前结束 |
| `output_closed` | `--stream` 时下游不再接收输出（如管道被 `head` 关闭） |

实现方式：连接后先关闭回显、颜色和分页，用带随机串的标记确认 shell 就绪，再用 START/END 标记取出命令输出和退出码，最后发送 `exit` 结束会话。命令原样出现在 JumpServer 的命令审计中。

#### 实时输出 `--stream`

盯日志、每隔一段时间产出一批数据的命令用 `--stream`：远端输出一到就写到 stdout，不等命令结束，内存里也不攒输出。退出码、超时、错误处理与普通模式相同。

```bash
# 盯 10 分钟日志，只看 ERROR（管道里的 grep 要加 --line-buffered，否则会攒满一块才输出）
reedferry exec --stream --timeout 10m web-01 -- 'tail -f /var/log/app.log | grep --line-buffered ERROR'

# 拿到前 20 行就停：head 关掉管道后，reedferry 向远端发 Ctrl-C 再退出（output_closed，退出码 255）
reedferry exec --stream --timeout 5m web-01 -- 'tail -f /var/log/app.log' | head -20
```

与 `--json` 同用时每行一个 JSON 事件（NDJSON）：

```json
{"type":"start","asset":{"name":"web-01","address":"10.0.0.1","id":"7ea3c36f-..."},"account":"ubuntu","command":"..."}
{"type":"output","data":"a\n"}
{"type":"output","data":"b\n"}
{"type":"end","exit_code":3,"duration_ms":4406}
```

`start` 在远端开始执行时输出；出错时可能没有 `start`，`end` 的 `exit_code` 为 `null` 并带 `error`。

Agent 用法：Claude Code 用后台方式运行（`run_in_background`），再用 Monitor 或读后台输出看新内容；其他工具可以把输出重定向到文件后增量读取。要停止就结束进程（SIGTERM），reedferry 会先向远端发 Ctrl-C。

注意：

- 一定要设 `--timeout`（如 `10m`～`30m`），不要用 `0`，避免会话一直挂着。
- 运行期间占用一个 JumpServer 在线会话，终端输出会进入会话录像；刷屏很快的日志先在远端 `grep` 过滤，减少传输量和录像大小。
- 不要同时开很多个。

## 工作原理

```
本地终端 (raw mode)  ←→  koko WebSocket (wss://)  ←→  JumpServer 资产
```

1. **认证**：会话 Cookie 来自配置或 CookieCloud。API 请求带 `jms_sessionid`/`jms_csrftoken`，CSRF 头取 `jms_csrftoken`
2. **建连**：`POST /api/v1/authentication/connection-token/` 创建连接 token（带 CSRF 头），再以 `wss://{host}/koko/ws/terminal/?token={token}` 握手
3. **传输**：Text 帧为 JSON 控制消息（CONNECT/CLOSE 等），Binary 帧为原始终端字节流，双向透传

## 安全说明

- Cookie 等价于浏览器登录态：写在配置里时文件权限必须是 0600；从 CookieCloud 取的 Cookie 只留在内存，不落盘、不出现在命令行参数和错误信息里
- Reedferry 只向配置的 JumpServer 和 CookieCloud 发请求，不做任何登录或跳转
- `exec` 不限制命令内容；需要只读限制时，请在调用方（如 agent 的 skill 或权限规则）做白名单
- 连接仍经 JumpServer koko Web 通道，审计记录与浏览器 Web 终端一致

## 开发

```bash
go test ./...
```

测试只使用本地 fake 服务端和临时目录（`TestMain` 会把 `HOME` 指到临时目录），不会读写真实配置，也不访问网络。

## 技术栈

- Go 1.26+，单二进制
- [gorilla/websocket](https://github.com/gorilla/websocket)：WebSocket 客户端
- [golang.org/x/term](https://pkg.go.dev/golang.org/x/term)：终端 raw mode 与尺寸

## 致谢

- 协议链路验证参考 [karin0/jumpserver-proxy](https://github.com/karin0/jumpserver-proxy)（开源项目）

## License

MIT
