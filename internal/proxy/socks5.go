package proxy

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"time"
)

// socks5Dialer 是内置的 SOCKS5 拨号器：不引外部库，支持用户名密码认证。
//
// 域名交给代理解析（socks5h 语义）：本地 DNS 会泄露真实解析来源，
// 而且被墙域名在本地解析不出正确 IP。
type socks5Dialer struct {
	exit    *Exit
	timeout time.Duration
}

func newSOCKS5Dialer(e *Exit) *socks5Dialer {
	return &socks5Dialer{exit: e, timeout: 15 * time.Second}
}

const (
	socks5Version    = 0x05
	socks5NoAuth     = 0x00
	socks5UserPass   = 0x02
	socks5NoAuthOK   = 0x00
	socks5CmdConnect = 0x01
	socks5AtypIPv4   = 0x01
	socks5AtypDomain = 0x03
	socks5AtypIPv6   = 0x04
)

func (d *socks5Dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, fmt.Errorf("SOCKS5 仅支持 tcp，收到 %q", network)
	}
	dialer := &net.Dialer{Timeout: d.timeout, KeepAlive: 30 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", d.exit.URL.Host)
	if err != nil {
		return nil, fmt.Errorf("连 SOCKS5 代理失败: %w", err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(d.timeout))
	}
	if err := d.handshake(conn, addr); err != nil {
		conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

func (d *socks5Dialer) handshake(conn net.Conn, addr string) error {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("目标地址无效 %q: %w", addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("目标端口无效 %q", portStr)
	}

	// 1. 问候：声明支持的方法
	hasAuth := d.exit.URL.User != nil
	methods := []byte{socks5NoAuth}
	if hasAuth {
		methods = append(methods, socks5UserPass)
	}
	greet := append([]byte{socks5Version, byte(len(methods))}, methods...)
	if _, err := conn.Write(greet); err != nil {
		return fmt.Errorf("SOCKS5 问候失败: %w", err)
	}
	resp := make([]byte, 2)
	if _, err := io.ReadFull(conn, resp); err != nil {
		return fmt.Errorf("SOCKS5 问候响应失败: %w", err)
	}
	if resp[0] != socks5Version {
		return fmt.Errorf("不是 SOCKS5 代理（版本字节 %d）", resp[0])
	}
	switch resp[1] {
	case socks5NoAuthOK:
	case socks5UserPass:
		if !hasAuth {
			return errors.New("SOCKS5 代理要求认证，但未配置用户名密码")
		}
		if err := d.auth(conn); err != nil {
			return err
		}
	default:
		return fmt.Errorf("SOCKS5 代理拒绝所有认证方式（0x%02x）", resp[1])
	}

	// 2. 请求：CONNECT 目标
	req := []byte{socks5Version, socks5CmdConnect, 0x00}
	ip := net.ParseIP(host)
	switch {
	case ip != nil && ip.To4() != nil:
		req = append(req, socks5AtypIPv4)
		req = append(req, ip.To4()...)
	case ip != nil:
		req = append(req, socks5AtypIPv6)
		req = append(req, ip.To16()...)
	default:
		if len(host) > 255 {
			return errors.New("目标域名过长")
		}
		req = append(req, socks5AtypDomain, byte(len(host)))
		req = append(req, []byte(host)...)
	}
	var portBuf [2]byte
	binary.BigEndian.PutUint16(portBuf[:], uint16(port))
	req = append(req, portBuf[:]...)
	if _, err := conn.Write(req); err != nil {
		return fmt.Errorf("SOCKS5 CONNECT 请求失败: %w", err)
	}

	// 3. 响应：先读固定 4 字节，再按 atyp 读剩余
	head := make([]byte, 4)
	if _, err := io.ReadFull(conn, head); err != nil {
		return fmt.Errorf("SOCKS5 CONNECT 响应失败: %w", err)
	}
	if head[0] != socks5Version {
		return fmt.Errorf("SOCKS5 响应版本异常（%d）", head[0])
	}
	if head[1] != 0x00 {
		return fmt.Errorf("SOCKS5 CONNECT 被拒绝: %s", socks5ReplyText(head[1]))
	}
	var skip int
	switch head[3] {
	case socks5AtypIPv4:
		skip = 4
	case socks5AtypIPv6:
		skip = 16
	case socks5AtypDomain:
		lb := make([]byte, 1)
		if _, err := io.ReadFull(conn, lb); err != nil {
			return err
		}
		skip = int(lb[0])
	default:
		return fmt.Errorf("SOCKS5 响应地址类型异常（%d）", head[3])
	}
	if skip > 0 {
		if _, err := io.ReadFull(conn, make([]byte, skip)); err != nil {
			return err
		}
	}
	// 端口 2 字节
	if _, err := io.ReadFull(conn, make([]byte, 2)); err != nil {
		return err
	}
	return nil
}

func (d *socks5Dialer) auth(conn net.Conn) error {
	user := d.exit.URL.User.Username()
	pass, _ := d.exit.URL.User.Password()
	if len(user) > 255 || len(pass) > 255 {
		return errors.New("SOCKS5 用户名或密码过长")
	}
	buf := []byte{0x01, byte(len(user))}
	buf = append(buf, []byte(user)...)
	buf = append(buf, byte(len(pass)))
	buf = append(buf, []byte(pass)...)
	if _, err := conn.Write(buf); err != nil {
		return fmt.Errorf("SOCKS5 认证发送失败: %w", err)
	}
	resp := make([]byte, 2)
	if _, err := io.ReadFull(conn, resp); err != nil {
		return fmt.Errorf("SOCKS5 认证响应失败: %w", err)
	}
	if resp[1] != 0x00 {
		return errors.New("SOCKS5 用户名或密码错误")
	}
	return nil
}

func socks5ReplyText(code byte) string {
	switch code {
	case 0x01:
		return "代理服务器内部故障"
	case 0x02:
		return "规则不允许该连接"
	case 0x03:
		return "网络不可达"
	case 0x04:
		return "主机不可达"
	case 0x05:
		return "目标拒绝连接"
	case 0x06:
		return "TTL 过期"
	case 0x07:
		return "不支持的指令"
	case 0x08:
		return "不支持的地址类型"
	}
	return fmt.Sprintf("未知错误码 0x%02x", code)
}

// base64Std 是标准 base64 编码（HTTP Basic 认证用）。
func base64Std(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// Ensure url 包被引用（ParseExit 使用）。
var _ = url.Parse
