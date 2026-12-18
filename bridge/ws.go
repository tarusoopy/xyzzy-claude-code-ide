package main

// 標準ライブラリだけで書いた最小限の WebSocket サーバー (RFC 6455)。
// Claude Code CLI からの接続 1 本を扱えれば十分なので、拡張(圧縮など)は扱わない。

import (
	"bufio"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
const maxMessageSize = 64 << 20

type wsConn struct {
	c   net.Conn
	r   *bufio.Reader
	wmu sync.Mutex
}

// handshake は HTTP Upgrade 要求を検証して WebSocket 接続に切り替える。
func handshake(c net.Conn, token string) (*wsConn, error) {
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	r := bufio.NewReaderSize(c, 64*1024)
	req, err := http.ReadRequest(r)
	if err != nil {
		return nil, err
	}
	reject := func(status string) {
		io.WriteString(c, "HTTP/1.1 "+status+"\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
	}
	// ブラウザからの接続(Origin 付き)は常に拒否する
	if req.Header.Get("Origin") != "" {
		reject("403 Forbidden")
		return nil, errors.New("Origin ヘッダー付きの接続を拒否しました")
	}
	got := strings.TrimSpace(req.Header.Get("X-Claude-Code-Ide-Authorization"))
	if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
		reject("401 Unauthorized")
		return nil, errors.New("認証トークンが一致しません")
	}
	if !strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
		reject("400 Bad Request")
		return nil, errors.New("WebSocket の Upgrade 要求ではありません")
	}
	key := req.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		reject("400 Bad Request")
		return nil, errors.New("Sec-WebSocket-Key がありません")
	}
	sum := sha1.Sum([]byte(key + wsGUID))
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(sum[:]) + "\r\n"
	for _, p := range strings.Split(req.Header.Get("Sec-WebSocket-Protocol"), ",") {
		if strings.TrimSpace(p) == "mcp" {
			resp += "Sec-WebSocket-Protocol: mcp\r\n"
			break
		}
	}
	resp += "\r\n"
	if _, err := io.WriteString(c, resp); err != nil {
		return nil, err
	}
	c.SetReadDeadline(time.Time{})
	return &wsConn{c: c, r: r}, nil
}

// ReadMessage はテキスト/バイナリのメッセージを 1 つ返す。ping には自動で pong を返す。
func (w *wsConn) ReadMessage() ([]byte, error) {
	var msg []byte
	inMessage := false
	for {
		var h [2]byte
		if _, err := io.ReadFull(w.r, h[:]); err != nil {
			return nil, err
		}
		fin := h[0]&0x80 != 0
		op := h[0] & 0x0f
		masked := h[1]&0x80 != 0
		n := uint64(h[1] & 0x7f)
		switch n {
		case 126:
			var b [2]byte
			if _, err := io.ReadFull(w.r, b[:]); err != nil {
				return nil, err
			}
			n = uint64(binary.BigEndian.Uint16(b[:]))
		case 127:
			var b [8]byte
			if _, err := io.ReadFull(w.r, b[:]); err != nil {
				return nil, err
			}
			n = binary.BigEndian.Uint64(b[:])
		}
		if n > maxMessageSize || uint64(len(msg))+n > maxMessageSize {
			return nil, errors.New("メッセージが大きすぎます")
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(w.r, mask[:]); err != nil {
				return nil, err
			}
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(w.r, payload); err != nil {
			return nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
		switch op {
		case 0x8: // close
			w.writeFrame(0x8, nil)
			return nil, io.EOF
		case 0x9: // ping
			w.writeFrame(0xA, payload)
			continue
		case 0xA: // pong
			continue
		case 0x1, 0x2:
			if inMessage {
				return nil, errors.New("断片化メッセージの途中で新しいメッセージが始まりました")
			}
			msg = payload
			inMessage = true
		case 0x0:
			if !inMessage {
				return nil, errors.New("継続フレームが単独で届きました")
			}
			msg = append(msg, payload...)
		default:
			return nil, fmt.Errorf("未対応の opcode %d", op)
		}
		if fin {
			return msg, nil
		}
	}
}

func (w *wsConn) WriteText(b []byte) error { return w.writeFrame(0x1, b) }

func (w *wsConn) writeFrame(op byte, payload []byte) error {
	w.wmu.Lock()
	defer w.wmu.Unlock()
	hdr := []byte{0x80 | op}
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, byte(n))
	case n <= 0xffff:
		hdr = append(hdr, 126, byte(n>>8), byte(n))
	default:
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(n))
		hdr = append(hdr, 127)
		hdr = append(hdr, b[:]...)
	}
	if _, err := w.c.Write(hdr); err != nil {
		return err
	}
	_, err := w.c.Write(payload)
	return err
}

func (w *wsConn) Close() error { return w.c.Close() }
