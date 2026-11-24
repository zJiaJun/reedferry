package jumpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// 扫码状态推送通道（sso 前端 scan-code-processor 用的是同一条）：
//
//	wss://<sso>/user/qrcode/socketServer?qrcodeKey=<二维码 key>&type=qrcode-login
//
// 连接后服务端先回一帧 {"data":"<会话标识>"}，之后每 3s 回一次 "valid" 表示二维码
// 仍然有效；二维码被替换或过期时回 "invalid"；扫码状态以
// {"data":"LOGINING"|"LOGINED"|"QUIT_LOGIN"|"ACCOUNT_BIND","status":200} 推送。
// 客户端每 3s 发一次 "qrcode-login:<key>" 心跳（与前端一致），否则服务端会把连接
// 判为失效。
const (
	scanSocketPath      = "/user/qrcode/socketServer"
	scanSocketType      = "qrcode-login"
	scanSocketHeartbeat = 3 * time.Second
	scanSocketReadPoll  = time.Second
	scanSocketHandshake = 10 * time.Second

	// scanPollFallbackInterval 是推送通道静默时补 HTTP 轮询的间隔。
	scanPollFallbackInterval = 4 * time.Second
)

// scanEvent 是推送通道上的一次状态事件。
type scanEvent int

const (
	// scanEventNone 心跳保活（"valid"）或无关帧：二维码状态没有变化。
	scanEventNone scanEvent = iota
	scanEventLogining
	scanEventLogined
	scanEventCancelled
	scanEventAccountBind
	scanEventExpired
)

// scanSocket 是扫码状态推送连接。
type scanSocket struct {
	conn   *websocket.Conn
	key    string
	lastHB time.Time
}

// dialScanSocket 建立推送连接（ssoBase 为 http(s) 基址，内部换成 ws(s)）。
func dialScanSocket(ctx context.Context, ssoBase, key string) (*scanSocket, error) {
	base := strings.Replace(ssoBase, "https://", "wss://", 1)
	base = strings.Replace(base, "http://", "ws://", 1)
	q := url.Values{}
	q.Set("qrcodeKey", key)
	q.Set("type", scanSocketType)
	d := websocket.Dialer{HandshakeTimeout: scanSocketHandshake}
	conn, _, err := d.DialContext(ctx, base+scanSocketPath+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	return &scanSocket{conn: conn, key: key}, nil
}

// Next 等一次推送：1s 内没有帧就返回 scanEventNone（每次调用只占 1s，避免卡住
// 上层输入），距上次心跳满 3s 时补发一次心跳；连接断了返回错误。
func (s *scanSocket) Next(ctx context.Context) (scanEvent, error) {
	_ = s.conn.SetReadDeadline(time.Now().Add(scanSocketReadPoll))
	_, raw, err := s.conn.ReadMessage()
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			if ctx.Err() != nil {
				return scanEventNone, ctx.Err()
			}
			if time.Since(s.lastHB) >= scanSocketHeartbeat {
				if werr := s.conn.WriteMessage(websocket.TextMessage, []byte(scanSocketType+":"+s.key)); werr != nil {
					return scanEventNone, werr
				}
				s.lastHB = time.Now()
			}
			return scanEventNone, nil
		}
		return scanEventNone, err
	}
	s.lastHB = time.Now()
	return parseScanMessage(raw), nil
}

// Close 关闭推送连接。
func (s *scanSocket) Close() error { return s.conn.Close() }

// openScanSocket 订阅当前二维码的状态推送；连不上就保持轮询兜底，不影响登录。
func (f *LoginFlow) openScanSocket(ctx context.Context) {
	f.closeScanSocket()
	if f.qr == nil || f.qr.Key == "" {
		return
	}
	sock, err := dialScanSocket(ctx, f.ssoBase, f.qr.Key)
	if err != nil {
		traceNote("scan-socket 打开失败，退回轮询：%v", err)
		return
	}
	f.sock = sock
	f.lastPoll = time.Now()
	traceNote("scan-socket 已订阅（%d 位 key）", len(f.qr.Key))
}

// closeScanSocket 关闭推送连接（幂等）。
func (f *LoginFlow) closeScanSocket() {
	if f.sock == nil {
		return
	}
	_ = f.sock.Close()
	f.sock = nil
}

// parseScanMessage 把一帧推送解析为状态事件（认不出的帧按无变化处理）。
func parseScanMessage(raw []byte) scanEvent {
	text := strings.TrimSpace(string(raw))
	switch text {
	case "valid":
		return scanEventNone
	case "invalid":
		traceStatus("invalid")
		return scanEventExpired
	}
	var body struct {
		Data   string `json:"data"`
		Status int    `json:"status"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return scanEventNone
	}
	switch body.Data {
	case "LOGINING":
		traceStatus("LOGINING")
		return scanEventLogining
	case "LOGINED":
		traceStatus("LOGINED")
		return scanEventLogined
	case "QUIT_LOGIN":
		traceStatus("QUIT_LOGIN")
		return scanEventCancelled
	case "ACCOUNT_BIND":
		traceStatus("ACCOUNT_BIND")
		return scanEventAccountBind
	case "EXPIRED":
		traceStatus("EXPIRED")
		return scanEventExpired
	}
	return scanEventNone
}
