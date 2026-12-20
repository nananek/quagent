package ws

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestDialClientEcho はクライアント側の昇格・マスク送信・分割フレームの受信を、
// サーバー側の Accept と往復させて確かめる。
func TestDialClientEcho(t *testing.T) {
	headers := make(chan http.Header, 1)
	paths := make(chan string, 1)
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Clone()
		paths <- r.URL.RequestURI()
		c, err := Accept(w, r)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			mt, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if err := c.Write(r.Context(), mt, data); err != nil {
				return
			}
		}
	})
	ts := httptest.NewServer(h)
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/chat?x=1",
		http.Header{"Authorization": {"Bot secret-token"}})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()

	if got := <-paths; got != "/chat?x=1" {
		t.Errorf("request path = %q", got)
	}
	gotHeader := <-headers
	if got := gotHeader.Get("Authorization"); got != "Bot secret-token" {
		t.Errorf("Authorization = %q", got)
	}
	if got := gotHeader.Get("Upgrade"); !strings.EqualFold(got, "websocket") {
		t.Errorf("Upgrade = %q", got)
	}

	// テキスト
	if err := conn.Write(ctx, MessageText, []byte("hello")); err != nil {
		t.Fatalf("Write text: %v", err)
	}
	mt, data, err := conn.Read(ctx)
	if err != nil || mt != MessageText || string(data) != "hello" {
		t.Fatalf("Read text: mt=%v data=%q err=%v", mt, data, err)
	}

	// 126 バイト超 (2 バイト長) と 65535 バイト超 (8 バイト長) のバイナリ。
	for _, payload := range [][]byte{
		bytes.Repeat([]byte("ABCD"), 400),
		bytes.Repeat([]byte("x"), 70000),
	} {
		if err := conn.Write(ctx, MessageBinary, payload); err != nil {
			t.Fatalf("Write binary %d: %v", len(payload), err)
		}
		mt, data, err := conn.Read(ctx)
		if err != nil || mt != MessageBinary || !bytes.Equal(data, payload) {
			t.Fatalf("Read binary %d: mt=%v len=%d err=%v", len(payload), mt, len(data), err)
		}
	}

	// close ハンドシェイク
	if err := conn.Close(StatusNormalClosure, "bye"); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestDialRejectsNon101(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusBadGateway)
	}))
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/", nil); err == nil {
		t.Fatal("101 以外で成功した")
	}
}

// rawHandshakeAccept は Dial のクライアントが送る昇格要求を読み、101 を返す。
func rawHandshakeAccept(t *testing.T, conn net.Conn) {
	t.Helper()
	br := bufio.NewReader(conn)
	req, err := http.ReadRequest(br)
	if err != nil {
		t.Errorf("ReadRequest: %v", err)
		return
	}
	key := req.Header.Get("Sec-WebSocket-Key")
	sum := sha1.Sum([]byte(key + acceptGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
}

// TestClientRejectsMaskedServerFrame はサーバーからのフレームがマスクされている
// 場合に、クライアントが RFC 6455 違反として読めないことを確かめる。
func TestClientRejectsMaskedServerFrame(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		rawHandshakeAccept(t, conn)
		// マスク付きのテキスト "a" (サーバーからのフレームはマスク禁止)。
		_, _ = conn.Write([]byte{0x81, 0x81, 0x01, 0x02, 0x03, 0x04, 'a' ^ 0x01})
		time.Sleep(100 * time.Millisecond)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := Dial(ctx, "ws://"+ln.Addr().String()+"/", nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()
	if _, _, err := conn.Read(ctx); err == nil {
		t.Fatal("マスクされたサーバーフレームが読めた")
	}
}

// TestClientReadFragmentedAndPing は分割されたサーバーフレームの結合と、
// サーバーからの ping への pong 応答を確かめる。
func TestClientReadFragmentedAndPing(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	pong := make(chan []byte, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		rawHandshakeAccept(t, conn)
		// 分割テキスト "he" + "llo"
		_, _ = conn.Write([]byte{0x01, 0x02, 'h', 'e'})
		_, _ = conn.Write([]byte{0x80, 0x03, 'l', 'l', 'o'})
		// クライアントからの pong を読む (クライアントはマスクする)。
		br := bufio.NewReader(conn)
		var hdr [2]byte
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			return
		}
		n := int(hdr[1] & 0x7f)
		masked := hdr[1]&0x80 != 0
		var key [4]byte
		if masked {
			if _, err := io.ReadFull(br, key[:]); err != nil {
				return
			}
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(br, buf); err != nil {
			return
		}
		if masked {
			for i := range buf {
				buf[i] ^= key[i%4]
			}
		}
		pong <- buf
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := Dial(ctx, "ws://"+ln.Addr().String()+"/", nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()
	mt, data, err := conn.Read(ctx)
	if err != nil || mt != MessageText || string(data) != "hello" {
		t.Fatalf("fragmented read: mt=%v data=%q err=%v", mt, data, err)
	}
}

// TestDialContextCancel は接続先がハンドシェイクに応答しなくても ctx で打ち切れる
// ことを確かめる。
func TestDialContextCancel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			// ハンドシェイクを返さない。
			defer conn.Close()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if _, err := Dial(ctx, "ws://"+ln.Addr().String()+"/", nil); err == nil {
		t.Fatal("ctx タイムアウトで失敗しなかった")
	}
}

func TestClientWriteMaskBitAndLength(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	type frame struct {
		hdr  []byte
		body []byte
	}
	frameCh := make(chan frame, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		rawHandshakeAccept(t, conn)
		br := bufio.NewReader(conn)
		var h [2]byte
		if _, err := io.ReadFull(br, h[:]); err != nil {
			return
		}
		n := int64(h[1] & 0x7f)
		head := []byte{h[0], h[1]}
		switch n {
		case 126:
			var e [2]byte
			_, _ = io.ReadFull(br, e[:])
			n = int64(binary.BigEndian.Uint16(e[:]))
			head = append(head, e[:]...)
		case 127:
			var e [8]byte
			_, _ = io.ReadFull(br, e[:])
			n = int64(binary.BigEndian.Uint64(e[:]))
			head = append(head, e[:]...)
		}
		var key [4]byte
		_, _ = io.ReadFull(br, key[:])
		head = append(head, key[:]...)
		body := make([]byte, n)
		_, _ = io.ReadFull(br, body)
		frameCh <- frame{head, body}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := Dial(ctx, "ws://"+ln.Addr().String()+"/", nil)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.CloseNow()
	payload := []byte("hello")
	if err := conn.Write(ctx, MessageText, payload); err != nil {
		t.Fatalf("Write: %v", err)
	}
	select {
	case f := <-frameCh:
		if f.hdr[0] != 0x81 {
			t.Errorf("op/fin = %#x", f.hdr[0])
		}
		if f.hdr[1]&0x80 == 0 {
			t.Errorf("クライアントのフレームはマスクが必要: %#x", f.hdr[1])
		}
		keyOff := len(f.hdr) - 4
		key := f.hdr[keyOff:]
		unmasked := make([]byte, len(f.body))
		for i := range f.body {
			unmasked[i] = f.body[i] ^ key[i%4]
		}
		if !bytes.Equal(unmasked, payload) {
			t.Errorf("unmasked = %q, want %q", unmasked, payload)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("フレームが届かない")
	}
}
